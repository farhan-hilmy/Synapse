package monitor

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"synapse/internal/connection"
	"synapse/internal/platform/httpx"
)

var ErrNotFound = errors.New("not found")

// Store runs the read queries. Every query is scoped by project id.
type Store struct{ pool *pgxpool.Pool }

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// ── events ──────────────────────────────────────────────────────────────────

// EventSummary is a list row: everything but the payload.
type EventSummary struct {
	ID                 uuid.UUID  `json:"id"`
	Type               string     `json:"type"`
	Status             string     `json:"status"`
	SourceConnectionID *uuid.UUID `json:"source_connection_id"`
	IdempotencyKey     string     `json:"idempotency_key"`
	ReceivedAt         time.Time  `json:"received_at"`
	CompletedAt        *time.Time `json:"completed_at"`
}

// EventFilter narrows the event list; nil fields don't filter.
type EventFilter struct {
	Type     *string
	Status   *string
	SourceID *uuid.UUID
	From, To *time.Time
}

// ListEvents returns up to limit+1 events, newest first, after the cursor.
func (s *Store) ListEvents(ctx context.Context, projectID uuid.UUID, f EventFilter, limit int, after *httpx.Cursor) ([]EventSummary, error) {
	rows, _ := s.pool.Query(ctx, `
		SELECT id, type, status, source_connection_id, idempotency_key, received_at, completed_at
		FROM msg.events
		WHERE project_id = $1
		  AND ($2::text IS NULL OR type = $2)
		  AND ($3::text IS NULL OR status = $3)
		  AND ($4::uuid IS NULL OR source_connection_id = $4)
		  AND ($5::timestamptz IS NULL OR received_at >= $5)
		  AND ($6::timestamptz IS NULL OR received_at < $6)
		  AND ($7::timestamptz IS NULL OR (received_at, id) < ($7, $8::uuid))
		ORDER BY received_at DESC, id DESC
		LIMIT $9`,
		projectID, f.Type, f.Status, f.SourceID, f.From, f.To, cursorAt(after), cursorID(after), limit+1)
	return pgx.CollectRows(rows, pgx.RowToStructByPos[EventSummary])
}

func cursorAt(c *httpx.Cursor) *time.Time {
	if c == nil {
		return nil
	}
	return &c.At
}

func cursorID(c *httpx.Cursor) *string {
	if c == nil {
		return nil
	}
	return &c.ID
}

// Timeline is one event with everything that happened to it.
type Timeline struct {
	ID             uuid.UUID          `json:"id"`
	Type           string             `json:"type"`
	Status         string             `json:"status"`
	Source         *Source            `json:"source"` // nil for events sent to POST /v1/events
	IdempotencyKey string             `json:"idempotency_key"`
	ReceivedAt     time.Time          `json:"received_at"`
	CompletedAt    *time.Time         `json:"completed_at"`
	Payload        json.RawMessage    `json:"payload"`
	Deliveries     []TimelineDelivery `json:"deliveries"`
}

type Source struct {
	ConnectionID uuid.UUID       `json:"connection_id"`
	Name         string          `json:"name"`
	Kind         connection.Kind `json:"kind"`
}

type TimelineDelivery struct {
	ID                      uuid.UUID  `json:"id"`
	RouteID                 *uuid.UUID `json:"route_id"` // nil once the route is deleted
	Route                   string     `json:"route"`
	DestinationConnectionID *uuid.UUID `json:"destination_connection_id"` // nil once deleted
	Destination             *string    `json:"destination"`
	Status                  string     `json:"status"`
	Attempts                int        `json:"attempts"`
	MaxAttempts             int        `json:"max_attempts"`
	NextAttemptAt           *time.Time `json:"next_attempt_at"` // only while pending
	LastError               *string    `json:"last_error"`
	CreatedAt               time.Time  `json:"created_at"`
	CompletedAt             *time.Time `json:"completed_at"`
	AttemptHistory          []Attempt  `json:"attempt_history"`
}

type Attempt struct {
	Attempt         int       `json:"attempt"`
	StartedAt       time.Time `json:"started_at"`
	DurationMS      int       `json:"duration_ms"`
	HTTPStatus      *int      `json:"http_status"`
	Outcome         string    `json:"outcome"`
	Error           *string   `json:"error"`
	ResponseExcerpt *string   `json:"response_excerpt"`
}

// EventTimeline loads an event, its deliveries and their attempts.
func (s *Store) EventTimeline(ctx context.Context, projectID, id uuid.UUID) (Timeline, error) {
	var t Timeline
	var srcID *uuid.UUID
	var srcName *string
	var srcKind *connection.Kind
	err := s.pool.QueryRow(ctx, `
		SELECT e.id, e.type, e.status, e.idempotency_key, e.received_at, e.completed_at, e.payload,
		       c.id, c.name, c.kind
		FROM msg.events e
		LEFT JOIN core.connections c ON c.id = e.source_connection_id
		WHERE e.project_id = $1 AND e.id = $2`, projectID, id).
		Scan(&t.ID, &t.Type, &t.Status, &t.IdempotencyKey, &t.ReceivedAt, &t.CompletedAt, &t.Payload, &srcID, &srcName, &srcKind)
	if errors.Is(err, pgx.ErrNoRows) {
		return Timeline{}, ErrNotFound
	}
	if err != nil {
		return Timeline{}, err
	}
	if srcID != nil {
		t.Source = &Source{ConnectionID: *srcID, Name: *srcName, Kind: *srcKind}
	}

	rows, _ := s.pool.Query(ctx, `
		SELECT d.id, d.route_id, d.route_name, d.destination_connection_id, c.name, d.status, d.attempts,
		       d.max_attempts, CASE WHEN d.status = 'pending' THEN d.next_attempt_at END,
		       d.last_error, d.created_at, d.completed_at
		FROM msg.deliveries d
		LEFT JOIN core.connections c ON c.id = d.destination_connection_id
		WHERE d.event_id = $1
		ORDER BY d.created_at, d.id`, id)
	t.Deliveries, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (TimelineDelivery, error) {
		var d TimelineDelivery
		err := row.Scan(&d.ID, &d.RouteID, &d.Route, &d.DestinationConnectionID, &d.Destination, &d.Status, &d.Attempts,
			&d.MaxAttempts, &d.NextAttemptAt, &d.LastError, &d.CreatedAt, &d.CompletedAt)
		d.AttemptHistory = []Attempt{}
		return d, err
	})
	if err != nil {
		return Timeline{}, err
	}
	if t.Deliveries == nil {
		t.Deliveries = []TimelineDelivery{}
	}
	if len(t.Deliveries) == 0 {
		return t, nil
	}

	index := make(map[uuid.UUID]int, len(t.Deliveries))
	ids := make([]uuid.UUID, len(t.Deliveries))
	for i, d := range t.Deliveries {
		index[d.ID], ids[i] = i, d.ID
	}
	rows, _ = s.pool.Query(ctx, `
		SELECT delivery_id, attempt, started_at, duration_ms, http_status, outcome, error, response_excerpt
		FROM ops.delivery_attempts WHERE delivery_id = ANY($1) ORDER BY id`, ids)
	var deliveryID uuid.UUID
	var a Attempt
	_, err = pgx.ForEachRow(rows, []any{&deliveryID, &a.Attempt, &a.StartedAt, &a.DurationMS, &a.HTTPStatus, &a.Outcome, &a.Error, &a.ResponseExcerpt},
		func() error {
			i := index[deliveryID]
			t.Deliveries[i].AttemptHistory = append(t.Deliveries[i].AttemptHistory, a)
			return nil
		})
	return t, err
}

// ── connection health ───────────────────────────────────────────────────────

type Health struct {
	ConnectionID  uuid.UUID       `json:"connection_id"`
	Kind          connection.Kind `json:"kind"`
	Status        string          `json:"status"` // healthy, degraded, down, unknown
	LastSuccessAt *time.Time      `json:"last_success_at"`
	LastError     *LastError      `json:"last_error"`
	LastWarning   *LastError      `json:"last_warning"` // poll_http: the latest "may have missed items" warning
	Window        string          `json:"window"`
	Events        *EventStats     `json:"events"`     // inbound connections
	Polls         *PollStats      `json:"polls"`      // poll_http
	Deliveries    *DeliveryStats  `json:"deliveries"` // http_out, email_out
}

type LastError struct {
	At      time.Time `json:"at"`
	Message string    `json:"message"`
}

type EventStats struct {
	Received       int        `json:"received"`
	LastReceivedAt *time.Time `json:"last_received_at"`
}

type PollStats struct {
	Total    int      `json:"total"`
	Failed   int      `json:"failed"`
	Warned   int      `json:"warned"` // polls that may have missed items
	ItemsNew int      `json:"items_new"`
	P50MS    *float64 `json:"p50_ms"`
	P95MS    *float64 `json:"p95_ms"`
}

type DeliveryStats struct {
	Succeeded int      `json:"succeeded"` // successful attempts
	Retried   int      `json:"retried"`   // attempts that failed and were retried
	Dead      int      `json:"dead"`      // deliveries that ended dead
	P50MS     *float64 `json:"p50_ms"`
	P95MS     *float64 `json:"p95_ms"`
}

// downAfter is how many failures in a row make a connection "down".
const downAfter = 3

// ConnectionHealth summarises a connection's recent activity.
// windowLabel is the window as the caller wrote it, echoed in the response.
func (s *Store) ConnectionHealth(ctx context.Context, projectID, id uuid.UUID, window time.Duration, windowLabel string) (Health, error) {
	h := Health{ConnectionID: id, Window: windowLabel}
	err := s.pool.QueryRow(ctx, `SELECT kind FROM core.connections WHERE project_id = $1 AND id = $2`, projectID, id).Scan(&h.Kind)
	if errors.Is(err, pgx.ErrNoRows) {
		return Health{}, ErrNotFound
	}
	if err != nil {
		return Health{}, err
	}
	since := time.Now().Add(-window)

	if h.Kind.Inbound() {
		h.Events = &EventStats{}
		if err := s.pool.QueryRow(ctx, `
			SELECT count(*) FILTER (WHERE received_at >= $2), max(received_at)
			FROM msg.events WHERE source_connection_id = $1`, id, since).
			Scan(&h.Events.Received, &h.Events.LastReceivedAt); err != nil {
			return Health{}, err
		}
	}

	var a activity
	switch h.Kind {
	case connection.KindPollHTTP:
		a, err = s.pollHealth(ctx, &h, id, since)
	case connection.KindHTTPOut, connection.KindEmailOut:
		a, err = s.deliveryHealth(ctx, &h, id, since)
	case connection.KindWebhookIn:
		// A webhook only receives; it is healthy when events arrive.
		a.inWindow = h.Events.Received
		h.LastSuccessAt = h.Events.LastReceivedAt
	}
	if err != nil {
		return Health{}, err
	}
	h.Status = healthStatus(a.recentFailed, a.inWindow, a.failedInWindow)
	return h, nil
}

// activity is what the health status is decided from.
type activity struct {
	recentFailed             []bool // the latest operations, newest first: did each fail?
	inWindow, failedInWindow int
}

func (s *Store) pollHealth(ctx context.Context, h *Health, id uuid.UUID, since time.Time) (activity, error) {
	h.Polls = &PollStats{}
	if err := s.pool.QueryRow(ctx, `
		SELECT count(*), count(*) FILTER (WHERE error IS NOT NULL), count(*) FILTER (WHERE warning IS NOT NULL),
		       coalesce(sum(items_new), 0),
		       percentile_cont(0.5) WITHIN GROUP (ORDER BY duration_ms),
		       percentile_cont(0.95) WITHIN GROUP (ORDER BY duration_ms)
		FROM ops.poll_runs WHERE connection_id = $1 AND started_at >= $2`, id, since).
		Scan(&h.Polls.Total, &h.Polls.Failed, &h.Polls.Warned, &h.Polls.ItemsNew, &h.Polls.P50MS, &h.Polls.P95MS); err != nil {
		return activity{}, err
	}
	// A warning (items may have been missed) is shown, but isn't a failure:
	// the poll itself worked, so it doesn't change the status.
	var warnAt *time.Time
	var warnMsg *string
	err := s.pool.QueryRow(ctx, `
		SELECT started_at, warning FROM ops.poll_runs
		WHERE connection_id = $1 AND warning IS NOT NULL ORDER BY started_at DESC LIMIT 1`, id).Scan(&warnAt, &warnMsg)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return activity{}, err
	}
	if warnAt != nil && warnMsg != nil {
		h.LastWarning = &LastError{At: *warnAt, Message: *warnMsg}
	}
	a := activity{inWindow: h.Polls.Total, failedInWindow: h.Polls.Failed}
	if a.recentFailed, err = s.recent(ctx, `
		SELECT error IS NOT NULL FROM ops.poll_runs WHERE connection_id = $1 ORDER BY started_at DESC LIMIT $2`, id); err != nil {
		return activity{}, err
	}
	return a, s.lastSuccessAndError(ctx, h, `
		SELECT (SELECT max(started_at) FROM ops.poll_runs WHERE connection_id = $1 AND error IS NULL),
		       r.started_at, r.error
		FROM (SELECT 1) one
		LEFT JOIN LATERAL (SELECT started_at, error FROM ops.poll_runs
		                   WHERE connection_id = $1 AND error IS NOT NULL ORDER BY started_at DESC LIMIT 1) r ON true`, id)
}

func (s *Store) deliveryHealth(ctx context.Context, h *Health, id uuid.UUID, since time.Time) (activity, error) {
	h.Deliveries = &DeliveryStats{}
	var a activity
	if err := s.pool.QueryRow(ctx, `
		SELECT count(*), count(*) FILTER (WHERE a.outcome = 'success'),
		       count(*) FILTER (WHERE a.outcome = 'retryable_error' AND a.attempt < d.max_attempts),
		       percentile_cont(0.5) WITHIN GROUP (ORDER BY a.duration_ms),
		       percentile_cont(0.95) WITHIN GROUP (ORDER BY a.duration_ms)
		FROM ops.delivery_attempts a JOIN msg.deliveries d ON d.id = a.delivery_id
		WHERE d.destination_connection_id = $1 AND a.started_at >= $2`, id, since).
		Scan(&a.inWindow, &h.Deliveries.Succeeded, &h.Deliveries.Retried, &h.Deliveries.P50MS, &h.Deliveries.P95MS); err != nil {
		return activity{}, err
	}
	a.failedInWindow = a.inWindow - h.Deliveries.Succeeded
	if err := s.pool.QueryRow(ctx, `
		SELECT count(*) FROM msg.deliveries
		WHERE destination_connection_id = $1 AND status = 'dead' AND completed_at >= $2`, id, since).
		Scan(&h.Deliveries.Dead); err != nil {
		return activity{}, err
	}
	var err error
	if a.recentFailed, err = s.recent(ctx, `
		SELECT a.outcome <> 'success' FROM ops.delivery_attempts a JOIN msg.deliveries d ON d.id = a.delivery_id
		WHERE d.destination_connection_id = $1 ORDER BY a.started_at DESC LIMIT $2`, id); err != nil {
		return activity{}, err
	}
	return a, s.lastSuccessAndError(ctx, h, `
		SELECT (SELECT max(a.started_at) FROM ops.delivery_attempts a JOIN msg.deliveries d ON d.id = a.delivery_id
		        WHERE d.destination_connection_id = $1 AND a.outcome = 'success'),
		       r.started_at, r.error
		FROM (SELECT 1) one
		LEFT JOIN LATERAL (SELECT a.started_at, a.error FROM ops.delivery_attempts a JOIN msg.deliveries d ON d.id = a.delivery_id
		                   WHERE d.destination_connection_id = $1 AND a.outcome <> 'success'
		                   ORDER BY a.started_at DESC LIMIT 1) r ON true`, id)
}

func (s *Store) recent(ctx context.Context, query string, id uuid.UUID) ([]bool, error) {
	rows, _ := s.pool.Query(ctx, query, id, downAfter)
	return pgx.CollectRows(rows, pgx.RowTo[bool])
}

func (s *Store) lastSuccessAndError(ctx context.Context, h *Health, query string, id uuid.UUID) error {
	var errAt *time.Time
	var errMsg *string
	if err := s.pool.QueryRow(ctx, query, id).Scan(&h.LastSuccessAt, &errAt, &errMsg); err != nil {
		return err
	}
	if errAt != nil && errMsg != nil {
		h.LastError = &LastError{At: *errAt, Message: *errMsg}
	}
	return nil
}

// healthStatus applies the rules: down after downAfter failures in a row;
// degraded with any failure in the window; healthy with activity and no
// failures; unknown with no activity.
func healthStatus(recentFailed []bool, inWindow, failedInWindow int) string {
	if len(recentFailed) == downAfter {
		allFailed := true
		for _, f := range recentFailed {
			allFailed = allFailed && f
		}
		if allFailed {
			return "down"
		}
	}
	switch {
	case failedInWindow > 0:
		return "degraded"
	case inWindow > 0:
		return "healthy"
	}
	return "unknown"
}

// ── summary report ──────────────────────────────────────────────────────────

type Summary struct {
	From       time.Time       `json:"from"`
	To         time.Time       `json:"to"`
	Events     EventsSummary   `json:"events"`
	Deliveries DeliverySummary `json:"deliveries"`
	LatencyMS  Latency         `json:"latency_ms"`
	TopErrors  []ErrorCount    `json:"top_errors"`
}

type EventsSummary struct {
	Total    int            `json:"total"`
	ByStatus map[string]int `json:"by_status"`
	ByType   map[string]int `json:"by_type"`
}

type DeliverySummary struct {
	Succeeded   int      `json:"succeeded"`
	Dead        int      `json:"dead"`
	Retries     int      `json:"retries"`
	SuccessRate *float64 `json:"success_rate"` // succeeded / (succeeded + dead); null when neither
}

type Latency struct {
	P50 *float64 `json:"p50"`
	P95 *float64 `json:"p95"`
}

type ErrorCount struct {
	Error string `json:"error"`
	Count int    `json:"count"`
}

const topErrors = 5

// Summary reports a project's activity between from and to.
func (s *Store) Summary(ctx context.Context, projectID uuid.UUID, from, to time.Time) (Summary, error) {
	sum := Summary{From: from, To: to,
		Events:    EventsSummary{ByStatus: map[string]int{"no_route": 0, "pending": 0, "delivered": 0, "failed": 0}, ByType: map[string]int{}},
		TopErrors: []ErrorCount{}}

	rows, _ := s.pool.Query(ctx, `
		SELECT status, type, count(*) FROM msg.events
		WHERE project_id = $1 AND received_at >= $2 AND received_at < $3
		GROUP BY status, type`, projectID, from, to)
	var status, typ string
	var n int
	if _, err := pgx.ForEachRow(rows, []any{&status, &typ, &n}, func() error {
		sum.Events.Total += n
		sum.Events.ByStatus[status] += n
		sum.Events.ByType[typ] += n
		return nil
	}); err != nil {
		return Summary{}, err
	}

	// End-to-end latency of events that needed delivery and finished.
	if err := s.pool.QueryRow(ctx, `
		SELECT percentile_cont(0.5) WITHIN GROUP (ORDER BY ms), percentile_cont(0.95) WITHIN GROUP (ORDER BY ms)
		FROM (SELECT extract(epoch FROM completed_at - received_at) * 1000 AS ms FROM msg.events
		      WHERE project_id = $1 AND received_at >= $2 AND received_at < $3
		        AND completed_at IS NOT NULL AND status <> 'no_route') x`, projectID, from, to).
		Scan(&sum.LatencyMS.P50, &sum.LatencyMS.P95); err != nil {
		return Summary{}, err
	}

	// Deliveries that finished in the range, and retries made in it.
	if err := s.pool.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE status = 'succeeded'), count(*) FILTER (WHERE status = 'dead')
		FROM msg.deliveries WHERE project_id = $1 AND completed_at >= $2 AND completed_at < $3`, projectID, from, to).
		Scan(&sum.Deliveries.Succeeded, &sum.Deliveries.Dead); err != nil {
		return Summary{}, err
	}
	if done := sum.Deliveries.Succeeded + sum.Deliveries.Dead; done > 0 {
		rate := float64(sum.Deliveries.Succeeded) / float64(done)
		sum.Deliveries.SuccessRate = &rate
	}
	if err := s.pool.QueryRow(ctx, `
		SELECT count(*) FROM ops.delivery_attempts a JOIN msg.deliveries d ON d.id = a.delivery_id
		WHERE a.project_id = $1 AND a.started_at >= $2 AND a.started_at < $3
		  AND a.outcome = 'retryable_error' AND a.attempt < d.max_attempts`, projectID, from, to).
		Scan(&sum.Deliveries.Retries); err != nil {
		return Summary{}, err
	}

	rows, _ = s.pool.Query(ctx, `
		SELECT error, count(*) FROM ops.delivery_attempts
		WHERE project_id = $1 AND started_at >= $2 AND started_at < $3 AND error IS NOT NULL
		GROUP BY error ORDER BY count(*) DESC, error LIMIT $4`, projectID, from, to, topErrors)
	var e ErrorCount
	if _, err := pgx.ForEachRow(rows, []any{&e.Error, &e.Count}, func() error {
		sum.TopErrors = append(sum.TopErrors, e)
		return nil
	}); err != nil {
		return Summary{}, err
	}
	return sum, nil
}
