package project

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"synapse/internal/audit"
	"synapse/internal/platform/db"
	"synapse/internal/platform/httpx"
)

// Store is the Postgres repository for core.projects and core.api_keys.
// Project-scoped methods take the project id first and filter on it, so a
// caller can never reach another project's rows by id alone.
type Store struct{ pool *pgxpool.Pool }

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// touchEvery limits last_used_at writes to one per key per minute.
const touchEvery = time.Minute

// projectColumns are in the order of Project's fields.
const projectColumns = `id, slug, name, created_at, retention_days, platform_email, allowed_senders`

// CreateProject creates the project and, with owner set, makes that user its
// first owner in the same transaction. A missing or disabled owner fails
// with ErrOwnerNotFound and creates nothing.
func (s *Store) CreateProject(ctx context.Context, p Project, owner *uuid.UUID) (Project, error) {
	var out Project
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		rows, _ := tx.Query(ctx,
			`INSERT INTO core.projects (id, slug, name) VALUES ($1, $2, $3) RETURNING `+projectColumns,
			p.ID, p.Slug, p.Name)
		var err error
		if out, err = pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[Project]); err != nil {
			return err
		}
		details := map[string]any{"slug": out.Slug}
		if owner != nil {
			details["owner_user_id"] = owner.String()
		}
		if err := audit.Record(ctx, tx, audit.Entry{ProjectID: &out.ID, Action: audit.ProjectCreated,
			Target: projectTarget(out), Details: details}); err != nil {
			return err
		}
		if owner == nil {
			return nil
		}
		tag, err := tx.Exec(ctx,
			`INSERT INTO core.memberships (project_id, user_id, role)
			 SELECT $1, id, 'owner' FROM core.users WHERE id = $2 AND disabled_at IS NULL`, p.ID, *owner)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrOwnerNotFound
		}
		return nil
	})
	if db.IsUniqueViolation(err) {
		return Project{}, ErrSlugTaken
	}
	if err != nil {
		return Project{}, err
	}
	return out, nil
}

func (s *Store) GetProject(ctx context.Context, id uuid.UUID) (Project, error) {
	rows, _ := s.pool.Query(ctx, `SELECT `+projectColumns+` FROM core.projects WHERE id = $1`, id)
	p, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[Project])
	if errors.Is(err, pgx.ErrNoRows) {
		return Project{}, ErrNotFound
	}
	return p, err
}

func projectTarget(p Project) audit.Target {
	return audit.Target{Type: "project", ID: p.ID.String(), Label: p.Name}
}

// UpdateProject saves the project's name, retention period and email
// settings, and records what changed in the audit log.
func (s *Store) UpdateProject(ctx context.Context, p Project) (out Project, err error) {
	if p.AllowedSenders == nil {
		p.AllowedSenders = []string{}
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		rows, _ := tx.Query(ctx, `SELECT `+projectColumns+` FROM core.projects WHERE id = $1 FOR UPDATE`, p.ID)
		old, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[Project])
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		rows, _ = tx.Query(ctx,
			`UPDATE core.projects SET name = $2, retention_days = $3, platform_email = $4, allowed_senders = $5 WHERE id = $1
			 RETURNING `+projectColumns, p.ID, p.Name, p.RetentionDays, p.PlatformEmail, p.AllowedSenders)
		if out, err = pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[Project]); err != nil {
			return err
		}
		changes := map[string]any{}
		if old.Name != out.Name {
			changes["name"] = audit.Change{From: old.Name, To: out.Name}
		}
		if old.RetentionDays != out.RetentionDays {
			changes["retention_days"] = audit.Change{From: old.RetentionDays, To: out.RetentionDays}
		}
		if old.PlatformEmail != out.PlatformEmail {
			changes["platform_email"] = audit.Change{From: old.PlatformEmail, To: out.PlatformEmail}
		}
		if !slices.Equal(old.AllowedSenders, out.AllowedSenders) {
			changes["allowed_senders"] = audit.Change{From: old.AllowedSenders, To: out.AllowedSenders}
		}
		if len(changes) == 0 {
			return nil
		}
		return audit.Record(ctx, tx, audit.Entry{ProjectID: &out.ID, Action: audit.ProjectUpdated,
			Target: projectTarget(out), Details: map[string]any{"changes": changes}})
	})
	return out, err
}

// ListProjects returns up to limit+1 projects, newest first, after the cursor.
func (s *Store) ListProjects(ctx context.Context, limit int, after *httpx.Cursor) ([]Project, error) {
	q := `SELECT ` + projectColumns + ` FROM core.projects`
	args := []any{limit + 1}
	if after != nil {
		q += ` WHERE (created_at, id) < ($2, $3)`
		args = append(args, after.At, after.ID)
	}
	q += ` ORDER BY created_at DESC, id DESC LIMIT $1`
	rows, _ := s.pool.Query(ctx, q, args...)
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Project])
}

func (s *Store) CreateAPIKey(ctx context.Context, k APIKey, hash []byte) (APIKey, error) {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx,
			`INSERT INTO core.api_keys (id, project_id, name, prefix, token_hash, created_by) VALUES ($1, $2, $3, $4, $5, $6) RETURNING created_at`,
			k.ID, k.ProjectID, k.Name, k.Prefix, hash, k.CreatedBy).Scan(&k.CreatedAt)
		if err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{ProjectID: &k.ProjectID, Action: audit.APIKeyCreated,
			Target: audit.Target{Type: "api_key", ID: k.ID.String(), Label: k.Name}, Details: map[string]any{"prefix": k.Prefix}})
	})
	return k, err
}

const keyColumns = `id, project_id, name, prefix, created_at, last_used_at, revoked_at, created_by`

func (s *Store) ListAPIKeys(ctx context.Context, projectID uuid.UUID) ([]APIKey, error) {
	rows, _ := s.pool.Query(ctx,
		`SELECT `+keyColumns+` FROM core.api_keys WHERE project_id = $1 ORDER BY created_at DESC, id DESC`, projectID)
	return pgx.CollectRows(rows, pgx.RowToStructByPos[APIKey])
}

// RevokeAPIKey revokes a key of the project. Revoking an already revoked key
// succeeds and keeps the original revocation time.
func (s *Store) RevokeAPIKey(ctx context.Context, projectID, keyID uuid.UUID) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var name, prefix string
		var wasRevoked bool
		err := tx.QueryRow(ctx,
			`SELECT name, prefix, revoked_at IS NOT NULL FROM core.api_keys WHERE project_id = $1 AND id = $2 FOR UPDATE`,
			projectID, keyID).Scan(&name, &prefix, &wasRevoked)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil || wasRevoked {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE core.api_keys SET revoked_at = now() WHERE id = $1`, keyID); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{ProjectID: &projectID, Action: audit.APIKeyRevoked,
			Target: audit.Target{Type: "api_key", ID: keyID.String(), Label: name}, Details: map[string]any{"prefix": prefix}})
	})
}

// Authenticate finds the active key with this token hash and records its use.
func (s *Store) Authenticate(ctx context.Context, hash []byte) (APIKey, error) {
	rows, _ := s.pool.Query(ctx,
		`SELECT `+keyColumns+` FROM core.api_keys WHERE token_hash = $1 AND revoked_at IS NULL`, hash)
	k, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[APIKey])
	if errors.Is(err, pgx.ErrNoRows) {
		return APIKey{}, ErrNotFound
	}
	if err != nil {
		return APIKey{}, err
	}
	if k.LastUsedAt == nil || time.Since(*k.LastUsedAt) > touchEvery {
		if _, err := s.pool.Exec(ctx, `UPDATE core.api_keys SET last_used_at = now() WHERE id = $1`, k.ID); err != nil {
			return APIKey{}, err
		}
	}
	return k, nil
}
