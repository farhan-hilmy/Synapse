package export

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"synapse/internal/audit"
	"synapse/internal/platform/httpx"
)

var ErrNotFound = errors.New("export not found")

type Repo struct{ pool *pgxpool.Pool }

func NewRepo(pool *pgxpool.Pool) *Repo { return &Repo{pool: pool} }

// eventFilter is the WHERE clause shared by counting and reading rows.
const eventFilter = `
	FROM msg.events
	WHERE project_id = $1
	  AND ($2::text IS NULL OR type = $2)
	  AND ($3::text IS NULL OR status = $3)
	  AND ($4::uuid IS NULL OR source_connection_id = $4)
	  AND ($5::timestamptz IS NULL OR received_at >= $5)
	  AND ($6::timestamptz IS NULL OR received_at < $6)`

func filterArgs(projectID uuid.UUID, q Query) []any {
	str := func(s string) *string {
		if s == "" {
			return nil
		}
		return &s
	}
	return []any{projectID, str(q.Type), str(q.Status), q.SourceConnectionID, q.From, q.To}
}

// count returns how many events the query selects.
func (r *Repo) count(ctx context.Context, projectID uuid.UUID, q Query) (int, error) {
	var n int
	err := r.pool.QueryRow(ctx, `SELECT count(*)`+eventFilter, filterArgs(projectID, q)...).Scan(&n)
	return n, err
}

// eachRow streams the selected events, oldest first.
func (r *Repo) eachRow(ctx context.Context, projectID uuid.UUID, q Query, fn func(row) error) (int, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT id, type, status, source_connection_id, received_at, completed_at, payload`+eventFilter+` ORDER BY received_at, id`,
		filterArgs(projectID, q)...)
	if err != nil {
		return 0, err
	}
	var rw row
	n := 0
	_, err = pgx.ForEachRow(rows, []any{&rw.ID, &rw.Type, &rw.Status, &rw.SourceConnectionID, &rw.ReceivedAt, &rw.CompletedAt, &rw.Payload},
		func() error { n++; return fn(rw) })
	return n, err
}

// Request validates and queues an export. A bad request is a *FieldError,
// including a query that selects more than maxRows events.
func (r *Repo) Request(ctx context.Context, projectID uuid.UUID, format Format, q Query, fields []string, maxRows int) (Export, error) {
	if fields == nil {
		fields = []string{}
	}
	if err := validate(format, q, fields); err != nil {
		return Export{}, err
	}
	n, err := r.count(ctx, projectID, q)
	if err != nil {
		return Export{}, err
	}
	if n > maxRows {
		return Export{}, &FieldError{Field: "query",
			Message: fmt.Sprintf("selects %d events; an export can hold at most %d, so narrow it with type, from or to", n, maxRows)}
	}
	return r.create(ctx, Export{ID: uuid.Must(uuid.NewV7()), ProjectID: projectID, Format: format, Query: q, Fields: fields})
}

func (r *Repo) create(ctx context.Context, e Export) (Export, error) {
	q, _ := json.Marshal(e.Query)
	f, _ := json.Marshal(e.Fields)
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			INSERT INTO report.exports (id, project_id, format, query, fields, status)
			VALUES ($1, $2, $3, $4, $5, 'queued') RETURNING status, requested_at`,
			e.ID, e.ProjectID, e.Format, q, f).Scan(&e.Status, &e.RequestedAt); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Entry{ProjectID: &e.ProjectID, Action: audit.ExportRequested,
			Target:  audit.Target{Type: "export", ID: e.ID.String()},
			Details: map[string]any{"format": e.Format, "query": e.Query, "fields": e.Fields}})
	})
	return e, err
}

const exportColumns = `x.id, x.project_id, x.format, x.query, x.fields, x.status, x.error, x.row_count, x.attempts,
	x.requested_at, x.started_at, x.finished_at, a.id, a.object_key, a.content_type, a.size_bytes, a.sha256`

func scanExport(row pgx.CollectableRow) (Export, error) {
	var e Export
	var q, f []byte
	var aID *uuid.UUID
	var aKey, aType, aSHA *string
	var aSize *int64
	if err := row.Scan(&e.ID, &e.ProjectID, &e.Format, &q, &f, &e.Status, &e.Error, &e.RowCount, &e.Attempts,
		&e.RequestedAt, &e.StartedAt, &e.FinishedAt, &aID, &aKey, &aType, &aSize, &aSHA); err != nil {
		return e, err
	}
	if aID != nil {
		e.Artifact = &Artifact{ID: *aID, ObjectKey: *aKey, ContentType: *aType, SizeBytes: *aSize, SHA256: *aSHA}
	}
	if err := json.Unmarshal(q, &e.Query); err != nil {
		return e, err
	}
	return e, json.Unmarshal(f, &e.Fields)
}

func (r *Repo) Get(ctx context.Context, projectID, id uuid.UUID) (Export, error) {
	rows, _ := r.pool.Query(ctx, `SELECT `+exportColumns+`
		FROM report.exports x LEFT JOIN report.artifacts a ON a.export_id = x.id
		WHERE x.project_id = $1 AND x.id = $2`, projectID, id)
	e, err := pgx.CollectExactlyOneRow(rows, scanExport)
	if errors.Is(err, pgx.ErrNoRows) {
		return Export{}, ErrNotFound
	}
	return e, err
}

func (r *Repo) List(ctx context.Context, projectID uuid.UUID, limit int, after *httpx.Cursor) ([]Export, error) {
	q := `SELECT ` + exportColumns + `
		FROM report.exports x LEFT JOIN report.artifacts a ON a.export_id = x.id
		WHERE x.project_id = $1`
	args := []any{projectID, limit + 1}
	if after != nil {
		q += ` AND (x.requested_at, x.id) < ($3, $4)`
		args = append(args, after.At, after.ID)
	}
	rows, _ := r.pool.Query(ctx, q+` ORDER BY x.requested_at DESC, x.id DESC LIMIT $2`, args...)
	return pgx.CollectRows(rows, scanExport)
}

// claim takes one export to build: a queued one whose retry delay is over,
// or a running one whose worker stopped (lease expired).
func (r *Repo) claim(ctx context.Context, lease time.Duration) (*Export, error) {
	var id uuid.UUID
	err := r.pool.QueryRow(ctx, `
		WITH next AS (
			SELECT id FROM report.exports
			WHERE status IN ('queued','running') AND coalesce(locked_until, '-infinity') < now()
			ORDER BY requested_at LIMIT 1 FOR UPDATE SKIP LOCKED
		)
		UPDATE report.exports x SET status = 'running', attempts = x.attempts + 1,
			locked_until = now() + $1::interval, started_at = coalesce(x.started_at, now())
		FROM next WHERE x.id = next.id RETURNING x.id`, lease).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rows, _ := r.pool.Query(ctx, `SELECT `+exportColumns+`
		FROM report.exports x LEFT JOIN report.artifacts a ON a.export_id = x.id WHERE x.id = $1`, id)
	e, err := pgx.CollectExactlyOneRow(rows, scanExport)
	return &e, err
}

// succeed records the artifact and finishes the export.
func (r *Repo) succeed(ctx context.Context, e *Export, a Artifact, rowCount int) error {
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO report.artifacts (id, project_id, export_id, object_key, content_type, size_bytes, sha256)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
			ON CONFLICT (export_id) DO UPDATE SET object_key = EXCLUDED.object_key, content_type = EXCLUDED.content_type,
				size_bytes = EXCLUDED.size_bytes, sha256 = EXCLUDED.sha256`,
			a.ID, e.ProjectID, e.ID, a.ObjectKey, a.ContentType, a.SizeBytes, a.SHA256); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			UPDATE report.exports SET status = 'succeeded', error = NULL, row_count = $2,
				locked_until = NULL, finished_at = now() WHERE id = $1`, e.ID, rowCount)
		return err
	})
}

// fail ends the export, or queues it again after retryIn when it has attempts left.
func (r *Repo) fail(ctx context.Context, e *Export, msg string, final bool, retryIn time.Duration) error {
	if final {
		_, err := r.pool.Exec(ctx, `
			UPDATE report.exports SET status = 'failed', error = $2, locked_until = NULL, finished_at = now()
			WHERE id = $1`, e.ID, msg)
		return err
	}
	_, err := r.pool.Exec(ctx, `
		UPDATE report.exports SET status = 'queued', error = $2, locked_until = now() + $3::interval
		WHERE id = $1`, e.ID, msg, retryIn)
	return err
}
