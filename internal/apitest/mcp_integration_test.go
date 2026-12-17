//go:build integration

package apitest

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"synapse/internal/client"
	"synapse/internal/mcpserver"
)

// mcpSession connects an MCP client to an MCP server that calls a's API with key.
func (a *api) mcpSession(key string, allowWrites bool) *mcp.ClientSession {
	a.t.Helper()
	c, err := client.New(a.srv.URL, key, a.srv.Client())
	if err != nil {
		a.t.Fatal(err)
	}
	st, ct := mcp.NewInMemoryTransports()
	ctx := context.Background()
	ss, err := mcpserver.New(c, mcpserver.Options{AllowWrites: allowWrites}).Connect(ctx, st, nil)
	if err != nil {
		a.t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "it"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		a.t.Fatal(err)
	}
	a.t.Cleanup(func() { _ = cs.Close(); _ = ss.Wait() })
	return cs
}

func mcpCall(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) map[string]any {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	text := res.Content[0].(*mcp.TextContent).Text
	if res.IsError {
		t.Fatalf("%s: tool error: %s", name, text)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("%s: %v: %s", name, err, text)
	}
	return out
}

// An agent finds a failed event, sees why it failed, and retries it.
func TestMCPFindAndRetryFailedEvent(t *testing.T) {
	a := newAPI(t)
	a.startWorkers()
	key := a.newProjectKey()
	rcv := newReceiver(t)
	rcv.status.Store(500)
	const signingKey = "mcp-test-signing-key-0123456789"
	destID := a.setupRoute(key, rcv, 1, `,"secret":{"signing_key":"`+signingKey+`"}`)

	ev := a.must(a.do("POST", "/v1/events", key, `{"type":"app.order.created","payload":{"order_id":42}}`), 202)
	eventID := ev.str("event_id")
	eventually(t, "the delivery to die", func() bool { return a.eventStatus(eventID) == "failed" })

	cs := a.mcpSession(key, true)

	// Read: the failed event shows up, with the reason.
	list := mcpCall(t, cs, "list_events", map[string]any{"status": "failed"})
	items, _ := list["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["id"] != eventID {
		t.Fatalf("list_events: %v", list)
	}
	got := mcpCall(t, cs, "get_event", map[string]any{"id": eventID})
	dels, _ := got["deliveries"].([]any)
	if len(dels) != 1 {
		t.Fatalf("get_event deliveries: %v", got)
	}
	del := dels[0].(map[string]any)
	if del["status"] != "dead" || !strings.Contains(del["last_error"].(string), "500") {
		t.Fatalf("delivery: %v", del)
	}
	if p, _ := got["payload"].(map[string]any); p["order_id"] != float64(42) {
		t.Fatalf("payload: %v", got["payload"])
	}

	// The destination's health reflects the failure; its secret is not shown.
	conn := mcpCall(t, cs, "get_connection", map[string]any{"id": destID})
	if h := conn["health"].(map[string]any); h["status"] == "healthy" || h["status"] == "unknown" {
		t.Fatalf("health: %v", h)
	}
	if raw, _ := json.Marshal(conn); strings.Contains(string(raw), signingKey) {
		t.Fatalf("connection output contains the secret: %s", raw)
	}
	if c := conn["connection"].(map[string]any); c["has_secret"] != true {
		t.Fatalf("connection: %v", c)
	}

	// Write: fix the destination and retry.
	rcv.status.Store(200)
	retry := mcpCall(t, cs, "retry_delivery", map[string]any{"delivery_id": del["id"]})
	if retry["status"] != "pending" {
		t.Fatalf("retry_delivery: %v", retry)
	}
	eventually(t, "the retried event to be delivered", func() bool { return a.eventStatus(eventID) == "delivered" })

	// Another project's key sees none of it.
	other := a.mcpSession(a.newProjectKey(), false)
	res, err := other.CallTool(context.Background(), &mcp.CallToolParams{Name: "get_event", Arguments: map[string]any{"id": eventID}})
	if err != nil || !res.IsError {
		t.Fatalf("another project's key read the event: %v %+v", err, res)
	}
}
