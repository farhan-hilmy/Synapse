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

	"synapse/internal/ingest"
	"synapse/internal/platform/dbtest"
	"synapse/internal/platform/outbound"
	"synapse/internal/poller"
)

// fakeApp is an application with a run list and run details, like Entropy.
type fakeApp struct {
	srv          *httptest.Server
	mu           sync.Mutex
	runs         []map[string]any
	listStatus   atomic.Int32
	failDetail   sync.Map // run id → true: detail answers 500
	detailCalls  atomic.Int32
	lastAuthSeen atomic.Value
}

func newFakeApp(t *testing.T, runs ...map[string]any) *fakeApp {
	app := &fakeApp{runs: runs}
	app.listStatus.Store(200)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/runs", func(w http.ResponseWriter, r *http.Request) {
		app.lastAuthSeen.Store(r.Header.Get("Authorization"))
		if s := int(app.listStatus.Load()); s != 200 {
			w.WriteHeader(s)
			return
		}
		app.mu.Lock()
		defer app.mu.Unlock()
		_ = json.NewEncoder(w).Encode(app.runs)
	})
	mux.HandleFunc("GET /api/runs/{id}", func(w http.ResponseWriter, r *http.Request) {
		app.detailCalls.Add(1)
		id := r.PathValue("id")
		if _, fail := app.failDetail.Load(id); fail {
			w.WriteHeader(500)
			return
		}
		app.mu.Lock()
		defer app.mu.Unlock()
		for _, run := range app.runs {
			if run["id"] == id {
				detail := map[string]any{"detail": true}
				for k, v := range run {
					detail[k] = v
				}
				_ = json.NewEncoder(w).Encode(detail)
				return
			}
		}
		w.WriteHeader(404)
	})
	app.srv = httptest.NewServer(mux)
	t.Cleanup(app.srv.Close)
	return app
}

func (app *fakeApp) set(id, field string, v any) {
	app.mu.Lock()
	defer app.mu.Unlock()
	for _, run := range app.runs {
		if run["id"] == id {
			run[field] = v
		}
	}
}

func run(id, state, verdict string) map[string]any {
	return map[string]any{"id": id, "state": state, "verdict": verdict}
}

func (a *api) pollConnection(key string, app *fakeApp, extraConfig string) string {
	body := `{"name":"runs-` + time.Now().Format("150405.000000") + `","kind":"poll_http","config":{
		"list_url":"` + app.srv.URL + `/api/runs","id_path":"id",
		"ready":[{"path":"state","op":"eq","value":"done"}],
		"detail_url":"` + app.srv.URL + `/api/runs/{id}","event_type":"entropy.run.finished"` + extraConfig + `},
		"secret":{"headers":{"Authorization":"Bearer app-token"}}}`
	return a.must(a.do("POST", "/v1/connections", key, body), 201).str("id")
}

func (a *api) pollNow(key, connID string) resp {
	a.t.Helper()
	return a.must(a.do("POST", "/v1/connections/"+connID+"/poll", key, ""), 200)
}

func counts(r resp) [3]int {
	n := func(k string) int { v, _ := r.body[k].(float64); return int(v) }
	return [3]int{n("items_seen"), n("items_ready"), n("items_new")}
}

func TestPollIngestsReadyItemsOnce(t *testing.T) {
	a := newAPI(t)
	key := a.newProjectKey()
	app := newFakeApp(t, run("r1", "done", "passed"), run("r2", "running", ""), run("r3", "done", "failed"))
	connID := a.pollConnection(key, app, "")

	r := a.pollNow(key, connID)
	if counts(r) != [3]int{3, 2, 2} || r.body["error"] != nil || r.str("trigger") != "manual" {
		t.Fatalf("first poll: %v", r.body)
	}
	if app.lastAuthSeen.Load() != "Bearer app-token" {
		t.Fatalf("secret header not sent: %v", app.lastAuthSeen.Load())
	}
	if app.detailCalls.Load() != 2 {
		t.Fatalf("detail calls = %d, want 2", app.detailCalls.Load())
	}

	// The event carries the detail response and the connection as its source.
	var payload map[string]any
	var source string
	if err := dbtest.Pool(t).QueryRow(context.Background(),
		`SELECT payload, source_connection_id::text FROM msg.events WHERE idempotency_key = $1`, connID+":r3").
		Scan(&payload, &source); err != nil {
		t.Fatal(err)
	}
	if payload["detail"] != true || payload["verdict"] != "failed" || source != connID {
		t.Fatalf("event payload %v, source %s", payload, source)
	}

	// Polling again ingests nothing and makes no detail requests.
	if r := a.pollNow(key, connID); counts(r) != [3]int{3, 2, 0} {
		t.Fatalf("second poll: %v", r.body)
	}
	if app.detailCalls.Load() != 2 {
		t.Fatalf("known items were fetched again: %d detail calls", app.detailCalls.Load())
	}

	// A run that finishes later is picked up.
	app.set("r2", "state", "done")
	if r := a.pollNow(key, connID); counts(r) != [3]int{3, 3, 1} {
		t.Fatalf("third poll: %v", r.body)
	}
}

func TestPollRecordsErrorsAndRetriesFailedItems(t *testing.T) {
	a := newAPI(t)
	key := a.newProjectKey()
	app := newFakeApp(t, run("ok", "done", "passed"), run("flaky", "done", "failed"), map[string]any{"state": "done"})
	connID := a.pollConnection(key, app, "")

	app.listStatus.Store(503)
	r := a.pollNow(key, connID)
	if r.str("error") != "list: HTTP 503 Service Unavailable" || counts(r) != [3]int{0, 0, 0} {
		t.Fatalf("list failure: %v", r.body)
	}

	app.listStatus.Store(200)
	app.failDetail.Store("flaky", true)
	r = a.pollNow(key, connID)
	if counts(r) != [3]int{3, 2, 1} || !strings.HasPrefix(r.str("error"), `item 2 has no string or number at id_path "id"`) ||
		!strings.Contains(r.str("error"), "(and 1 more)") {
		t.Fatalf("partial failure: %v", r.body)
	}

	// The failed item wasn't ingested, so the next poll tries it again.
	app.failDetail.Delete("flaky")
	if r := a.pollNow(key, connID); r.body["items_new"] != 1.0 {
		t.Fatalf("retry of failed item: %v", r.body)
	}
}

func TestPollItemsPath(t *testing.T) {
	a := newAPI(t)
	key := a.newProjectKey()
	app := newFakeApp(t, run("r1", "done", "passed"))
	// Wrong: the fake app returns a bare array, so "data" doesn't exist.
	connID := a.pollConnection(key, app, `,"items_path":"data"`)
	if r := a.pollNow(key, connID); r.str("error") != `items_path "data" is not in the list response` {
		t.Fatalf("bad items_path: %v", r.body)
	}
}

func TestPollManualRules(t *testing.T) {
	a := newAPI(t)
	key := a.newProjectKey()
	app := newFakeApp(t)
	connID := a.pollConnection(key, app, "")

	out := a.must(a.do("POST", "/v1/connections", key, outBody), 201)
	a.must(a.do("POST", "/v1/connections/"+out.str("id")+"/poll", key, ""), 409)
	a.must(a.do("POST", "/v1/connections/"+connID+"/poll", a.newProjectKey(), ""), 404)

	// A poll already in progress.
	if _, err := dbtest.Pool(t).Exec(context.Background(),
		`UPDATE core.connections SET poll_locked_until = now() + interval '1 minute' WHERE id = $1`, connID); err != nil {
		t.Fatal(err)
	}
	a.must(a.do("POST", "/v1/connections/"+connID+"/poll", key, ""), 409)
	if _, err := dbtest.Pool(t).Exec(context.Background(),
		`UPDATE core.connections SET poll_locked_until = NULL WHERE id = $1`, connID); err != nil {
		t.Fatal(err)
	}

	a.must(a.do("PATCH", "/v1/connections/"+connID, key, `{"enabled":false}`), 200)
	a.must(a.do("POST", "/v1/connections/"+connID+"/poll", key, ""), 409)
}

func TestPollSchedulerAndRouting(t *testing.T) {
	a := newAPI(t)
	key := a.newProjectKey()
	app := newFakeApp(t, run("s1", "done", "failed"), run("s2", "done", "passed"))
	connID := a.pollConnection(key, app, `,"interval_sec":60`)
	out := a.must(a.do("POST", "/v1/connections", key, outBody), 201)
	a.must(a.do("POST", "/v1/routes", key, `{"name":"failed-runs","source_connection_id":"`+connID+`",
		"filter":[{"path":"payload.verdict","op":"in","value":["failed","inconclusive"]}],
		"destination_connection_id":"`+out.str("id")+`"}`), 201)

	pool := dbtest.Pool(t)
	p := poller.New(poller.NewRepo(pool), ingest.New(pool), a.sealer, outbound.NewClient(false),
		slog.New(slog.NewTextHandler(io.Discard, nil)), poller.Options{Tick: 50 * time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	var trigger string
	var newItems int
	eventually(t, "scheduled poll", func() bool {
		err := pool.QueryRow(context.Background(),
			`SELECT trigger, items_new FROM ops.poll_runs WHERE connection_id = $1 ORDER BY id LIMIT 1`, connID).Scan(&trigger, &newItems)
		return err == nil
	})
	if trigger != "schedule" || newItems != 2 {
		t.Fatalf("scheduled poll: trigger %s, new %d", trigger, newItems)
	}

	// The next poll is one interval away, and the lease is released.
	var wait time.Duration
	var locked bool
	eventually(t, "lease released", func() bool {
		_ = pool.QueryRow(context.Background(),
			`SELECT extract(epoch FROM next_poll_at - now()) * interval '1 second', poll_locked_until IS NOT NULL
			 FROM core.connections WHERE id = $1`, connID).Scan(&wait, &locked)
		return !locked
	})
	if wait < 50*time.Second || wait > 61*time.Second {
		t.Fatalf("next poll in %s, want about 60s", wait)
	}

	// Only the failed run was routed to the destination.
	var routed int
	if err := pool.QueryRow(context.Background(), `
		SELECT count(*) FROM msg.deliveries d JOIN msg.events e ON e.id = d.event_id
		WHERE e.source_connection_id = $1`, connID).Scan(&routed); err != nil {
		t.Fatal(err)
	}
	if routed != 1 {
		t.Fatalf("routed %d events, want 1 (the failed run)", routed)
	}
}
