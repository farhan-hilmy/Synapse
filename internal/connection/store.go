package connection

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"synapse/internal/platform/db"
	"synapse/internal/platform/httpx"
)

// Store is the Postgres repository for core.connections. Every method is
// scoped by project id.
type Store struct{ pool *pgxpool.Pool }

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

const columns = `id, project_id, name, kind, config, secret, enabled, created_at, updated_at`

func scan(row pgx.CollectableRow) (Connection, error) {
	var c Connection
	err := row.Scan(&c.ID, &c.ProjectID, &c.Name, &c.Kind, &c.Config, &c.SealedSecret, &c.Enabled, &c.CreatedAt, &c.UpdatedAt)
	c.HasSecret = c.SealedSecret != nil
	return c, err
}

func (s *Store) Create(ctx context.Context, c Connection) (Connection, error) {
	rows, _ := s.pool.Query(ctx,
		`INSERT INTO core.connections (id, project_id, name, kind, config, secret, enabled)
		 VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING `+columns,
		c.ID, c.ProjectID, c.Name, c.Kind, c.Config, c.SealedSecret, c.Enabled)
	out, err := pgx.CollectExactlyOneRow(rows, scan)
	if db.IsUniqueViolation(err) {
		return Connection{}, ErrNameTaken
	}
	return out, err
}

func (s *Store) Get(ctx context.Context, projectID, id uuid.UUID) (Connection, error) {
	rows, _ := s.pool.Query(ctx, `SELECT `+columns+` FROM core.connections WHERE project_id = $1 AND id = $2`, projectID, id)
	c, err := pgx.CollectExactlyOneRow(rows, scan)
	if errors.Is(err, pgx.ErrNoRows) {
		return Connection{}, ErrNotFound
	}
	return c, err
}

// GetUnscoped finds a connection by id alone. Only for endpoints that are
// authenticated by the connection itself (webhooks), never by a project key.
func (s *Store) GetUnscoped(ctx context.Context, id uuid.UUID) (Connection, error) {
	rows, _ := s.pool.Query(ctx, `SELECT `+columns+` FROM core.connections WHERE id = $1`, id)
	c, err := pgx.CollectExactlyOneRow(rows, scan)
	if errors.Is(err, pgx.ErrNoRows) {
		return Connection{}, ErrNotFound
	}
	return c, err
}

// List returns up to limit+1 connections of the project, newest first, after the cursor.
func (s *Store) List(ctx context.Context, projectID uuid.UUID, limit int, after *httpx.Cursor) ([]Connection, error) {
	q := `SELECT ` + columns + ` FROM core.connections WHERE project_id = $1`
	args := []any{projectID, limit + 1}
	if after != nil {
		q += ` AND (created_at, id) < ($3, $4)`
		args = append(args, after.At, after.ID)
	}
	rows, _ := s.pool.Query(ctx, q+` ORDER BY created_at DESC, id DESC LIMIT $2`, args...)
	return pgx.CollectRows(rows, scan)
}

// Update saves name, config, secret and enabled. Kind never changes.
func (s *Store) Update(ctx context.Context, c Connection) (Connection, error) {
	rows, _ := s.pool.Query(ctx,
		`UPDATE core.connections SET name = $3, config = $4, secret = $5, enabled = $6, updated_at = now()
		 WHERE project_id = $1 AND id = $2 RETURNING `+columns,
		c.ProjectID, c.ID, c.Name, c.Config, c.SealedSecret, c.Enabled)
	out, err := pgx.CollectExactlyOneRow(rows, scan)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return Connection{}, ErrNotFound
	case db.IsUniqueViolation(err):
		return Connection{}, ErrNameTaken
	}
	return out, err
}

// Delete removes the connection; routes that use it as their source go with it.
// It fails with ErrInUse while a route delivers to it.
func (s *Store) Delete(ctx context.Context, projectID, id uuid.UUID) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM core.connections WHERE project_id = $1 AND id = $2`, projectID, id)
	if db.IsForeignKeyViolation(err) {
		return ErrInUse
	}
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}
