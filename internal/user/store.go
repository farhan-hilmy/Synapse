package user

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"synapse/internal/access"
	"synapse/internal/audit"
	"synapse/internal/platform/db"
	"synapse/internal/platform/httpx"
)

// Store is the Postgres repository for core.users and core.memberships.
type Store struct{ pool *pgxpool.Pool }

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// userColumns are in the order of User's fields.
const userColumns = `id, email, name, platform_admin, created_at, disabled_at`

func (s *Store) CreateUser(ctx context.Context, u User) (out User, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		rows, _ := tx.Query(ctx,
			`INSERT INTO core.users (id, email, name, platform_admin) VALUES ($1, $2, $3, $4) RETURNING `+userColumns,
			u.ID, u.Email, u.Name, u.PlatformAdmin)
		if out, err = pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[User]); err != nil {
			return err
		}
		return recordUserCreated(ctx, tx, out)
	})
	if db.IsUniqueViolation(err) {
		return User{}, ErrEmailTaken
	}
	return out, err
}

func userTarget(u User) audit.Target {
	return audit.Target{Type: "user", ID: u.ID.String(), Label: u.Email}
}

func recordUserCreated(ctx context.Context, q db.Querier, u User) error {
	return audit.Record(ctx, q, audit.Entry{Action: audit.UserCreated, Target: userTarget(u),
		Details: map[string]any{"platform_admin": u.PlatformAdmin}})
}

func (s *Store) GetUser(ctx context.Context, id uuid.UUID) (User, error) {
	rows, _ := s.pool.Query(ctx, `SELECT `+userColumns+` FROM core.users WHERE id = $1`, id)
	u, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[User])
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, ErrNotFound
	}
	return u, err
}

// EnsureUser returns the user with this (normalized) email, creating an
// account without a name if there is none. Invitations use it.
func (s *Store) EnsureUser(ctx context.Context, email string) (u User, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		rows, _ := tx.Query(ctx, `INSERT INTO core.users (id, email) VALUES ($1, $2) ON CONFLICT (email) DO NOTHING
			RETURNING `+userColumns, uuid.Must(uuid.NewV7()), email)
		u, err = pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[User])
		if err == nil {
			return recordUserCreated(ctx, tx, u)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		rows, _ = tx.Query(ctx, `SELECT `+userColumns+` FROM core.users WHERE email = $1`, email)
		u, err = pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[User])
		return err
	})
	return u, err
}

// UserByEmail finds the user with this (normalized) email.
func (s *Store) UserByEmail(ctx context.Context, email string) (User, error) {
	rows, _ := s.pool.Query(ctx, `SELECT `+userColumns+` FROM core.users WHERE email = $1`, email)
	u, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[User])
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, ErrNotFound
	}
	return u, err
}

// UpdateUser saves the name, platform_admin and disabled_at. Disabling a user
// also ends their sessions and voids their unused sign-in links, in the same
// transaction, so turning them back on doesn't revive an old session. (These
// tables belong to package login; this is the one place another module
// writes them.)
func (s *Store) UpdateUser(ctx context.Context, u User) (out User, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		rows, _ := tx.Query(ctx, `SELECT `+userColumns+` FROM core.users WHERE id = $1 FOR UPDATE`, u.ID)
		old, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[User])
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		rows, _ = tx.Query(ctx,
			`UPDATE core.users SET name = $2, platform_admin = $3, disabled_at = $4 WHERE id = $1 RETURNING `+userColumns,
			u.ID, u.Name, u.PlatformAdmin, u.DisabledAt)
		if out, err = pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[User]); err != nil {
			return err
		}
		if err := recordUserChanges(ctx, tx, old, out); err != nil {
			return err
		}
		if out.DisabledAt == nil {
			return nil
		}
		_, err = tx.Exec(ctx, `
			WITH s AS (DELETE FROM core.sessions WHERE user_id = $1)
			DELETE FROM core.login_links WHERE user_id = $1 AND used_at IS NULL`, u.ID)
		return err
	})
	return out, err
}

// recordUserChanges writes an audit entry for each change to the user.
func recordUserChanges(ctx context.Context, tx pgx.Tx, old, u User) error {
	var entries []audit.Entry
	if old.Name != u.Name {
		entries = append(entries, audit.Entry{Action: audit.UserUpdated,
			Details: map[string]any{"changes": map[string]any{"name": audit.Change{From: old.Name, To: u.Name}}}})
	}
	switch {
	case old.Disabled() == u.Disabled():
	case u.Disabled():
		entries = append(entries, audit.Entry{Action: audit.UserDisabled})
	default:
		entries = append(entries, audit.Entry{Action: audit.UserEnabled})
	}
	switch {
	case old.PlatformAdmin == u.PlatformAdmin:
	case u.PlatformAdmin:
		entries = append(entries, audit.Entry{Action: audit.UserPlatformAdminGranted})
	default:
		entries = append(entries, audit.Entry{Action: audit.UserPlatformAdminRevoked})
	}
	for _, e := range entries {
		e.Target = userTarget(u)
		if err := audit.Record(ctx, tx, e); err != nil {
			return err
		}
	}
	return nil
}

// ListUsers returns up to limit+1 users, newest first, after the cursor;
// with email set, only that user.
func (s *Store) ListUsers(ctx context.Context, limit int, after *httpx.Cursor, email string) ([]User, error) {
	q := `SELECT ` + userColumns + ` FROM core.users WHERE ($2 = '' OR email = $2)`
	args := []any{limit + 1, email}
	if after != nil {
		q += ` AND (created_at, id) < ($3, $4)`
		args = append(args, after.At, after.ID)
	}
	q += ` ORDER BY created_at DESC, id DESC LIMIT $1`
	rows, _ := s.pool.Query(ctx, q, args...)
	return pgx.CollectRows(rows, pgx.RowToStructByPos[User])
}

// UserProjects lists the projects a user belongs to, by project name.
func (s *Store) UserProjects(ctx context.Context, userID uuid.UUID) ([]ProjectRole, error) {
	rows, _ := s.pool.Query(ctx,
		`SELECT p.id, p.slug, p.name, m.role FROM core.memberships m JOIN core.projects p ON p.id = m.project_id
		 WHERE m.user_id = $1 ORDER BY p.name, p.id`, userID)
	return pgx.CollectRows(rows, pgx.RowToStructByPos[ProjectRole])
}

// ListMembers lists a project's members: owners first, then by email.
func (s *Store) ListMembers(ctx context.Context, projectID uuid.UUID) ([]Member, error) {
	if err := s.projectExists(ctx, s.pool, projectID, false); err != nil {
		return nil, err
	}
	rows, _ := s.pool.Query(ctx,
		`SELECT u.id, u.email, u.name, m.role, u.disabled_at IS NOT NULL, m.created_at
		 FROM core.memberships m JOIN core.users u ON u.id = m.user_id
		 WHERE m.project_id = $1
		 ORDER BY array_position(ARRAY['owner','editor','viewer'], m.role), u.email`, projectID)
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Member])
}

// SetMember adds the user to the project with the role, or changes their
// role. created reports whether the membership is new. Demoting the
// project's last owner fails with ErrLastOwner.
func (s *Store) SetMember(ctx context.Context, projectID, userID uuid.UUID, role access.Role) (m Member, created bool, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := s.projectExists(ctx, tx, projectID, true); err != nil {
			return err
		}
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM core.users WHERE id = $1)`, userID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return ErrNotFound
		}
		current, err := memberRole(ctx, tx, projectID, userID)
		if err != nil {
			return err
		}
		created = current == ""
		if current == access.Owner && role != access.Owner {
			if err := keepAnOwner(ctx, tx, projectID); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx,
			`INSERT INTO core.memberships (project_id, user_id, role) VALUES ($1, $2, $3)
			 ON CONFLICT (project_id, user_id) DO UPDATE SET role = EXCLUDED.role`, projectID, userID, role)
		if err != nil {
			return err
		}
		rows, _ := tx.Query(ctx,
			`SELECT u.id, u.email, u.name, m.role, u.disabled_at IS NOT NULL, m.created_at
			 FROM core.memberships m JOIN core.users u ON u.id = m.user_id WHERE m.project_id = $1 AND m.user_id = $2`,
			projectID, userID)
		if m, err = pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[Member]); err != nil {
			return err
		}
		e := audit.Entry{ProjectID: &projectID, Target: memberTarget(m.UserID, m.Email)}
		switch {
		case created:
			e.Action, e.Details = audit.MemberAdded, map[string]any{"role": role}
		case current != role:
			e.Action, e.Details = audit.MemberRoleChanged, map[string]any{"changes": map[string]any{"role": audit.Change{From: current, To: role}}}
		default:
			return nil // no change
		}
		return audit.Record(ctx, tx, e)
	})
	return m, created, err
}

// RemoveMember takes the user out of the project. Removing the last owner
// fails with ErrLastOwner.
func (s *Store) RemoveMember(ctx context.Context, projectID, userID uuid.UUID) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := s.projectExists(ctx, tx, projectID, true); err != nil {
			return err
		}
		current, err := memberRole(ctx, tx, projectID, userID)
		if err != nil {
			return err
		}
		if current == "" {
			return ErrNotFound
		}
		if current == access.Owner {
			if err := keepAnOwner(ctx, tx, projectID); err != nil {
				return err
			}
		}
		var email string
		err = tx.QueryRow(ctx, `
			WITH d AS (DELETE FROM core.memberships WHERE project_id = $1 AND user_id = $2)
			SELECT email FROM core.users WHERE id = $2`, projectID, userID).Scan(&email)
		if err != nil {
			return err
		}
		action := audit.MemberRemoved
		if a := audit.ActorFrom(ctx); a.UserID != nil && *a.UserID == userID {
			action = audit.MemberLeft
		}
		return audit.Record(ctx, tx, audit.Entry{ProjectID: &projectID, Action: action,
			Target: memberTarget(userID, email), Details: map[string]any{"role": current}})
	})
}

func memberTarget(userID uuid.UUID, email string) audit.Target {
	return audit.Target{Type: "user", ID: userID.String(), Label: email}
}

// projectExists checks the project; with lock, it also locks the project's
// row, so concurrent membership changes of one project run one at a time
// and two can't each remove "the other" last owner.
func (s *Store) projectExists(ctx context.Context, q db.Querier, projectID uuid.UUID, lock bool) error {
	sql := `SELECT 1 FROM core.projects WHERE id = $1`
	if lock {
		sql += ` FOR UPDATE`
	}
	var one int
	err := q.QueryRow(ctx, sql, projectID).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrProjectNotFound
	}
	return err
}

// memberRole is the user's role in the project, or "" if not a member.
func memberRole(ctx context.Context, tx pgx.Tx, projectID, userID uuid.UUID) (access.Role, error) {
	var role access.Role
	err := tx.QueryRow(ctx, `SELECT role FROM core.memberships WHERE project_id = $1 AND user_id = $2`,
		projectID, userID).Scan(&role)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return role, err
}

// keepAnOwner fails unless the project has another owner besides the one
// being removed or demoted.
func keepAnOwner(ctx context.Context, tx pgx.Tx, projectID uuid.UUID) error {
	var owners int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM core.memberships WHERE project_id = $1 AND role = 'owner'`,
		projectID).Scan(&owners); err != nil {
		return err
	}
	if owners <= 1 {
		return ErrLastOwner
	}
	return nil
}
