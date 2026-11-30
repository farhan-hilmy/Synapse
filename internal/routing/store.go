package routing

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"synapse/internal/platform/db"
	"synapse/internal/platform/httpx"
)

// Store is the Postgres repository for core.routes. Every method is scoped by project id.
type Store struct{ pool *pgxpool.Pool }

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

const columns = `id, project_id, name, source_connection_id, event_type, filter, destination_connection_id,
	max_attempts, enabled, created_at, updated_at`

func scan(row pgx.CollectableRow) (Route, error) {
	var r Route
	var rawFilter []byte
	err := row.Scan(&r.ID, &r.ProjectID, &r.Name, &r.SourceConnectionID, &r.EventType, &rawFilter,
		&r.DestinationConnectionID, &r.MaxAttempts, &r.Enabled, &r.CreatedAt, &r.UpdatedAt)
	if err != nil {
		return r, err
	}
	return r, json.Unmarshal(rawFilter, &r.Filter)
}

func (s *Store) Create(ctx context.Context, r Route) (Route, error) {
	f, err := json.Marshal(r.Filter)
	if err != nil {
		return Route{}, err
	}
	rows, _ := s.pool.Query(ctx,
		`INSERT INTO core.routes (id, project_id, name, source_connection_id, event_type, filter,
		   destination_connection_id, max_attempts, enabled)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) RETURNING `+columns,
		r.ID, r.ProjectID, r.Name, r.SourceConnectionID, r.EventType, f, r.DestinationConnectionID, r.MaxAttempts, r.Enabled)
	out, err := pgx.CollectExactlyOneRow(rows, scan)
	if db.IsUniqueViolation(err) {
		return Route{}, ErrNameTaken
	}
	return out, err
}

func (s *Store) Get(ctx context.Context, projectID, id uuid.UUID) (Route, error) {
	rows, _ := s.pool.Query(ctx, `SELECT `+columns+` FROM core.routes WHERE project_id = $1 AND id = $2`, projectID, id)
	r, err := pgx.CollectExactlyOneRow(rows, scan)
	if errors.Is(err, pgx.ErrNoRows) {
		return Route{}, ErrNotFound
	}
	return r, err
}

// List returns up to limit+1 routes of the project, newest first, after the cursor.
func (s *Store) List(ctx context.Context, projectID uuid.UUID, limit int, after *httpx.Cursor) ([]Route, error) {
	q := `SELECT ` + columns + ` FROM core.routes WHERE project_id = $1`
	args := []any{projectID, limit + 1}
	if after != nil {
		q += ` AND (created_at, id) < ($3, $4)`
		args = append(args, after.At, after.ID)
	}
	rows, _ := s.pool.Query(ctx, q+` ORDER BY created_at DESC, id DESC LIMIT $2`, args...)
	return pgx.CollectRows(rows, scan)
}

func (s *Store) Update(ctx context.Context, r Route) (Route, error) {
	f, err := json.Marshal(r.Filter)
	if err != nil {
		return Route{}, err
	}
	rows, _ := s.pool.Query(ctx,
		`UPDATE core.routes SET name = $3, source_connection_id = $4, event_type = $5, filter = $6,
		   destination_connection_id = $7, max_attempts = $8, enabled = $9, updated_at = now()
		 WHERE project_id = $1 AND id = $2 RETURNING `+columns,
		r.ProjectID, r.ID, r.Name, r.SourceConnectionID, r.EventType, f, r.DestinationConnectionID, r.MaxAttempts, r.Enabled)
	out, err := pgx.CollectExactlyOneRow(rows, scan)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return Route{}, ErrNotFound
	case db.IsUniqueViolation(err):
		return Route{}, ErrNameTaken
	}
	return out, err
}

// Enabled returns the project's enabled routes. q may be a transaction, so
// ingest sees the routes and writes deliveries consistently.
func Enabled(ctx context.Context, q db.Querier, projectID uuid.UUID) ([]Route, error) {
	rows, _ := q.Query(ctx, `SELECT `+columns+` FROM core.routes WHERE project_id = $1 AND enabled ORDER BY created_at, id`, projectID)
	return pgx.CollectRows(rows, scan)
}

func (s *Store) Delete(ctx context.Context, projectID, id uuid.UUID) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM core.routes WHERE project_id = $1 AND id = $2`, projectID, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}
