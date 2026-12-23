//go:build integration

package apitest

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"synapse/internal/connection"
	"synapse/internal/delivery"
	"synapse/internal/platform/dbtest"
	"synapse/internal/platform/outbound"
	"synapse/internal/project"
)

// receiver is a destination that records requests and answers with a status
// the test controls.
type receiver struct {
	srv    *httptest.Server
	status atomic.Int32
	delay  atomic.Int64 // nanoseconds
	mu     sync.Mutex
	reqs   []receivedReq
}

type receivedReq struct {
	header http.Header
	body   []byte
}

func newReceiver(t *testing.T) *receiver {
	r := &receiver{}
	r.status.Store(200)
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.reqs = append(r.reqs, receivedReq{header: req.Header.Clone(), body: body})
		r.mu.Unlock()
		if d := time.Duration(r.delay.Load()); d > 0 {
			select {
			case <-time.After(d):
			case <-req.Context().Done():
			}
		}
		w.WriteHeader(int(r.status.Load()))
		_, _ = w.Write([]byte(`{"ok":false,"detail":"from receiver"}`))
	}))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *receiver) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.reqs)
}

func (r *receiver) last() receivedReq {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reqs[len(r.reqs)-1]
}

// startWorkers runs a delivery pool with fast retries until the test ends.
func (a *api) startWorkers() {
	pool := dbtest.Pool(a.t)
	dp := delivery.NewPool(delivery.NewRepo(pool), connection.NewStore(pool), project.NewStore(pool), a.sealer, outbound.NewClient(false),
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		delivery.Options{Workers: 4, PollInterval: 20 * time.Millisecond, BaseDelay: 20 * time.Millisecond,
			MaxDelay: 100 * time.Millisecond, ReapInterval: 50 * time.Millisecond, Lease: 5 * time.Second})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { dp.Run(ctx); close(done) }()
	a.t.Cleanup(func() { cancel(); <-done })
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

type deliveryState struct {
	id, status string
	attempts   int
	lastError  *string
}

func (a *api) deliveryOf(eventID string) deliveryState {
	a.t.Helper()
	var d deliveryState
	if err := dbtest.Pool(a.t).QueryRow(context.Background(),
		`SELECT id, status, attempts, last_error FROM msg.deliveries WHERE event_id = $1`, eventID).
		Scan(&d.id, &d.status, &d.attempts, &d.lastError); err != nil {
		a.t.Fatal(err)
	}
	return d
}

func (a *api) eventStatus(eventID string) string {
	a.t.Helper()
	var s string
	if err := dbtest.Pool(a.t).QueryRow(context.Background(),
		`SELECT status FROM msg.events WHERE id = $1`, eventID).Scan(&s); err != nil {
		a.t.Fatal(err)
	}
	return s
}

type attemptRow struct {
	n          int
	httpStatus *int
	outcome    string
	err        *string
}

func (a *api) attempts(deliveryID string) []attemptRow {
	a.t.Helper()
	rows, err := dbtest.Pool(a.t).Query(context.Background(),
		`SELECT attempt, http_status, outcome, error FROM ops.delivery_attempts WHERE delivery_id = $1 ORDER BY id`, deliveryID)
	if err != nil {
		a.t.Fatal(err)
	}
	defer rows.Close()
	var out []attemptRow
	for rows.Next() {
		var r attemptRow
		if err := rows.Scan(&r.n, &r.httpStatus, &r.outcome, &r.err); err != nil {
			a.t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

// setupRoute creates an http_out to the receiver and a catch-all route to it.
func (a *api) setupRoute(key string, rcv *receiver, maxAttempts int, extra string) (connID string) {
	out := a.must(a.do("POST", "/v1/connections", key, `{"name":"dest-`+key[4:10]+`-`+time.Now().Format("150405.000000")+`",
		"kind":"http_out","config":{"url":"`+rcv.srv.URL+`/hook","timeout_sec":1}`+extra+`}`), 201)
	a.must(a.do("POST", "/v1/routes", key, `{"name":"r-`+out.str("id")[24:]+`","max_attempts":`+itoa(maxAttempts)+`,
		"destination_connection_id":"`+out.str("id")+`"}`), 201)
	return out.str("id")
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

func TestDeliverySucceedsWithSignedEnvelope(t *testing.T) {
	a := newAPI(t)
	key := a.newProjectKey()
	rcv := newReceiver(t)
	a.setupRoute(key, rcv, 5, `,"secret":{"signing_key":"delivery-signing-key-01","headers":{"X-Api-Key":"k-123"}}`)
	a.startWorkers()

	ev := a.must(a.do("POST", "/v1/events", key, `{"type":"app.order.created","payload":{"order":42}}`), 202)
	eventually(t, "event delivered", func() bool { return a.eventStatus(ev.str("event_id")) == "delivered" })

	d := a.deliveryOf(ev.str("event_id"))
	if d.status != "succeeded" || d.attempts != 1 || d.lastError != nil {
		t.Fatalf("delivery = %+v", d)
	}
	at := a.attempts(d.id)
	if len(at) != 1 || at[0].outcome != "success" || at[0].httpStatus == nil || *at[0].httpStatus != 200 {
		t.Fatalf("attempts = %+v", at)
	}

	req := rcv.last()
	var env struct {
		ID, Type, Project string
		Payload           map[string]any
	}
	if err := json.Unmarshal(req.body, &env); err != nil {
		t.Fatal(err)
	}
	if env.ID != ev.str("event_id") || env.Type != "app.order.created" || env.Payload["order"] != 42.0 || !strings.HasPrefix(env.Project, "it-") {
		t.Fatalf("envelope = %s", req.body)
	}
	h := req.header
	if h.Get("Synapse-Event-Id") != env.ID || h.Get("Synapse-Delivery-Id") != d.id || h.Get("Synapse-Attempt") != "1" || h.Get("X-Api-Key") != "k-123" {
		t.Fatalf("headers = %v", h)
	}
	// Verify the signature the way a receiver would.
	sig := h.Get("Synapse-Signature")
	ts := strings.TrimPrefix(strings.Split(sig, ",")[0], "t=")
	if want := delivery.Sign("delivery-signing-key-01", time.Unix(mustInt(t, ts), 0), req.body); sig != want {
		t.Fatalf("signature %q, want %q", sig, want)
	}
}

func mustInt(t *testing.T, s string) int64 {
	var n int64
	if err := json.Unmarshal([]byte(s), &n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestDeliveryRetriesUntilDeadThenManualRetry(t *testing.T) {
	a := newAPI(t)
	key := a.newProjectKey()
	rcv := newReceiver(t)
	rcv.status.Store(503)
	a.setupRoute(key, rcv, 3, "")
	a.startWorkers()

	ev := a.must(a.do("POST", "/v1/events", key, `{"type":"app.x","payload":{}}`), 202)
	eventID := ev.str("event_id")
	eventually(t, "event failed", func() bool { return a.eventStatus(eventID) == "failed" })

	d := a.deliveryOf(eventID)
	if d.status != "dead" || d.attempts != 3 || d.lastError == nil || *d.lastError != "HTTP 503 Service Unavailable" {
		t.Fatalf("delivery = %+v", d)
	}
	at := a.attempts(d.id)
	if len(at) != 3 {
		t.Fatalf("attempts = %+v", at)
	}
	for i, r := range at {
		if r.n != i+1 || r.outcome != "retryable_error" || *r.httpStatus != 503 {
			t.Fatalf("attempt %d = %+v", i, r)
		}
	}

	// Retrying a live delivery is refused; a dead one starts over.
	rcv.status.Store(200)
	a.must(a.do("POST", "/v1/deliveries/"+d.id+"/retry", key, ""), 202)
	eventually(t, "event delivered after retry", func() bool { return a.eventStatus(eventID) == "delivered" })
	if d := a.deliveryOf(eventID); d.status != "succeeded" || d.attempts != 1 {
		t.Fatalf("after retry = %+v", d)
	}
	a.must(a.do("POST", "/v1/deliveries/"+d.id+"/retry", key, ""), 409)

	// Another project can't retry it.
	a.must(a.do("POST", "/v1/deliveries/"+d.id+"/retry", a.newProjectKey(), ""), 404)
}

func TestDeliveryPermanentErrorStopsAtOnce(t *testing.T) {
	a := newAPI(t)
	key := a.newProjectKey()
	rcv := newReceiver(t)
	rcv.status.Store(400)
	a.setupRoute(key, rcv, 5, "")
	a.startWorkers()

	ev := a.must(a.do("POST", "/v1/events", key, `{"type":"app.x","payload":{}}`), 202)
	eventually(t, "event failed", func() bool { return a.eventStatus(ev.str("event_id")) == "failed" })
	d := a.deliveryOf(ev.str("event_id"))
	at := a.attempts(d.id)
	if d.attempts != 1 || len(at) != 1 || at[0].outcome != "permanent_error" || rcv.count() != 1 {
		t.Fatalf("delivery = %+v, attempts = %+v, received %d", d, at, rcv.count())
	}
}

func TestDeliveryTimeout(t *testing.T) {
	a := newAPI(t)
	key := a.newProjectKey()
	rcv := newReceiver(t)
	rcv.delay.Store(int64(3 * time.Second)) // timeout_sec is 1
	a.setupRoute(key, rcv, 1, "")
	a.startWorkers()

	ev := a.must(a.do("POST", "/v1/events", key, `{"type":"app.x","payload":{}}`), 202)
	eventually(t, "event failed", func() bool { return a.eventStatus(ev.str("event_id")) == "failed" })
	d := a.deliveryOf(ev.str("event_id"))
	if d.lastError == nil || *d.lastError != "timeout after 1s" {
		t.Fatalf("delivery = %+v", d)
	}
}

func TestEventStatusWithConcurrentDeliveries(t *testing.T) {
	a := newAPI(t)
	key := a.newProjectKey()
	ok1, ok2 := newReceiver(t), newReceiver(t)
	a.setupRoute(key, ok1, 1, "")
	a.setupRoute(key, ok2, 1, "")
	a.startWorkers()

	// Both deliveries of each event finish at about the same time; the event
	// must still end up delivered, never stuck at pending.
	var ids []string
	for range 15 {
		ids = append(ids, a.must(a.do("POST", "/v1/events", key, `{"type":"app.x","payload":{}}`), 202).str("event_id"))
	}
	for _, id := range ids {
		eventually(t, "event "+id+" delivered", func() bool { return a.eventStatus(id) == "delivered" })
	}
}

func TestDeliveryToDeletedDestination(t *testing.T) {
	a := newAPI(t)
	key := a.newProjectKey()
	rcv := newReceiver(t)
	connID := a.setupRoute(key, rcv, 5, "")
	ev := a.must(a.do("POST", "/v1/events", key, `{"type":"app.x","payload":{}}`), 202)

	// Remove the route, then the destination, before any worker runs.
	routes := a.must(a.do("GET", "/v1/routes", key, ""), 200).body["items"].([]any)
	a.must(a.do("DELETE", "/v1/routes/"+routes[0].(map[string]any)["id"].(string), key, ""), 204)
	a.must(a.do("DELETE", "/v1/connections/"+connID, key, ""), 204)
	a.startWorkers()

	eventually(t, "event failed", func() bool { return a.eventStatus(ev.str("event_id")) == "failed" })
	d := a.deliveryOf(ev.str("event_id"))
	if d.lastError == nil || *d.lastError != "destination connection was deleted" || rcv.count() != 0 {
		t.Fatalf("delivery = %+v", d)
	}
	a.must(a.do("POST", "/v1/deliveries/"+d.id+"/retry", key, ""), 409)
}

func TestReaperReclaimsExpiredLeases(t *testing.T) {
	a := newAPI(t)
	key := a.newProjectKey()
	rcv := newReceiver(t)
	a.setupRoute(key, rcv, 2, "")
	last := a.must(a.do("POST", "/v1/events", key, `{"type":"app.x","payload":{}}`), 202).str("event_id")
	retried := a.must(a.do("POST", "/v1/events", key, `{"type":"app.x","payload":{}}`), 202).str("event_id")

	// Simulate workers that crashed mid-attempt: one on its last attempt, one with attempts left.
	db := dbtest.Pool(t)
	for id, attempts := range map[string]int{last: 2, retried: 1} {
		if _, err := db.Exec(context.Background(),
			`UPDATE msg.deliveries SET status = 'in_progress', attempts = $2, locked_until = now() - interval '1 minute' WHERE event_id = $1`,
			id, attempts); err != nil {
			t.Fatal(err)
		}
	}
	a.startWorkers()

	eventually(t, "crashed last attempt marked dead", func() bool { return a.eventStatus(last) == "failed" })
	d := a.deliveryOf(last)
	if d.lastError == nil || !strings.Contains(*d.lastError, "lease expired") {
		t.Fatalf("delivery = %+v", d)
	}
	eventually(t, "crashed earlier attempt retried", func() bool { return a.eventStatus(retried) == "delivered" })
	if d := a.deliveryOf(retried); d.attempts != 2 {
		t.Fatalf("retried delivery = %+v", d)
	}
}
