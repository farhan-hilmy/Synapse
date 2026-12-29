//go:build integration

// Package apitest drives the HTTP API end to end against Postgres.
package apitest

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"synapse/internal/audit"
	"synapse/internal/connection"
	"synapse/internal/delivery"
	"synapse/internal/export"
	"synapse/internal/ingest"
	"synapse/internal/monitor"
	"synapse/internal/platform/dbtest"
	"synapse/internal/platform/outbound"
	"synapse/internal/platform/secrets"
	"synapse/internal/poller"
	"synapse/internal/project"
	"synapse/internal/routing"
	"synapse/internal/server"
	"synapse/internal/user"
)

const adminToken = "integration-admin-token-0123456789abcdef"

type api struct {
	t      *testing.T
	srv    *httptest.Server
	sealer *secrets.Sealer
	poller *poller.Poller
}

func newAPI(t *testing.T) *api { return newAPIWith(t, apiOptions{}) }

type apiOptions struct {
	platformEmail bool // Synapse has a platform email account
}

func newAPIWith(t *testing.T, o apiOptions) *api {
	pool := dbtest.Pool(t)
	sealer, err := secrets.NewSealer(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	projects := project.NewHandler(project.NewStore(pool), adminToken)
	conns := connection.NewStore(pool)
	ing := ingest.New(pool)
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	poll := poller.New(poller.NewRepo(pool), ing, sealer, outbound.NewClient(false), quiet, poller.Options{})
	h := server.New(quiet, nil,
		projects,
		user.NewHandler(user.NewStore(pool), projects.RequireAdmin),
		audit.NewHandler(audit.NewStore(pool), projects.RequireAdmin),
		connection.NewHandler(conns, sealer, projects.RequireKey).WithPlatformEmail(project.NewStore(pool), o.platformEmail),
		routing.NewHandler(routing.NewStore(pool), conns, projects.RequireKey),
		ingest.NewHandler(ing, conns, sealer, projects.RequireKey),
		delivery.NewHandler(delivery.NewRepo(pool), projects.RequireKey),
		poller.NewHandler(poll, projects.RequireKey),
		monitor.NewHandler(monitor.NewStore(pool), projects.RequireKey),
		// Export tests that build files use exportAPI with real storage; here
		// exports can be requested, but nothing builds them.
		export.NewHandler(export.NewRepo(pool), dbtest.DeadS3(t), 0, projects.RequireKey),
	)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &api{t: t, srv: srv, sealer: sealer, poller: poll}
}

type resp struct {
	status int
	body   map[string]any
}

func (r resp) str(key string) string { s, _ := r.body[key].(string); return s }

func (r resp) errField() string {
	e, _ := r.body["error"].(map[string]any)
	d, _ := e["details"].(map[string]any)
	s, _ := d["field"].(string)
	return s
}

func (a *api) do(method, path, token, body string) resp {
	a.t.Helper()
	h := http.Header{}
	if token != "" {
		h.Set("Authorization", "Bearer "+token)
	}
	return a.doHeaders(method, path, h, body)
}

func (a *api) doHeaders(method, path string, headers http.Header, body string) resp {
	a.t.Helper()
	req, _ := http.NewRequest(method, a.srv.URL+path, strings.NewReader(body))
	req.Header = headers
	res, err := a.srv.Client().Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	var out map[string]any
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			a.t.Fatalf("%s %s: non-JSON body %s", method, path, raw)
		}
	}
	return resp{status: res.StatusCode, body: out}
}

func (a *api) must(r resp, status int) resp {
	a.t.Helper()
	if r.status != status {
		a.t.Fatalf("status %d, want %d: %v", r.status, status, r.body)
	}
	return r
}

// newProjectKey creates a project and returns an API key for it.
func (a *api) newProjectKey() string {
	_, key := a.newProject()
	return key
}

// newProject creates a project and returns its id and an API key for it.
func (a *api) newProject() (id, key string) {
	slug := "it-" + uuid.NewString()[:8]
	p := a.must(a.do("POST", "/v1/admin/projects", adminToken, `{"slug":"`+slug+`","name":"it"}`), 201)
	k := a.must(a.do("POST", "/v1/admin/projects/"+p.str("id")+"/api-keys", adminToken, `{"name":"k"}`), 201)
	return p.str("id"), k.str("token")
}

const (
	pollBody = `{"name":"entropy-runs","kind":"poll_http","config":{"list_url":"http://127.0.0.1:7400/api/runs",
		"id_path":"id","ready":[{"path":"state","op":"eq","value":"done"}],
		"detail_url":"http://127.0.0.1:7400/api/runs/{id}","event_type":"entropy.run.finished"}}`
	outBody = `{"name":"ops-webhook","kind":"http_out","config":{"url":"http://127.0.0.1:9999/hook"},
		"secret":{"signing_key":"0123456789abcdef-signing"}}`
)

func TestConnectionsAndRoutes(t *testing.T) {
	a := newAPI(t)
	keyA, keyB := a.newProjectKey(), a.newProjectKey()

	poll := a.must(a.do("POST", "/v1/connections", keyA, pollBody), 201)
	out := a.must(a.do("POST", "/v1/connections", keyA, outBody), 201)
	if out.body["has_secret"] != true || strings.Contains(a.do("GET", "/v1/connections/"+out.str("id"), keyA, "").str("config"), "signing") {
		t.Fatalf("http_out response: %v", out.body)
	}
	cfg := poll.body["config"].(map[string]any)
	if cfg["interval_sec"] != 30.0 || cfg["timeout_sec"] != 10.0 {
		t.Fatalf("poll defaults not applied: %v", cfg)
	}

	// The secret is sealed at rest and bound to its connection.
	var sealed []byte
	if err := dbtest.Pool(t).QueryRow(context.Background(),
		`SELECT secret FROM core.connections WHERE id = $1`, out.str("id")).Scan(&sealed); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sealed, []byte("signing")) {
		t.Fatal("secret stored in plaintext")
	}
	id := uuid.MustParse(out.str("id"))
	plain, err := a.sealer.Open(sealed, id[:])
	if err != nil || !strings.Contains(string(plain), "0123456789abcdef-signing") {
		t.Fatalf("sealed secret does not open for its connection: %v", err)
	}

	// Duplicate name.
	a.must(a.do("POST", "/v1/connections", keyA, outBody), 409)

	// A route from the poller to the webhook, for failed runs.
	routeBody := `{"name":"failed-runs","source_connection_id":"` + poll.str("id") + `","event_type":"entropy.run.finished",
		"filter":[{"path":"payload.verdict","op":"in","value":["failed","inconclusive"]}],
		"destination_connection_id":"` + out.str("id") + `"}`
	route := a.must(a.do("POST", "/v1/routes", keyA, routeBody), 201)
	if route.body["max_attempts"] != 5.0 || route.body["enabled"] != true {
		t.Fatalf("route defaults: %v", route.body)
	}

	// Kind checks on both ends.
	r := a.do("POST", "/v1/routes", keyA, `{"name":"x","destination_connection_id":"`+poll.str("id")+`"}`)
	if a.must(r, 422).errField() != "destination_connection_id" {
		t.Fatalf("poll as destination: %v", r.body)
	}
	r = a.do("POST", "/v1/routes", keyA, `{"name":"x","source_connection_id":"`+out.str("id")+`","destination_connection_id":"`+out.str("id")+`"}`)
	if a.must(r, 422).errField() != "source_connection_id" {
		t.Fatalf("http_out as source: %v", r.body)
	}
	r = a.do("POST", "/v1/routes", keyA, `{"name":"x","filter":[{"path":"a","op":"gt","value":1}],"destination_connection_id":"`+out.str("id")+`"}`)
	if a.must(r, 422).errField() != "filter[0].op" {
		t.Fatalf("bad filter: %v", r.body)
	}

	// Project B can't see or use project A's connections.
	a.must(a.do("GET", "/v1/connections/"+out.str("id"), keyB, ""), 404)
	a.must(a.do("GET", "/v1/routes/"+route.str("id"), keyB, ""), 404)
	a.must(a.do("DELETE", "/v1/connections/"+out.str("id"), keyB, ""), 404)
	r = a.do("POST", "/v1/routes", keyB, `{"name":"steal","destination_connection_id":"`+out.str("id")+`"}`)
	if a.must(r, 422).errField() != "destination_connection_id" {
		t.Fatalf("cross-project destination: %v", r.body)
	}
	if items := a.must(a.do("GET", "/v1/connections", keyB, ""), 200).body["items"].([]any); len(items) != 0 {
		t.Fatalf("project B lists %d connections", len(items))
	}

	// PATCH: clear the event type, keep the rest.
	p := a.must(a.do("PATCH", "/v1/routes/"+route.str("id"), keyA, `{"event_type":null,"max_attempts":3}`), 200)
	if p.body["event_type"] != nil || p.body["max_attempts"] != 3.0 || p.body["name"] != "failed-runs" {
		t.Fatalf("route patch: %v", p.body)
	}
	a.must(a.do("PATCH", "/v1/routes/"+route.str("id"), keyA, `{"name":null}`), 422)

	// A destination in use can't be deleted.
	a.must(a.do("DELETE", "/v1/connections/"+out.str("id"), keyA, ""), 409)

	// PATCH a connection: remove an optional secret, reject a bad config.
	c := a.must(a.do("PATCH", "/v1/connections/"+out.str("id"), keyA, `{"secret":null,"enabled":false}`), 200)
	if c.body["has_secret"] != false || c.body["enabled"] != false {
		t.Fatalf("connection patch: %v", c.body)
	}
	r = a.do("PATCH", "/v1/connections/"+out.str("id"), keyA, `{"config":{"url":"ftp://x"}}`)
	if a.must(r, 422).errField() != "config.url" {
		t.Fatalf("bad config patch: %v", r.body)
	}

	// Deleting the source connection removes its routes; then the destination is free.
	a.must(a.do("DELETE", "/v1/connections/"+poll.str("id"), keyA, ""), 204)
	a.must(a.do("GET", "/v1/routes/"+route.str("id"), keyA, ""), 404)
	a.must(a.do("DELETE", "/v1/connections/"+out.str("id"), keyA, ""), 204)
}

func TestWebhookInNeedsSecret(t *testing.T) {
	a := newAPI(t)
	key := a.newProjectKey()
	body := `{"name":"hook","kind":"webhook_in","config":{"auth":"hmac_sha256","event_type":"app.created"}}`
	r := a.do("POST", "/v1/connections", key, body)
	if a.must(r, 422).errField() != "secret" {
		t.Fatalf("missing secret: %v", r.body)
	}
	body = strings.TrimSuffix(body, "}") + `,"secret":{"key":"0123456789abcdef"}}`
	c := a.must(a.do("POST", "/v1/connections", key, body), 201)
	r = a.do("PATCH", "/v1/connections/"+c.str("id"), key, `{"secret":null}`)
	if a.must(r, 422).errField() != "secret" {
		t.Fatalf("clearing a required secret: %v", r.body)
	}
}

func TestConnectionsPaginate(t *testing.T) {
	a := newAPI(t)
	key := a.newProjectKey()
	for _, name := range []string{"a", "b", "c"} {
		a.must(a.do("POST", "/v1/connections", key, `{"name":"`+name+`","kind":"http_out","config":{"url":"http://h/x"}}`), 201)
	}
	seen := map[string]bool{}
	path := "/v1/connections?limit=2"
	for range 3 {
		page := a.must(a.do("GET", path, key, ""), 200)
		for _, it := range page.body["items"].([]any) {
			seen[it.(map[string]any)["name"].(string)] = true
		}
		next, _ := page.body["next_cursor"].(string)
		if next == "" {
			break
		}
		path = "/v1/connections?limit=2&cursor=" + next
	}
	if len(seen) != 3 {
		t.Fatalf("saw %v, want a, b and c", seen)
	}
}
