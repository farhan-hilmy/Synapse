package project

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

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

// UpdateProject saves the project's name, retention period and email settings.
func (s *Store) UpdateProject(ctx context.Context, p Project) (Project, error) {
	if p.AllowedSenders == nil {
		p.AllowedSenders = []string{}
	}
	rows, _ := s.pool.Query(ctx,
		`UPDATE core.projects SET name = $2, retention_days = $3, platform_email = $4, allowed_senders = $5 WHERE id = $1
		 RETURNING `+projectColumns, p.ID, p.Name, p.RetentionDays, p.PlatformEmail, p.AllowedSenders)
	out, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[Project])
	if errors.Is(err, pgx.ErrNoRows) {
		return Project{}, ErrNotFound
	}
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
	err := s.pool.QueryRow(ctx,
		`INSERT INTO core.api_keys (id, project_id, name, prefix, token_hash, created_by) VALUES ($1, $2, $3, $4, $5, $6) RETURNING created_at`,
		k.ID, k.ProjectID, k.Name, k.Prefix, hash, k.CreatedBy).Scan(&k.CreatedAt)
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
	tag, err := s.pool.Exec(ctx,
		`UPDATE core.api_keys SET revoked_at = coalesce(revoked_at, now()) WHERE project_id = $1 AND id = $2`,
		projectID, keyID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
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
