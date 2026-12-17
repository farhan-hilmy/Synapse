package mcpserver_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"synapse/internal/client"
	"synapse/internal/mcpserver"
)

const (
	key    = "syn_test-key"
	connID = "0193a2c0-0000-7000-8000-000000000002"
	evID   = "0193a2c0-0000-7000-8000-000000000001"
	delID  = "0193a2c0-0000-7000-8000-000000000003"
	expID  = "0193a2c0-0000-7000-8000-000000000009"
)

// fakeAPI answers like Synapse and records the requests it gets.
type fakeAPI struct {
	srv     *httptest.Server
	mu      sync.Mutex
	reqs    []recorded
	answers map[string]answer // "METHOD /path" -> answer
}

type recorded struct {
	method, path, auth, body string
	query                    map[string]string
}

type answer struct {
	status int
	body   string
}

func newFakeAPI(t *testing.T) *fakeAPI {
	f := &fakeAPI{answers: map[string]answer{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		q := map[string]string{}
		for k := range r.URL.Query() {
			q[k] = r.URL.Query().Get(k)
		}
		f.mu.Lock()
		f.reqs = append(f.reqs, recorded{r.Method, r.URL.Path, r.Header.Get("Authorization"), string(body), q})
		a, ok := f.answers[r.Method+" "+r.URL.Path]
		f.mu.Unlock()
		if !ok {
			a = answer{404, `{"error":{"code":"not_found","message":"no such thing"}}`}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(a.status)
		_, _ = w.Write([]byte(a.body))
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeAPI) on(method, path string, status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answers[method+" "+path] = answer{status, body}
}

func (f *fakeAPI) last(t *testing.T) recorded {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.reqs) == 0 {
		t.Fatal("no request reached the API")
	}
	return f.reqs[len(f.reqs)-1]
}

func (f *fakeAPI) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.reqs)
}

// connect starts the MCP server on the fake API and returns a connected client session.
func connect(t *testing.T, f *fakeAPI, allowWrites bool) *mcp.ClientSession {
	t.Helper()
	c, err := client.New(f.srv.URL, key, f.srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	s := mcpserver.New(c, mcpserver.Options{AllowWrites: allowWrites, Version: "test"})
	st, ct := mcp.NewInMemoryTransports()
	ctx := context.Background()
	ss, err := s.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close(); _ = ss.Wait() })
	return cs
}

func call(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (text string, isError bool) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: protocol error: %v", name, err)
	}
	if len(res.Content) != 1 {
		t.Fatalf("%s: %d content blocks, want 1", name, len(res.Content))
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("%s: content is %T, want text", name, res.Content[0])
	}
	return tc.Text, res.IsError
}

func mustOK(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) string {
	t.Helper()
	text, isErr := call(t, cs, name, args)
	if isErr {
		t.Fatalf("%s: tool error: %s", name, text)
	}
	return text
}

func toolNames(t *testing.T, cs *mcp.ClientSession) []string {
	t.Helper()
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range res.Tools {
		if tool.Description == "" {
			t.Errorf("%s has no description", tool.Name)
		}
		schema, _ := json.Marshal(tool.InputSchema)
		if !strings.Contains(string(schema), `"type":"object"`) {
			t.Errorf("%s: input schema %s is not an object schema", tool.Name, schema)
		}
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	return names
}

var readTools = []string{"get_connection", "get_event", "get_export", "get_project", "get_summary",
	"list_connections", "list_events", "list_exports", "list_routes"}

func TestReadOnlyByDefault(t *testing.T) {
	cs := connect(t, newFakeAPI(t), false)
	if got := toolNames(t, cs); !slices.Equal(got, readTools) {
		t.Fatalf("tools = %v, want %v", got, readTools)
	}
	// A write tool that isn't registered can't be called either.
	if res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "retry_delivery",
		Arguments: map[string]any{"delivery_id": delID}}); err == nil && !res.IsError {
		t.Fatal("retry_delivery worked without --allow-writes")
	}
}

func TestAllowWritesAddsWriteTools(t *testing.T) {
	cs := connect(t, newFakeAPI(t), true)
	want := slices.Sorted(slices.Values(append(slices.Clone(readTools), "create_export", "poll_now", "retry_delivery")))
	if got := toolNames(t, cs); !slices.Equal(got, want) {
		t.Fatalf("tools = %v, want %v", got, want)
	}
}

func TestReadTools(t *testing.T) {
	f := newFakeAPI(t)
	cs := connect(t, f, false)
	page := `{"items":[],"next_cursor":null}`
	f.on("GET", "/v1/project", 200, `{"id":"p","slug":"shop","name":"Shop","retention_days":30}`)
	f.on("GET", "/v1/connections", 200, page)
	f.on("GET", "/v1/routes", 200, page)
	f.on("GET", "/v1/events", 200, page)
	f.on("GET", "/v1/exports", 200, page)
	f.on("GET", "/v1/exports/"+expID, 200, `{"id":"`+expID+`","status":"queued"}`)
	f.on("GET", "/v1/reports/summary", 200, `{"events":{"total":3}}`)

	cases := []struct {
		tool      string
		args      map[string]any
		path      string
		query     map[string]string
		wantInOut string
	}{
		{"get_project", nil, "/v1/project", map[string]string{}, `"slug":"shop"`},
		{"list_connections", nil, "/v1/connections", map[string]string{"limit": "20"}, `"items":[]`},
		{"list_connections", map[string]any{"limit": 5, "cursor": "abc"}, "/v1/connections",
			map[string]string{"limit": "5", "cursor": "abc"}, `"items":[]`},
		{"list_routes", nil, "/v1/routes", map[string]string{"limit": "20"}, `"items":[]`},
		{"list_events", map[string]any{"status": "failed", "type": "app.order.created", "source_connection_id": connID,
			"from": "2026-12-01T00:00:00Z", "to": "2026-12-02T00:00:00Z", "limit": 50}, "/v1/events",
			map[string]string{"status": "failed", "type": "app.order.created", "source_connection_id": connID,
				"from": "2026-12-01T00:00:00Z", "to": "2026-12-02T00:00:00Z", "limit": "50"}, `"items":[]`},
		{"list_exports", nil, "/v1/exports", map[string]string{"limit": "20"}, `"items":[]`},
		{"get_export", map[string]any{"id": expID}, "/v1/exports/" + expID, map[string]string{}, `"status":"queued"`},
		{"get_summary", map[string]any{"from": "2026-12-01T00:00:00Z"}, "/v1/reports/summary",
			map[string]string{"from": "2026-12-01T00:00:00Z"}, `"total":3`},
	}
	for _, tc := range cases {
		t.Run(tc.tool, func(t *testing.T) {
			out := mustOK(t, cs, tc.tool, tc.args)
			if !strings.Contains(out, tc.wantInOut) {
				t.Errorf("output %s doesn't contain %s", out, tc.wantInOut)
			}
			r := f.last(t)
			if r.method != "GET" || r.path != tc.path {
				t.Errorf("request %s %s, want GET %s", r.method, r.path, tc.path)
			}
			if r.auth != "Bearer "+key {
				t.Errorf("Authorization = %q", r.auth)
			}
			if !mapsEqual(r.query, tc.query) {
				t.Errorf("query = %v, want %v", r.query, tc.query)
			}
		})
	}
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func TestGetConnectionIncludesHealth(t *testing.T) {
	f := newFakeAPI(t)
	cs := connect(t, f, false)
	f.on("GET", "/v1/connections/"+connID, 200, `{"id":"`+connID+`","kind":"http_out","has_secret":true}`)
	f.on("GET", "/v1/connections/"+connID+"/health", 200, `{"status":"degraded"}`)

	var got struct {
		Connection map[string]any `json:"connection"`
		Health     map[string]any `json:"health"`
	}
	if err := json.Unmarshal([]byte(mustOK(t, cs, "get_connection", map[string]any{"id": connID, "window": "15m"})), &got); err != nil {
		t.Fatal(err)
	}
	if got.Connection["has_secret"] != true || got.Health["status"] != "degraded" {
		t.Fatalf("got %+v", got)
	}
	if r := f.last(t); r.path != "/v1/connections/"+connID+"/health" || r.query["window"] != "15m" {
		t.Fatalf("health request %s %v", r.path, r.query)
	}
}

func TestGetEventPayload(t *testing.T) {
	f := newFakeAPI(t)
	cs := connect(t, f, false)
	small := `{"id":"` + evID + `","status":"failed","payload":{"order_id":42},"deliveries":[{"id":"` + delID + `","status":"dead"}]}`
	f.on("GET", "/v1/events/"+evID, 200, small)

	out := mustOK(t, cs, "get_event", map[string]any{"id": evID})
	if !strings.Contains(out, `"order_id":42`) || !strings.Contains(out, delID) {
		t.Fatalf("output %s", out)
	}
	out = mustOK(t, cs, "get_event", map[string]any{"id": evID, "include_payload": false})
	if strings.Contains(out, "payload") || !strings.Contains(out, delID) {
		t.Fatalf("include_payload=false: %s", out)
	}

	big := `{"id":"` + evID + `","status":"failed","payload":{"blob":"` + strings.Repeat("x", 40<<10) + `"},"deliveries":[]}`
	f.on("GET", "/v1/events/"+evID, 200, big)
	out = mustOK(t, cs, "get_event", map[string]any{"id": evID})
	if len(out) > 4<<10 || !strings.Contains(out, `"omitted":true`) || !strings.Contains(out, `"status":"failed"`) {
		t.Fatalf("big payload not left out (%d bytes): %.300s", len(out), out)
	}
}

func TestListLimitIsCapped(t *testing.T) {
	f := newFakeAPI(t)
	cs := connect(t, f, false)
	for _, limit := range []int{51, -1} {
		text, isErr := call(t, cs, "list_events", map[string]any{"limit": limit})
		if !isErr || !strings.Contains(text, "limit must be between 1 and 50") {
			t.Errorf("limit %d: isError=%v %s", limit, isErr, text)
		}
	}
	if f.count() != 0 {
		t.Fatalf("%d requests reached the API", f.count())
	}
}

func TestAPIErrorsAreToolErrors(t *testing.T) {
	f := newFakeAPI(t)
	cs := connect(t, f, true)
	f.on("POST", "/v1/deliveries/"+delID+"/retry", 409,
		`{"error":{"code":"conflict","message":"only a dead delivery can be retried"}}`)

	text, isErr := call(t, cs, "retry_delivery", map[string]any{"delivery_id": delID})
	if !isErr || !strings.Contains(text, "only a dead delivery can be retried") || !strings.Contains(text, "409") {
		t.Fatalf("isError=%v %s", isErr, text)
	}
	// An unknown event is the API's 404, also as a tool error.
	text, isErr = call(t, cs, "get_event", map[string]any{"id": evID})
	if !isErr || !strings.Contains(text, "no such thing") {
		t.Fatalf("isError=%v %s", isErr, text)
	}
	// The server keeps working after errors.
	f.on("GET", "/v1/project", 200, `{"slug":"shop"}`)
	mustOK(t, cs, "get_project", nil)
}

func TestBadIDsNeverReachTheAPI(t *testing.T) {
	f := newFakeAPI(t)
	cs := connect(t, f, true)
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"get_event", map[string]any{"id": "../admin/projects"}},
		{"get_connection", map[string]any{"id": "x"}},
		{"get_export", map[string]any{"id": ""}},
		{"retry_delivery", map[string]any{"delivery_id": "1/../../admin"}},
		{"poll_now", map[string]any{"connection_id": "nope"}},
	} {
		text, isErr := call(t, cs, tc.tool, tc.args)
		if !isErr || !strings.Contains(text, "not a valid ID") {
			t.Errorf("%s %v: isError=%v %s", tc.tool, tc.args, isErr, text)
		}
	}
	if f.count() != 0 {
		t.Fatalf("%d requests reached the API", f.count())
	}
}

func TestMissingRequiredArgument(t *testing.T) {
	cs := connect(t, newFakeAPI(t), false)
	if _, isErr := call(t, cs, "get_event", map[string]any{}); !isErr {
		t.Fatal("get_event without id worked")
	}
}

func TestWriteTools(t *testing.T) {
	f := newFakeAPI(t)
	cs := connect(t, f, true)
	f.on("POST", "/v1/deliveries/"+delID+"/retry", 202, `{"delivery_id":"`+delID+`","status":"pending"}`)
	f.on("POST", "/v1/connections/"+connID+"/poll", 200, `{"id":7,"items_new":2,"error":null}`)
	f.on("POST", "/v1/exports", 202, `{"export_id":"`+expID+`","status":"queued"}`)

	if out := mustOK(t, cs, "retry_delivery", map[string]any{"delivery_id": delID}); !strings.Contains(out, `"pending"`) {
		t.Errorf("retry_delivery: %s", out)
	}
	if r := f.last(t); r.method != "POST" || r.path != "/v1/deliveries/"+delID+"/retry" {
		t.Errorf("retry request %s %s", r.method, r.path)
	}

	if out := mustOK(t, cs, "poll_now", map[string]any{"connection_id": connID}); !strings.Contains(out, `"items_new":2`) {
		t.Errorf("poll_now: %s", out)
	}
	if r := f.last(t); r.method != "POST" || r.path != "/v1/connections/"+connID+"/poll" {
		t.Errorf("poll request %s %s", r.method, r.path)
	}

	out := mustOK(t, cs, "create_export", map[string]any{"format": "csv",
		"query": map[string]any{"type": "app.order.created", "status": "failed"}, "fields": []string{"payload.order_id"}})
	if !strings.Contains(out, expID) {
		t.Errorf("create_export: %s", out)
	}
	r := f.last(t)
	var body map[string]any
	if err := json.Unmarshal([]byte(r.body), &body); err != nil {
		t.Fatalf("export body %q: %v", r.body, err)
	}
	want := `{"fields":["payload.order_id"],"format":"csv","query":{"status":"failed","type":"app.order.created"}}`
	if got, _ := json.Marshal(body); string(got) != want {
		t.Errorf("export body %s, want %s", got, want)
	}
}
