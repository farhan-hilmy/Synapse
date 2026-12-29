package login

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"synapse/internal/access"
	"synapse/internal/audit"
)

// createInvite records an invitation, after checking that the user isn't a
// member yet and that the project hasn't sent too many in the last hour. It
// cancels the user's earlier pending invitations to the project.
func (s *Store) createInvite(ctx context.Context, id, projectID, userID uuid.UUID, email string, role access.Role, invitedBy *uuid.UUID,
	hash []byte, ttl time.Duration, perHour int) (created, expires time.Time, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// One invitation change per project at a time, so the hourly count holds.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM core.projects WHERE id = $1 FOR UPDATE`, projectID); err != nil {
			return err
		}
		var member bool
		var recent int
		if err := tx.QueryRow(ctx, `SELECT
			  EXISTS (SELECT 1 FROM core.memberships WHERE project_id = $1 AND user_id = $2),
			  (SELECT count(*) FROM core.invitations WHERE project_id = $1 AND created_at > now() - interval '1 hour')`,
			projectID, userID).Scan(&member, &recent); err != nil {
			return err
		}
		if member {
			return ErrAlreadyMember
		}
		if recent >= perHour {
			return ErrTooManyInvite
		}
		if _, err := tx.Exec(ctx, `UPDATE core.invitations SET cancelled_at = now()
			WHERE project_id = $1 AND user_id = $2 AND accepted_at IS NULL AND cancelled_at IS NULL`, projectID, userID); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO core.invitations (id, project_id, user_id, role, invited_by, token_hash, expires_at)
			VALUES ($1, $2, $3, $4, $5, $6, now() + make_interval(secs => $7))
			RETURNING created_at, expires_at`,
			id, projectID, userID, role, invitedBy, hash, ttl.Seconds()).Scan(&created, &expires); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{ProjectID: &projectID, Action: audit.InvitationSent,
			Target: userTarget(userID, email), Details: map[string]any{"role": role, "invitation_id": id.String()}})
	})
	return created, expires, err
}

// pending is the condition of an invitation that can still be accepted.
const pending = `i.accepted_at IS NULL AND i.cancelled_at IS NULL AND i.expires_at > now()`

func (s *Store) pendingInvites(ctx context.Context, projectID uuid.UUID) ([]Invitation, error) {
	rows, _ := s.pool.Query(ctx, `
		SELECT i.id, u.email, i.role, coalesce(b.email, ''), i.created_at, i.expires_at
		FROM core.invitations i JOIN core.users u ON u.id = i.user_id LEFT JOIN core.users b ON b.id = i.invited_by
		WHERE i.project_id = $1 AND `+pending+`
		ORDER BY i.created_at DESC`, projectID)
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Invitation])
}

func (s *Store) cancelInvite(ctx context.Context, projectID, id uuid.UUID) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var userID uuid.UUID
		var email string
		var role access.Role
		err := tx.QueryRow(ctx, `UPDATE core.invitations i SET cancelled_at = now()
			FROM core.users u
			WHERE i.project_id = $1 AND i.id = $2 AND `+pending+` AND u.id = i.user_id
			RETURNING u.id, u.email, i.role`, projectID, id).Scan(&userID, &email, &role)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNoInvite
		}
		if err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{ProjectID: &projectID, Action: audit.InvitationCancelled,
			Target: userTarget(userID, email), Details: map[string]any{"role": role, "invitation_id": id.String()}})
	})
}

func (s *Store) lookupInvite(ctx context.Context, hash []byte) (InviteDetails, error) {
	var d InviteDetails
	err := s.pool.QueryRow(ctx, `
		SELECT p.name, u.email, i.role
		FROM core.invitations i JOIN core.users u ON u.id = i.user_id JOIN core.projects p ON p.id = i.project_id
		WHERE i.token_hash = $1 AND `+pending+` AND u.disabled_at IS NULL`, hash).Scan(&d.ProjectName, &d.Email, &d.Role)
	if errors.Is(err, pgx.ErrNoRows) {
		return InviteDetails{}, ErrInvalidInvite
	}
	return d, err
}

// acceptInvite marks the invitation accepted, adds the membership and starts
// a session, in one transaction. (core.memberships belongs to package user;
// accepting an invitation is the one place this package writes it.)
func (s *Store) acceptInvite(ctx context.Context, hash, sessionHash []byte, idle, max time.Duration) (uuid.UUID, error) {
	var projectID, userID uuid.UUID
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var role access.Role
		var inviteID uuid.UUID
		var email string
		err := tx.QueryRow(ctx, `
			UPDATE core.invitations i SET accepted_at = now()
			FROM core.users u
			WHERE i.token_hash = $1 AND `+pending+` AND u.id = i.user_id AND u.disabled_at IS NULL
			RETURNING i.id, i.project_id, i.user_id, i.role, u.email`, hash).Scan(&inviteID, &projectID, &userID, &role, &email)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrInvalidInvite
		}
		if err != nil {
			return err
		}
		// The same lock as membership changes (package user), so they run one at a time.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM core.projects WHERE id = $1 FOR UPDATE`, projectID); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO core.memberships (project_id, user_id, role) VALUES ($1, $2, $3)
			ON CONFLICT (project_id, user_id) DO NOTHING`, projectID, userID, role)
		if err != nil {
			return err
		}
		if err := startSession(ctx, tx, sessionHash, userID, idle, max); err != nil {
			return err
		}
		ctx := audit.AsUser(ctx, userID, email)
		if err := audit.Record(ctx, tx, audit.Entry{ProjectID: &projectID, Action: audit.InvitationAccepted,
			Target:  userTarget(userID, email),
			Details: map[string]any{"role": role, "invitation_id": inviteID.String(), "joined": tag.RowsAffected() == 1}}); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{Action: audit.LoginSucceeded, Target: userTarget(userID, email),
			Details: map[string]any{"method": "invitation"}})
	})
	return projectID, err
}
