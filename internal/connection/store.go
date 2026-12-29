package connection

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"synapse/internal/audit"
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

func target(c Connection) audit.Target {
	return audit.Target{Type: "connection", ID: c.ID.String(), Label: c.Name}
}

func (s *Store) Create(ctx context.Context, c Connection) (out Connection, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		rows, _ := tx.Query(ctx,
			`INSERT INTO core.connections (id, project_id, name, kind, config, secret, enabled)
			 VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING `+columns,
			c.ID, c.ProjectID, c.Name, c.Kind, c.Config, c.SealedSecret, c.Enabled)
		if out, err = pgx.CollectExactlyOneRow(rows, scan); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{ProjectID: &out.ProjectID, Action: audit.ConnectionCreated, Target: target(out),
			Details: map[string]any{"kind": out.Kind, "enabled": out.Enabled, "has_secret": out.HasSecret}})
	})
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

// Update saves name, config, secret and enabled. Kind never changes. The
// audit log gets which fields changed, not their values (a secret's never).
func (s *Store) Update(ctx context.Context, c Connection) (out Connection, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		rows, _ := tx.Query(ctx, `SELECT `+columns+` FROM core.connections WHERE project_id = $1 AND id = $2 FOR UPDATE`, c.ProjectID, c.ID)
		old, err := pgx.CollectExactlyOneRow(rows, scan)
		if err != nil {
			return err
		}
		rows, _ = tx.Query(ctx,
			`UPDATE core.connections SET name = $3, config = $4, secret = $5, enabled = $6, updated_at = now()
			 WHERE project_id = $1 AND id = $2 RETURNING `+columns,
			c.ProjectID, c.ID, c.Name, c.Config, c.SealedSecret, c.Enabled)
		if out, err = pgx.CollectExactlyOneRow(rows, scan); err != nil {
			return err
		}
		var changed []string
		if old.Name != out.Name {
			changed = append(changed, "name")
		}
		if !jsonEqual(old.Config, out.Config) {
			changed = append(changed, "config")
		}
		if !bytes.Equal(old.SealedSecret, out.SealedSecret) {
			changed = append(changed, "secret")
		}
		if old.Enabled != out.Enabled {
			changed = append(changed, "enabled")
		}
		if len(changed) == 0 {
			return nil
		}
		return audit.Record(ctx, tx, audit.Entry{ProjectID: &out.ProjectID, Action: audit.ConnectionUpdated, Target: target(out),
			Details: map[string]any{"changed": changed, "enabled": out.Enabled}})
	})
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
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		rows, _ := tx.Query(ctx, `DELETE FROM core.connections WHERE project_id = $1 AND id = $2 RETURNING `+columns, projectID, id)
		c, err := pgx.CollectExactlyOneRow(rows, scan)
		if err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{ProjectID: &projectID, Action: audit.ConnectionDeleted, Target: target(c),
			Details: map[string]any{"kind": c.Kind}})
	})
	switch {
	case db.IsForeignKeyViolation(err):
		return ErrInUse
	case errors.Is(err, pgx.ErrNoRows):
		return ErrNotFound
	}
	return err
}

// jsonEqual compares two JSON documents by value.
func jsonEqual(a, b []byte) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return bytes.Equal(a, b)
	}
	return reflect.DeepEqual(x, y)
}
