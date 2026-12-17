// Package client is a small client for the Synapse project API (the endpoints
// that take a project API key). Responses are returned as raw JSON, exactly as
// the API sent them, so callers see the same fields the API documents.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// maxResponse caps how much of a response is read. The largest legitimate
// response is an event timeline with a 1 MiB payload.
const maxResponse = 8 << 20

// Client calls one Synapse instance with one project API key.
type Client struct {
	base *url.URL
	key  string
	http *http.Client
}

// New returns a client for the Synapse at baseURL (e.g. http://localhost:8080).
// hc may be nil.
func New(baseURL, apiKey string, hc *http.Client) (*Client, error) {
	if baseURL == "" {
		return nil, errors.New("the Synapse URL is empty")
	}
	if apiKey == "" {
		return nil, errors.New("the API key is empty")
	}
	u, err := url.Parse(strings.TrimRight(baseURL, "/"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("the Synapse URL %q is not an absolute http or https URL", baseURL)
	}
	if hc == nil {
		hc = &http.Client{Timeout: 60 * time.Second}
	}
	return &Client{base: u, key: apiKey, http: hc}, nil
}

// Error is an error answer from the API: {"error": {"code", "message", "details"}}.
type Error struct {
	Status  int            `json:"-"`
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitempty"`
}

func (e *Error) Error() string {
	msg := fmt.Sprintf("synapse API: %s (HTTP %d", e.Message, e.Status)
	if e.Code != "" {
		msg += ", " + e.Code
	}
	if f, ok := e.Details["field"].(string); ok && f != "" {
		msg += ", field " + f
	}
	return msg + ")"
}

// Page selects a page of a list.
type Page struct {
	Limit  int    // 0 = the API's default
	Cursor string // the previous page's next_cursor
}

func (p Page) apply(q url.Values) {
	if p.Limit > 0 {
		q.Set("limit", strconv.Itoa(p.Limit))
	}
	if p.Cursor != "" {
		q.Set("cursor", p.Cursor)
	}
}

// EventFilter narrows ListEvents. Empty fields don't filter.
type EventFilter struct {
	Type               string
	Status             string
	SourceConnectionID string
	From, To           string // RFC 3339
}

// ExportRequest is the body of CreateExport.
type ExportRequest struct {
	Format string      `json:"format"`
	Query  ExportQuery `json:"query"`
	Fields []string    `json:"fields,omitempty"`
}

// ExportQuery selects the events of an export.
type ExportQuery struct {
	Type               string `json:"type,omitempty"`
	Status             string `json:"status,omitempty"`
	SourceConnectionID string `json:"source_connection_id,omitempty"`
	From               string `json:"from,omitempty"`
	To                 string `json:"to,omitempty"`
}

// Project returns the API key's project. It is also how to check the key.
func (c *Client) Project(ctx context.Context) (json.RawMessage, error) {
	return c.get(ctx, "/v1/project", nil)
}

func (c *Client) ListConnections(ctx context.Context, p Page) (json.RawMessage, error) {
	q := url.Values{}
	p.apply(q)
	return c.get(ctx, "/v1/connections", q)
}

func (c *Client) Connection(ctx context.Context, id string) (json.RawMessage, error) {
	path, err := idPath("/v1/connections/", id, "")
	if err != nil {
		return nil, err
	}
	return c.get(ctx, path, nil)
}

// ConnectionHealth reports how a connection is doing over window (e.g. 1h);
// an empty window means the API's default.
func (c *Client) ConnectionHealth(ctx context.Context, id, window string) (json.RawMessage, error) {
	path, err := idPath("/v1/connections/", id, "/health")
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	if window != "" {
		q.Set("window", window)
	}
	return c.get(ctx, path, q)
}

func (c *Client) ListRoutes(ctx context.Context, p Page) (json.RawMessage, error) {
	q := url.Values{}
	p.apply(q)
	return c.get(ctx, "/v1/routes", q)
}

func (c *Client) ListEvents(ctx context.Context, f EventFilter, p Page) (json.RawMessage, error) {
	q := url.Values{}
	for k, v := range map[string]string{
		"type": f.Type, "status": f.Status, "source_connection_id": f.SourceConnectionID, "from": f.From, "to": f.To,
	} {
		if v != "" {
			q.Set(k, v)
		}
	}
	p.apply(q)
	return c.get(ctx, "/v1/events", q)
}

// Event returns one event with its payload, deliveries and every attempt.
func (c *Client) Event(ctx context.Context, id string) (json.RawMessage, error) {
	path, err := idPath("/v1/events/", id, "")
	if err != nil {
		return nil, err
	}
	return c.get(ctx, path, nil)
}

// Summary reports activity between from and to (RFC 3339; empty = the API's defaults).
func (c *Client) Summary(ctx context.Context, from, to string) (json.RawMessage, error) {
	q := url.Values{}
	if from != "" {
		q.Set("from", from)
	}
	if to != "" {
		q.Set("to", to)
	}
	return c.get(ctx, "/v1/reports/summary", q)
}

func (c *Client) ListExports(ctx context.Context, p Page) (json.RawMessage, error) {
	q := url.Values{}
	p.apply(q)
	return c.get(ctx, "/v1/exports", q)
}

func (c *Client) Export(ctx context.Context, id string) (json.RawMessage, error) {
	path, err := idPath("/v1/exports/", id, "")
	if err != nil {
		return nil, err
	}
	return c.get(ctx, path, nil)
}

// RetryDelivery queues a dead delivery again.
func (c *Client) RetryDelivery(ctx context.Context, id string) (json.RawMessage, error) {
	path, err := idPath("/v1/deliveries/", id, "/retry")
	if err != nil {
		return nil, err
	}
	return c.do(ctx, http.MethodPost, path, nil, nil)
}

// PollNow polls a poll_http connection, waits for the poll and returns its record.
func (c *Client) PollNow(ctx context.Context, connectionID string) (json.RawMessage, error) {
	path, err := idPath("/v1/connections/", connectionID, "/poll")
	if err != nil {
		return nil, err
	}
	return c.do(ctx, http.MethodPost, path, nil, nil)
}

// CreateExport requests a report file; it is built in the background.
func (c *Client) CreateExport(ctx context.Context, r ExportRequest) (json.RawMessage, error) {
	body, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	return c.do(ctx, http.MethodPost, "/v1/exports", nil, body)
}

// idPath builds prefix+id+suffix. IDs are checked to be UUIDs so that a
// caller can't reach another endpoint through the ID.
func idPath(prefix, id, suffix string) (string, error) {
	u, err := uuid.Parse(id)
	if err != nil {
		return "", fmt.Errorf("%q is not a valid ID (a UUID is expected)", id)
	}
	return prefix + u.String() + suffix, nil
}

func (c *Client) get(ctx context.Context, path string, q url.Values) (json.RawMessage, error) {
	return c.do(ctx, http.MethodGet, path, q, nil)
}

func (c *Client) do(ctx context.Context, method, path string, q url.Values, body []byte) (json.RawMessage, error) {
	u := *c.base
	u.Path = c.base.Path + path
	u.RawQuery = q.Encode()

	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	res, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("synapse API unreachable: %w", err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxResponse+1))
	if err != nil {
		return nil, fmt.Errorf("read synapse API response: %w", err)
	}
	if len(raw) > maxResponse {
		return nil, fmt.Errorf("synapse API response is over %d bytes", maxResponse)
	}

	if res.StatusCode >= 400 {
		apiErr := &Error{Status: res.StatusCode}
		var env struct {
			Error *Error `json:"error"`
		}
		if json.Unmarshal(raw, &env) == nil && env.Error != nil {
			env.Error.Status = res.StatusCode
			apiErr = env.Error
		} else {
			apiErr.Message = http.StatusText(res.StatusCode)
		}
		return nil, apiErr
	}
	if !json.Valid(raw) {
		return nil, fmt.Errorf("synapse API answered HTTP %d with a body that isn't JSON", res.StatusCode)
	}
	return raw, nil
}
