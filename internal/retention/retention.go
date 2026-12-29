// Package retention deletes data older than each project's retention period:
// finished events (with their deliveries and attempts), poll runs, and
// finished exports with their files in object storage (ARCHITECTURE.md §6);
// and audit log entries older than 365 days, whatever the project's retention.
package retention

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// lockID keeps two Synapse instances from running the job at the same time.
const lockID int64 = 0x53594e5245544e // "SYNRETN"

// Storage deletes export files.
type Storage interface {
	Delete(ctx context.Context, key string) error
}

// Options tune the job. Zero values take the defaults.
type Options struct {
	Interval   time.Duration // time between runs (default 1 h)
	BatchSize  int           // rows per DELETE (default 1000)
	MaxBatches int           // batches per kind per run, so one run can't go on for ever (default 100)
}

func (o *Options) defaults() {
	if o.Interval <= 0 {
		o.Interval = time.Hour
	}
	if o.BatchSize <= 0 {
		o.BatchSize = 1000
	}
	if o.MaxBatches <= 0 {
		o.MaxBatches = 100
	}
}

// Result counts what one run deleted.
type Result struct {
	Events      int // with their deliveries and delivery attempts
	PollRuns    int
	Exports     int // with their artifact rows
	AuditLog    int // audit entries older than 365 days
	Files       int // export files removed from object storage
	FilesFailed int // files that couldn't be removed; their exports are kept for the next run
}

// Job deletes old data.
type Job struct {
	pool    *pgxpool.Pool
	storage Storage
	log     *slog.Logger
	opts    Options
}

func New(pool *pgxpool.Pool, storage Storage, log *slog.Logger, opts Options) *Job {
	opts.defaults()
	return &Job{pool: pool, storage: storage, log: log, opts: opts}
}

// Run runs the job now and then every Interval until ctx is cancelled.
func (j *Job) Run(ctx context.Context) {
	t := time.NewTicker(j.opts.Interval)
	defer t.Stop()
	for {
		if res, ran, err := j.RunOnce(ctx); err != nil && ctx.Err() == nil {
			j.log.Error("retention run failed", "error", err)
		} else if ran {
			j.log.Info("retention run", "events", res.Events, "poll_runs", res.PollRuns,
				"exports", res.Exports, "files", res.Files, "files_failed", res.FilesFailed, "audit_log", res.AuditLog)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// RunOnce deletes everything that is past its project's retention. It returns
// ran=false when another instance holds the job's lock.
func (j *Job) RunOnce(ctx context.Context) (Result, bool, error) {
	conn, err := j.pool.Acquire(ctx)
	if err != nil {
		return Result{}, false, err
	}
	defer conn.Release()
	var got bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, lockID).Scan(&got); err != nil || !got {
		return Result{}, false, err
	}
	defer conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, lockID) //nolint:errcheck

	var res Result
	// Pending events are kept however old they are: they still have work to do.
	if res.Events, err = j.deleteBatches(ctx, `
		DELETE FROM msg.events WHERE id IN (
			SELECT e.id FROM msg.events e JOIN core.projects p ON p.id = e.project_id
			WHERE e.status <> 'pending' AND e.received_at < now() - make_interval(days => p.retention_days)
			LIMIT $1)`); err != nil {
		return res, true, fmt.Errorf("delete events: %w", err)
	}
	if res.PollRuns, err = j.deleteBatches(ctx, `
		DELETE FROM ops.poll_runs WHERE id IN (
			SELECT r.id FROM ops.poll_runs r JOIN core.projects p ON p.id = r.project_id
			WHERE r.started_at < now() - make_interval(days => p.retention_days)
			LIMIT $1)`); err != nil {
		return res, true, fmt.Errorf("delete poll runs: %w", err)
	}
	if err := j.deleteExports(ctx, &res); err != nil {
		return res, true, fmt.Errorf("delete exports: %w", err)
	}
	// The table refuses to delete younger entries (migration 0015).
	if res.AuditLog, err = j.deleteBatches(ctx, `
		DELETE FROM core.audit_log WHERE id IN (
			SELECT id FROM core.audit_log WHERE at < now() - interval '365 days' LIMIT $1)`); err != nil {
		return res, true, fmt.Errorf("delete audit log: %w", err)
	}
	return res, true, nil
}

// deleteBatches runs a DELETE … LIMIT $1 until it deletes less than a full
// batch, so no single statement holds locks on many rows for long.
func (j *Job) deleteBatches(ctx context.Context, query string) (int, error) {
	total := 0
	for range j.opts.MaxBatches {
		tag, err := j.pool.Exec(ctx, query, j.opts.BatchSize)
		if err != nil {
			return total, err
		}
		n := int(tag.RowsAffected())
		total += n
		if n < j.opts.BatchSize {
			break
		}
	}
	return total, nil
}

type oldExport struct {
	id        uuid.UUID
	objectKey *string
}

// deleteExports removes finished exports past retention. The file goes first;
// an export whose file can't be removed stays, so the file isn't orphaned and
// the next run tries again.
func (j *Job) deleteExports(ctx context.Context, res *Result) error {
	failed := map[uuid.UUID]bool{}
	for range j.opts.MaxBatches {
		rows, _ := j.pool.Query(ctx, `
			SELECT x.id, a.object_key
			FROM report.exports x
			JOIN core.projects p ON p.id = x.project_id
			LEFT JOIN report.artifacts a ON a.export_id = x.id
			WHERE x.status IN ('succeeded','failed') AND x.requested_at < now() - make_interval(days => p.retention_days)
			  AND NOT (x.id = ANY($2))
			ORDER BY x.requested_at LIMIT $1`, j.opts.BatchSize, keys(failed))
		batch, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (oldExport, error) {
			var e oldExport
			return e, r.Scan(&e.id, &e.objectKey)
		})
		if err != nil {
			return err
		}
		for _, e := range batch {
			if e.objectKey != nil {
				if err := j.storage.Delete(ctx, *e.objectKey); err != nil {
					failed[e.id] = true
					res.FilesFailed++
					j.log.Warn("retention: export file not deleted; will retry", "export_id", e.id, "error", err)
					continue
				}
				res.Files++
			}
			if _, err := j.pool.Exec(ctx, `DELETE FROM report.exports WHERE id = $1`, e.id); err != nil {
				return err
			}
			res.Exports++
		}
		if len(batch) < j.opts.BatchSize {
			return nil
		}
	}
	return nil
}

func keys(m map[uuid.UUID]bool) []uuid.UUID {
	out := make([]uuid.UUID, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
