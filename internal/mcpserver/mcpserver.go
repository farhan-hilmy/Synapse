// Package mcpserver exposes the Synapse project API as MCP tools, so that an
// AI agent can check on a project and, when allowed, act on it.
//
// Every tool goes through the HTTP API with one project API key, so an agent
// sees and changes exactly what that key allows. Tools that change something
// are only registered with Options.AllowWrites.
package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"synapse/internal/client"
)

const (
	defaultLimit = 20
	maxLimit     = 50
	// maxPayload is the largest event payload get_event returns as is. A
	// bigger one is replaced by a note, so one event can't fill an agent's
	// context.
	maxPayload = 32 << 10
)

// Options configure the server.
type Options struct {
	// AllowWrites registers the tools that change something:
	// retry_delivery, poll_now and create_export.
	AllowWrites bool
	// Version is reported to clients.
	Version string
}

// API is what the tools call. *client.Client implements it.
type API interface {
	Project(ctx context.Context) (json.RawMessage, error)
	ListConnections(ctx context.Context, p client.Page) (json.RawMessage, error)
	Connection(ctx context.Context, id string) (json.RawMessage, error)
	ConnectionHealth(ctx context.Context, id, window string) (json.RawMessage, error)
	ListRoutes(ctx context.Context, p client.Page) (json.RawMessage, error)
	ListEvents(ctx context.Context, f client.EventFilter, p client.Page) (json.RawMessage, error)
	Event(ctx context.Context, id string) (json.RawMessage, error)
	Summary(ctx context.Context, from, to string) (json.RawMessage, error)
	ListExports(ctx context.Context, p client.Page) (json.RawMessage, error)
	Export(ctx context.Context, id string) (json.RawMessage, error)
	RetryDelivery(ctx context.Context, id string) (json.RawMessage, error)
	PollNow(ctx context.Context, connectionID string) (json.RawMessage, error)
	CreateExport(ctx context.Context, r client.ExportRequest) (json.RawMessage, error)
}

var _ API = (*client.Client)(nil)

const instructions = `Synapse is an integration platform. Connections are the endpoints of outside
applications: webhook_in and poll_http bring events in, http_out sends them
out over HTTP, and email_out sends email.send events as email. Routes decide
which events go to which destination; each match
is a delivery, retried with backoff until it succeeds or runs out of attempts
("dead"). An event is "delivered" when all its deliveries succeeded, "failed"
when one is dead, "pending" while work remains, and "no_route" when nothing
matched.

To find out why something failed: list_events with status "failed", then
get_event for its deliveries and every attempt (HTTP status, error, response).
get_connection shows a connection with its health.

Lists return {"items", "next_cursor"}; pass next_cursor as cursor for the next
page. All times are RFC 3339.`

// New returns an MCP server whose tools call api.
func New(api API, opts Options) *mcp.Server {
	version := opts.Version
	if version == "" {
		version = "dev"
	}
	s := mcp.NewServer(&mcp.Implementation{Name: "synapse", Title: "Synapse", Version: version},
		&mcp.ServerOptions{Instructions: instructions})
	t := tools{api: api}

	readOnly := &mcp.ToolAnnotations{ReadOnlyHint: true}
	mcp.AddTool(s, &mcp.Tool{Name: "get_project", Annotations: readOnly,
		Description: "The project this server's API key belongs to: id, slug, name and retention period."}, t.getProject)
	mcp.AddTool(s, &mcp.Tool{Name: "list_connections", Annotations: readOnly,
		Description: "List the project's connections, newest first. Configs are shown with defaults filled in; secrets never are (has_secret says whether one is set)."}, t.listConnections)
	mcp.AddTool(s, &mcp.Tool{Name: "get_connection", Annotations: readOnly,
		Description: "One connection with its health over a time window: healthy, degraded, down or unknown, the last success and error, and counts of events, polls or deliveries."}, t.getConnection)
	mcp.AddTool(s, &mcp.Tool{Name: "list_routes", Annotations: readOnly,
		Description: "List the project's routes, newest first. A route sends matching events (by source, event type and filter) to an http_out or email_out destination."}, t.listRoutes)
	mcp.AddTool(s, &mcp.Tool{Name: "list_events", Annotations: readOnly,
		Description: "List events, newest first, without payloads. Filter by type, status, source connection and time range."}, t.listEvents)
	mcp.AddTool(s, &mcp.Tool{Name: "get_event", Annotations: readOnly,
		Description: "One event with its payload, its deliveries and every delivery attempt (HTTP status, error and the start of the response). Use it to find out why an event failed."}, t.getEvent)
	mcp.AddTool(s, &mcp.Tool{Name: "get_summary", Annotations: readOnly,
		Description: "Activity between two times (default: the last 24 hours): events by status and type, deliveries, success rate, latency and the most common errors."}, t.getSummary)
	mcp.AddTool(s, &mcp.Tool{Name: "list_exports", Annotations: readOnly,
		Description: "List export requests (report files built from events), newest first, with their status."}, t.listExports)
	mcp.AddTool(s, &mcp.Tool{Name: "get_export", Annotations: readOnly,
		Description: "One export: its query, status, error, row count and file."}, t.getExport)

	if opts.AllowWrites {
		notDestructive := false
		mcp.AddTool(s, &mcp.Tool{Name: "retry_delivery",
			Annotations: &mcp.ToolAnnotations{DestructiveHint: &notDestructive},
			Description: "Retry a dead delivery: it gets a fresh attempt budget and is sent again soon. Only a delivery with status \"dead\" can be retried; get_event shows delivery IDs."}, t.retryDelivery)
		mcp.AddTool(s, &mcp.Tool{Name: "poll_now",
			Annotations: &mcp.ToolAnnotations{DestructiveHint: &notDestructive},
			Description: "Poll a poll_http connection now instead of waiting for its schedule. Waits for the poll and returns what it found; a poll that hit errors still returns, with the error in the record."}, t.pollNow)
		mcp.AddTool(s, &mcp.Tool{Name: "create_export",
			Annotations: &mcp.ToolAnnotations{DestructiveHint: &notDestructive},
			Description: "Request a report file (CSV or JSON Lines) of the events a query selects. It is built in the background; check it with get_export."}, t.createExport)
	}
	return s
}

type tools struct{ api API }

// ── inputs ─────────────────────────────────────────────────────────────────

type pageIn struct {
	Limit  int    `json:"limit,omitempty" jsonschema:"how many items to return, 1-50 (default 20)"`
	Cursor string `json:"cursor,omitempty" jsonschema:"the next_cursor of the previous page"`
}

func (p pageIn) page() (client.Page, error) {
	switch {
	case p.Limit == 0:
		p.Limit = defaultLimit
	case p.Limit < 0 || p.Limit > maxLimit:
		return client.Page{}, fmt.Errorf("limit must be between 1 and %d", maxLimit)
	}
	return client.Page{Limit: p.Limit, Cursor: p.Cursor}, nil
}

type noIn struct{}

type connectionIn struct {
	ID     string `json:"id" jsonschema:"the connection's ID"`
	Window string `json:"window,omitempty" jsonschema:"how far back to look for health, e.g. 15m, 1h or 7d (5m-7d, default 1h)"`
}

type eventsIn struct {
	Type               string `json:"type,omitempty" jsonschema:"only events of this type, e.g. app.order.created"`
	Status             string `json:"status,omitempty" jsonschema:"only events with this status: no_route, pending, delivered or failed"`
	SourceConnectionID string `json:"source_connection_id,omitempty" jsonschema:"only events from this connection"`
	From               string `json:"from,omitempty" jsonschema:"received at or after this time (RFC 3339)"`
	To                 string `json:"to,omitempty" jsonschema:"received before this time (RFC 3339)"`
	pageIn
}

type eventIn struct {
	ID             string `json:"id" jsonschema:"the event's ID"`
	IncludePayload *bool  `json:"include_payload,omitempty" jsonschema:"include the event's payload (default true; payloads over 32 KiB are left out anyway)"`
}

type summaryIn struct {
	From string `json:"from,omitempty" jsonschema:"start of the range (RFC 3339); default 24 hours before to"`
	To   string `json:"to,omitempty" jsonschema:"end of the range (RFC 3339); default now. At most 90 days after from"`
}

type idIn struct {
	ID string `json:"id" jsonschema:"the ID"`
}

type deliveryIn struct {
	DeliveryID string `json:"delivery_id" jsonschema:"the dead delivery's ID, from get_event"`
}

type pollIn struct {
	ConnectionID string `json:"connection_id" jsonschema:"the poll_http connection's ID"`
}

type exportIn struct {
	Format string             `json:"format" jsonschema:"csv, or json for JSON Lines of whole events"`
	Query  client.ExportQuery `json:"query" jsonschema:"which events to include; at most 100000"`
	Fields []string           `json:"fields,omitempty" jsonschema:"CSV only: columns, as dotted paths into {id, type, status, received_at, payload}, e.g. payload.order_id"`
}

// ── handlers ───────────────────────────────────────────────────────────────

func (t tools) getProject(ctx context.Context, _ *mcp.CallToolRequest, _ noIn) (*mcp.CallToolResult, any, error) {
	return result(t.api.Project(ctx))
}

func (t tools) listConnections(ctx context.Context, _ *mcp.CallToolRequest, in pageIn) (*mcp.CallToolResult, any, error) {
	p, err := in.page()
	if err != nil {
		return nil, nil, err
	}
	return result(t.api.ListConnections(ctx, p))
}

func (t tools) getConnection(ctx context.Context, _ *mcp.CallToolRequest, in connectionIn) (*mcp.CallToolResult, any, error) {
	conn, err := t.api.Connection(ctx, in.ID)
	if err != nil {
		return nil, nil, err
	}
	health, err := t.api.ConnectionHealth(ctx, in.ID, in.Window)
	if err != nil {
		return nil, nil, err
	}
	return result(json.Marshal(map[string]json.RawMessage{"connection": conn, "health": health}))
}

func (t tools) listRoutes(ctx context.Context, _ *mcp.CallToolRequest, in pageIn) (*mcp.CallToolResult, any, error) {
	p, err := in.page()
	if err != nil {
		return nil, nil, err
	}
	return result(t.api.ListRoutes(ctx, p))
}

func (t tools) listEvents(ctx context.Context, _ *mcp.CallToolRequest, in eventsIn) (*mcp.CallToolResult, any, error) {
	p, err := in.page()
	if err != nil {
		return nil, nil, err
	}
	f := client.EventFilter{Type: in.Type, Status: in.Status, SourceConnectionID: in.SourceConnectionID, From: in.From, To: in.To}
	return result(t.api.ListEvents(ctx, f, p))
}

func (t tools) getEvent(ctx context.Context, _ *mcp.CallToolRequest, in eventIn) (*mcp.CallToolResult, any, error) {
	raw, err := t.api.Event(ctx, in.ID)
	if err != nil {
		return nil, nil, err
	}
	include := in.IncludePayload == nil || *in.IncludePayload
	var ev map[string]json.RawMessage
	if err := json.Unmarshal(raw, &ev); err != nil {
		return nil, nil, fmt.Errorf("unexpected event response: %w", err)
	}
	switch p := ev["payload"]; {
	case !include:
		delete(ev, "payload")
	case len(p) > maxPayload:
		note, _ := json.Marshal(map[string]any{
			"omitted":    true,
			"size_bytes": len(p),
			"reason":     fmt.Sprintf("the payload is over %d KiB; export the event (create_export with format json) to see it", maxPayload>>10),
		})
		ev["payload"] = note
	}
	return result(json.Marshal(ev))
}

func (t tools) getSummary(ctx context.Context, _ *mcp.CallToolRequest, in summaryIn) (*mcp.CallToolResult, any, error) {
	return result(t.api.Summary(ctx, in.From, in.To))
}

func (t tools) listExports(ctx context.Context, _ *mcp.CallToolRequest, in pageIn) (*mcp.CallToolResult, any, error) {
	p, err := in.page()
	if err != nil {
		return nil, nil, err
	}
	return result(t.api.ListExports(ctx, p))
}

func (t tools) getExport(ctx context.Context, _ *mcp.CallToolRequest, in idIn) (*mcp.CallToolResult, any, error) {
	return result(t.api.Export(ctx, in.ID))
}

func (t tools) retryDelivery(ctx context.Context, _ *mcp.CallToolRequest, in deliveryIn) (*mcp.CallToolResult, any, error) {
	return result(t.api.RetryDelivery(ctx, in.DeliveryID))
}

func (t tools) pollNow(ctx context.Context, _ *mcp.CallToolRequest, in pollIn) (*mcp.CallToolResult, any, error) {
	return result(t.api.PollNow(ctx, in.ConnectionID))
}

func (t tools) createExport(ctx context.Context, _ *mcp.CallToolRequest, in exportIn) (*mcp.CallToolResult, any, error) {
	return result(t.api.CreateExport(ctx, client.ExportRequest{Format: in.Format, Query: in.Query, Fields: in.Fields}))
}

// result turns an API answer into a tool result. An error becomes a tool
// error (IsError) carrying the API's message, so the agent can read it and
// the server keeps running.
func result(raw json.RawMessage, err error) (*mcp.CallToolResult, any, error) {
	if err != nil {
		return nil, nil, err
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(bytes.TrimSpace(raw))}}}, nil, nil
}
