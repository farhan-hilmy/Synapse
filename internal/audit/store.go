package audit

import (
	"context"
	"encoding/json"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"synapse/internal/platform/httpx"
)

// KeepFor is how long entries are kept, whatever the project's retention.
const KeepFor = 365 * 24 * time.Hour

// LogEntry is a recorded entry.
type LogEntry struct {
	ID        uuid.UUID       `json:"id"`
	At        time.Time       `json:"at"`
	Actor     Actor           `json:"actor"`
	IP        string          `json:"ip"`
	ProjectID *uuid.UUID      `json:"project_id"`
	Action    string          `json:"action"`
	Target    Target          `json:"target"`
	Details   json.RawMessage `json:"details"`
}

// Filter narrows a listing. Zero values match everything.
type Filter struct {
	ProjectID *uuid.UUID
	Actor     string // an actor's label (a user's email or a key's prefix), or "admin"
	Action    string
}

// Store reads the log.
type Store struct{ pool *pgxpool.Pool }

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// Write records an entry that comes with no change of its own (a sign-in
// with the admin token, a failed one).
func (s *Store) Write(ctx context.Context, e Entry) error { return Record(ctx, s.pool, e) }

// List returns up to limit+1 entries, newest first, after the cursor.
func (s *Store) List(ctx context.Context, f Filter, limit int, after *httpx.Cursor) ([]LogEntry, error) {
	q := `SELECT id, at, actor_kind, actor_user_id, actor_label, ip, project_id, action, target_type, target_id, target_label, details
		FROM core.audit_log WHERE ($1::uuid IS NULL OR project_id = $1) AND ($2 = '' OR action = $2)`
	args := []any{f.ProjectID, f.Action, limit + 1}
	switch {
	case f.Actor == string(KindAdmin):
		q += ` AND actor_kind = 'admin'`
	case f.Actor != "":
		q += ` AND actor_label = $4`
		args = append(args, f.Actor)
	}
	if after != nil {
		n := len(args)
		q += ` AND (at, id) < ($` + strconv.Itoa(n+1) + `, $` + strconv.Itoa(n+2) + `)`
		args = append(args, after.At, after.ID)
	}
	rows, _ := s.pool.Query(ctx, q+` ORDER BY at DESC, id DESC LIMIT $3`, args...)
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (LogEntry, error) {
		var e LogEntry
		err := r.Scan(&e.ID, &e.At, &e.Actor.Kind, &e.Actor.UserID, &e.Actor.Label, &e.IP, &e.ProjectID, &e.Action,
			&e.Target.Type, &e.Target.ID, &e.Target.Label, &e.Details)
		return e, err
	})
}
