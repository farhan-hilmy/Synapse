package delivery

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"synapse/internal/audit"
)

// Repo holds the delivery state transitions (ARCHITECTURE.md §5, "State machines").
// Every transition that ends a delivery also recomputes its event's status in
// the same transaction, with the event row locked so that two deliveries of
// one event finishing at once can't both read the other as unfinished.
type Repo struct{ pool *pgxpool.Pool }

func NewRepo(pool *pgxpool.Pool) *Repo { return &Repo{pool: pool} }

// ErrLostLease means the delivery is no longer ours: the lease expired and the
// reaper (or another worker) took it over. The attempt's result is discarded.
var ErrLostLease = errors.New("delivery lease lost")

var (
	ErrNotFound   = errors.New("delivery not found")
	ErrNotDead    = errors.New("delivery is not dead")
	ErrNoEndpoint = errors.New("delivery destination was deleted")
)

// job is a claimed delivery with what's needed to send it.
type job struct {
	Delivery
	ProjectSlug string
	EventType   string
	ReceivedAt  time.Time
	Payload     json.RawMessage
}

// claim takes one due delivery: status in_progress, attempts+1, a lease.
func (r *Repo) claim(ctx context.Context, lease time.Duration) (*job, error) {
	var j job
	err := r.pool.QueryRow(ctx, `
		WITH next AS (
			SELECT id FROM msg.deliveries
			WHERE status = 'pending' AND next_attempt_at <= now()
			ORDER BY next_attempt_at
			LIMIT 1
			FOR UPDATE SKIP LOCKED
		)
		UPDATE msg.deliveries d
		SET status = 'in_progress', attempts = d.attempts + 1, locked_until = now() + $1::interval
		FROM next WHERE d.id = next.id
		RETURNING d.id, d.project_id, d.event_id, d.route_id, d.route_name, d.destination_connection_id,
		          d.attempts, d.max_attempts`, lease).
		Scan(&j.ID, &j.ProjectID, &j.EventID, &j.RouteID, &j.RouteName, &j.DestinationConnectionID, &j.Attempts, &j.MaxAttempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	err = r.pool.QueryRow(ctx, `
		SELECT e.type, e.received_at, e.payload, p.slug
		FROM msg.events e JOIN core.projects p ON p.id = e.project_id
		WHERE e.id = $1`, j.EventID).Scan(&j.EventType, &j.ReceivedAt, &j.Payload, &j.ProjectSlug)
	return &j, err
}

// attemptResult is what one attempt produced.
type attemptResult struct {
	StartedAt  time.Time
	Duration   time.Duration
	HTTPStatus *int
	Outcome    Outcome
	Error      string // "" on success
	Excerpt    *string
}

// finish records an attempt and moves the delivery to its next state:
// succeeded, pending again after retryIn, or dead.
func (r *Repo) finish(ctx context.Context, j *job, res attemptResult, retryIn time.Duration) error {
	next := StatusPending
	switch {
	case res.Outcome == OutcomeSuccess:
		next = StatusSucceeded
	case res.Outcome == OutcomePermanent, j.Attempts >= j.MaxAttempts:
		next = StatusDead
	}
	var lastErr *string
	if res.Error != "" {
		lastErr = &res.Error
	}

	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM msg.events WHERE id = $1 FOR UPDATE`, j.EventID); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `
			UPDATE msg.deliveries SET
				status = $3, locked_until = NULL, last_error = $4,
				next_attempt_at = CASE WHEN $3 = 'pending' THEN now() + $5::interval ELSE next_attempt_at END,
				completed_at = CASE WHEN $3 IN ('succeeded','dead') THEN now() END
			WHERE id = $1 AND status = 'in_progress' AND attempts = $2`,
			j.ID, j.Attempts, next, lastErr, retryIn)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrLostLease
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO ops.delivery_attempts
				(project_id, delivery_id, attempt, started_at, duration_ms, http_status, outcome, error, response_excerpt)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			j.ProjectID, j.ID, j.Attempts, res.StartedAt, res.Duration.Milliseconds(), res.HTTPStatus, res.Outcome, lastErr, res.Excerpt); err != nil {
			return err
		}
		if next == StatusSucceeded || next == StatusDead {
			return recomputeEvent(ctx, tx, j.EventID)
		}
		return nil
	})
}

// recomputeEvent sets the event's status from its deliveries:
// any unfinished → pending; else any dead → failed; else delivered.
func recomputeEvent(ctx context.Context, tx pgx.Tx, eventID uuid.UUID) error {
	_, err := tx.Exec(ctx, `
		WITH s AS (
			SELECT bool_or(status IN ('pending','in_progress')) AS open,
			       bool_or(status = 'dead') AS dead
			FROM msg.deliveries WHERE event_id = $1
		)
		UPDATE msg.events e SET
			status = CASE WHEN s.open THEN 'pending' WHEN s.dead THEN 'failed' ELSE 'delivered' END,
			completed_at = CASE WHEN s.open THEN NULL ELSE now() END
		FROM s WHERE e.id = $1`, eventID)
	return err
}

// expired returns in-progress deliveries whose lease ran out (the worker
// stopped mid-attempt), locked for the caller's transaction-free handling.
func (r *Repo) expired(ctx context.Context, limit int) ([]*job, error) {
	rows, _ := r.pool.Query(ctx, `
		SELECT id, project_id, event_id, attempts, max_attempts
		FROM msg.deliveries
		WHERE status = 'in_progress' AND locked_until < now()
		ORDER BY locked_until LIMIT $1`, limit)
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (*job, error) {
		var j job
		err := row.Scan(&j.ID, &j.ProjectID, &j.EventID, &j.Attempts, &j.MaxAttempts)
		return &j, err
	})
}

// Retry gives a dead delivery a fresh attempt budget and makes it due now.
// Its event goes back to pending.
func (r *Repo) Retry(ctx context.Context, projectID, id uuid.UUID) error {
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		var eventID uuid.UUID
		var status Status
		var dest *uuid.UUID
		err := tx.QueryRow(ctx,
			`SELECT event_id, status, destination_connection_id FROM msg.deliveries WHERE project_id = $1 AND id = $2`,
			projectID, id).Scan(&eventID, &status, &dest)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if status != StatusDead {
			return ErrNotDead
		}
		if dest == nil {
			return ErrNoEndpoint
		}
		if _, err := tx.Exec(ctx, `SELECT 1 FROM msg.events WHERE id = $1 FOR UPDATE`, eventID); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `
			UPDATE msg.deliveries SET status = 'pending', attempts = 0, next_attempt_at = now(), completed_at = NULL
			WHERE id = $1 AND status = 'dead'`, id)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotDead
		}
		if err := recomputeEvent(ctx, tx, eventID); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{ProjectID: &projectID, Action: audit.DeliveryRetried,
			Target:  audit.Target{Type: "delivery", ID: id.String()},
			Details: map[string]any{"event_id": eventID.String(), "destination_connection_id": dest.String()}})
	})
}
