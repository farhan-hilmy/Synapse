// Package poller pulls events from applications that can't send webhooks:
// it polls each poll_http connection's REST API on its interval and ingests
// new ready items (ARCHITECTURE.md §6, "Poll cycle"; §7.2).
package poller

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"synapse/internal/connection"
)

// Run is one recorded poll.
type Run struct {
	ID           int64     `json:"id"`
	ConnectionID uuid.UUID `json:"connection_id"`
	Trigger      string    `json:"trigger"` // "schedule" or "manual"
	StartedAt    time.Time `json:"started_at"`
	DurationMS   int64     `json:"duration_ms"`
	ItemsSeen    int       `json:"items_seen"`
	ItemsReady   int       `json:"items_ready"`
	ItemsNew     int       `json:"items_new"`
	Error        *string   `json:"error"`
	// Warning: the poll worked but may have missed items (a busy list). Not a failure.
	Warning *string `json:"warning"`
}

var (
	ErrNotFound = errors.New("connection not found")
	ErrBusy     = errors.New("a poll of this connection is already running")
	ErrNotPoll  = errors.New("not a poll_http connection")
	ErrDisabled = errors.New("connection is disabled")
)

type Repo struct{ pool *pgxpool.Pool }

func NewRepo(pool *pgxpool.Pool) *Repo { return &Repo{pool: pool} }

const connColumns = `id, project_id, name, kind, config, secret, enabled, created_at, updated_at`

func scanConn(row pgx.Row) (connection.Connection, error) {
	var c connection.Connection
	err := row.Scan(&c.ID, &c.ProjectID, &c.Name, &c.Kind, &c.Config, &c.SealedSecret, &c.Enabled, &c.CreatedAt, &c.UpdatedAt)
	c.HasSecret = c.SealedSecret != nil
	return c, err
}

// claimDue takes the poll_http connection that is most overdue, holds it for
// lease, and schedules its next poll one interval from now.
func (r *Repo) claimDue(ctx context.Context, lease time.Duration) (*connection.Connection, error) {
	row := r.pool.QueryRow(ctx, `
		WITH next AS (
			SELECT id FROM core.connections
			WHERE kind = 'poll_http' AND enabled
			  AND coalesce(next_poll_at, '-infinity') <= now()
			  AND coalesce(poll_locked_until, '-infinity') < now()
			ORDER BY next_poll_at NULLS FIRST
			LIMIT 1
			FOR UPDATE SKIP LOCKED
		)
		UPDATE core.connections c SET
			poll_locked_until = now() + $1::interval,
			next_poll_at = now() + make_interval(secs => (c.config->>'interval_sec')::int)
		FROM next WHERE c.id = next.id
		RETURNING c.id, c.project_id, c.name, c.kind, c.config, c.secret, c.enabled, c.created_at, c.updated_at`, lease)
	c, err := scanConn(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// claimOne takes a specific connection for a manual poll.
func (r *Repo) claimOne(ctx context.Context, projectID, id uuid.UUID, lease time.Duration) (*connection.Connection, error) {
	var c connection.Connection
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		var locked bool
		var err error
		c, err = scanConnLocked(ctx, tx, projectID, id, &locked)
		if err != nil {
			return err
		}
		switch {
		case c.Kind != connection.KindPollHTTP:
			return ErrNotPoll
		case !c.Enabled:
			return ErrDisabled
		case locked:
			return ErrBusy
		}
		_, err = tx.Exec(ctx, `UPDATE core.connections SET poll_locked_until = now() + $2::interval WHERE id = $1`, id, lease)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &c, nil
}

func scanConnLocked(ctx context.Context, tx pgx.Tx, projectID, id uuid.UUID, locked *bool) (connection.Connection, error) {
	var c connection.Connection
	err := tx.QueryRow(ctx, `
		SELECT `+connColumns+`, coalesce(poll_locked_until, '-infinity') >= now()
		FROM core.connections WHERE project_id = $1 AND id = $2 FOR UPDATE`, projectID, id).
		Scan(&c.ID, &c.ProjectID, &c.Name, &c.Kind, &c.Config, &c.SealedSecret, &c.Enabled, &c.CreatedAt, &c.UpdatedAt, locked)
	if errors.Is(err, pgx.ErrNoRows) {
		return c, ErrNotFound
	}
	c.HasSecret = c.SealedSecret != nil
	return c, err
}

// release ends the poll's lease.
func (r *Repo) release(ctx context.Context, id uuid.UUID) error {
	_, err := r.pool.Exec(ctx, `UPDATE core.connections SET poll_locked_until = NULL WHERE id = $1`, id)
	return err
}

// knownKeys returns which of the idempotency keys already have events, so a
// poll skips detail requests for items it has seen before.
func (r *Repo) knownKeys(ctx context.Context, projectID uuid.UUID, keys []string) (map[string]bool, error) {
	rows, _ := r.pool.Query(ctx,
		`SELECT idempotency_key FROM msg.events WHERE project_id = $1 AND idempotency_key = ANY($2)`, projectID, keys)
	found, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(found))
	for _, k := range found {
		out[k] = true
	}
	return out, nil
}

// previousItemsSeen returns how many items the connection's last successful
// poll saw, or nil when there is none.
func (r *Repo) previousItemsSeen(ctx context.Context, connectionID uuid.UUID) (*int, error) {
	var n int
	err := r.pool.QueryRow(ctx, `
		SELECT items_seen FROM ops.poll_runs
		WHERE connection_id = $1 AND error IS NULL
		ORDER BY started_at DESC, id DESC LIMIT 1`, connectionID).Scan(&n)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &n, nil
}

// record saves the poll and returns it with its id.
func (r *Repo) record(ctx context.Context, c *connection.Connection, run Run) (Run, error) {
	err := r.pool.QueryRow(ctx, `
		INSERT INTO ops.poll_runs (project_id, connection_id, trigger, started_at, duration_ms, items_seen, items_ready, items_new, error, warning)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10) RETURNING id`,
		c.ProjectID, c.ID, run.Trigger, run.StartedAt, run.DurationMS, run.ItemsSeen, run.ItemsReady, run.ItemsNew, run.Error, run.Warning).Scan(&run.ID)
	return run, err
}
