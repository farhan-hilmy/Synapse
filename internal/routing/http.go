package routing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"synapse/internal/connection"
	"synapse/internal/email"
	"synapse/internal/filter"
	"synapse/internal/platform/httpx"
	"synapse/internal/project"
)

type store interface {
	Create(ctx context.Context, r Route) (Route, error)
	Get(ctx context.Context, projectID, id uuid.UUID) (Route, error)
	List(ctx context.Context, projectID uuid.UUID, limit int, after *httpx.Cursor) ([]Route, error)
	Update(ctx context.Context, r Route) (Route, error)
	Delete(ctx context.Context, projectID, id uuid.UUID) error
}

// connections looks up a project's connections to check a route's endpoints.
type connections interface {
	Get(ctx context.Context, projectID, id uuid.UUID) (connection.Connection, error)
}

// Handler serves /v1/routes for the authenticated project.
type Handler struct {
	store       store
	connections connections
	auth        func(http.Handler) http.Handler
}

func NewHandler(s store, conns connections, auth func(http.Handler) http.Handler) *Handler {
	return &Handler{store: s, connections: conns, auth: auth}
}

const maxBody = 64 << 10

func (h *Handler) Register(mux httpx.Router) {
	handle := func(pattern string, fn httpx.HandlerFunc) { mux.Handle(pattern, h.auth(httpx.Handle(fn))) }
	handle("POST /v1/routes", h.create)
	handle("GET /v1/routes", h.list)
	handle("GET /v1/routes/{id}", h.get)
	handle("PATCH /v1/routes/{id}", h.patch)
	handle("DELETE /v1/routes/{id}", h.delete)
}

func projectID(r *http.Request) uuid.UUID {
	id, ok := project.ID(r.Context())
	if !ok {
		panic("routing: handler reached without project authentication")
	}
	return id
}

func invalid(field, format string, a ...any) error {
	return httpx.ValidationFailed(field, "%s: %s", field, fmt.Sprintf(format, a...))
}

func apiError(err error) error {
	switch {
	case errors.Is(err, ErrNotFound):
		return httpx.NotFound("route")
	case errors.Is(err, ErrNameTaken):
		return httpx.Conflict("a route with this name already exists")
	}
	return err
}

// validate checks a complete route, including that its connections belong to
// the project and have the right kind.
func (h *Handler) validate(ctx context.Context, rt *Route) error {
	rt.Name = strings.TrimSpace(rt.Name)
	if rt.Name == "" || utf8.RuneCountInString(rt.Name) > 100 {
		return invalid("name", "must be 1–100 characters")
	}
	if rt.EventType != nil && !connection.ValidEventType(*rt.EventType) {
		return invalid("event_type", "%s", connection.EventTypeRule)
	}
	if rt.MaxAttempts < minMaxAttempts || rt.MaxAttempts > maxMaxAttempts {
		return invalid("max_attempts", "must be between %d and %d", minMaxAttempts, maxMaxAttempts)
	}
	if rt.Filter == nil {
		rt.Filter = filter.Filter{}
	}
	if err := rt.Filter.Validate(); err != nil {
		return filterError(err)
	}
	if rt.SourceConnectionID != nil {
		src, err := h.connections.Get(ctx, rt.ProjectID, *rt.SourceConnectionID)
		if errors.Is(err, connection.ErrNotFound) {
			return invalid("source_connection_id", "no such connection in this project")
		}
		if err != nil {
			return err
		}
		if !src.Kind.Inbound() {
			return invalid("source_connection_id", "must be a webhook_in or poll_http connection, not %s", src.Kind)
		}
	}
	dst, err := h.connections.Get(ctx, rt.ProjectID, rt.DestinationConnectionID)
	if errors.Is(err, connection.ErrNotFound) {
		return invalid("destination_connection_id", "no such connection in this project")
	}
	if err != nil {
		return err
	}
	if !dst.Kind.Outbound() {
		return invalid("destination_connection_id", "must be an http_out or email_out connection, not %s", dst.Kind)
	}
	// An email_out destination can only send email.send events; any other
	// event would fail at delivery, so say so now.
	if dst.Kind == connection.KindEmailOut && (rt.EventType == nil || *rt.EventType != email.EventType) {
		return invalid("event_type", "must be %s for an email_out destination", email.EventType)
	}
	return nil
}

func (h *Handler) create(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		Name                    string          `json:"name"`
		SourceConnectionID      *uuid.UUID      `json:"source_connection_id"`
		EventType               *string         `json:"event_type"`
		Filter                  json.RawMessage `json:"filter"`
		DestinationConnectionID *uuid.UUID      `json:"destination_connection_id"`
		MaxAttempts             *int            `json:"max_attempts"`
		Enabled                 *bool           `json:"enabled"`
	}
	if err := httpx.DecodeJSON(w, r, &req, maxBody); err != nil {
		return err
	}
	if req.DestinationConnectionID == nil {
		return invalid("destination_connection_id", "is required")
	}
	f, err := parseFilter(req.Filter)
	if err != nil {
		return err
	}
	rt := Route{
		ID: uuid.Must(uuid.NewV7()), ProjectID: projectID(r), Name: req.Name,
		SourceConnectionID: req.SourceConnectionID, EventType: req.EventType, Filter: f,
		DestinationConnectionID: *req.DestinationConnectionID,
		MaxAttempts:             defaultMaxAttempts, Enabled: req.Enabled == nil || *req.Enabled,
	}
	if req.MaxAttempts != nil {
		rt.MaxAttempts = *req.MaxAttempts
	}
	if err := h.validate(r.Context(), &rt); err != nil {
		return err
	}
	rt, err = h.store.Create(r.Context(), rt)
	if err != nil {
		return apiError(err)
	}
	httpx.WriteJSON(w, http.StatusCreated, rt)
	return nil
}

// parseFilter reports a filter error with the index and field of the bad condition.
func parseFilter(raw json.RawMessage) (filter.Filter, error) {
	f, err := filter.Parse(raw)
	if err != nil {
		return nil, filterError(err)
	}
	return f, nil
}

// filterError points at the bad condition, e.g. field "filter[0].op".
func filterError(err error) error {
	if fe, ok := errors.AsType[*filter.Error](err); ok {
		return invalid(fmt.Sprintf("filter[%d].%s", fe.Index, fe.Field), "%s", fe.Message)
	}
	return invalid("filter", "%s", err.Error())
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) error {
	page, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	if err := httpx.CursorUUID(page.Cursor); err != nil {
		return err
	}
	rows, err := h.store.List(r.Context(), projectID(r), page.Limit, page.Cursor)
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(rows, page.Limit, func(rt Route) httpx.Cursor {
		return httpx.Cursor{At: rt.CreatedAt, ID: rt.ID.String()}
	}))
	return nil
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathUUID(r, "id", "route")
	if err != nil {
		return err
	}
	rt, err := h.store.Get(r.Context(), projectID(r), id)
	if err != nil {
		return apiError(err)
	}
	httpx.WriteJSON(w, http.StatusOK, rt)
	return nil
}

func (h *Handler) patch(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathUUID(r, "id", "route")
	if err != nil {
		return err
	}
	var req struct {
		Name                    httpx.Optional[string]          `json:"name"`
		SourceConnectionID      httpx.Optional[uuid.UUID]       `json:"source_connection_id"`
		EventType               httpx.Optional[string]          `json:"event_type"`
		Filter                  httpx.Optional[json.RawMessage] `json:"filter"`
		DestinationConnectionID httpx.Optional[uuid.UUID]       `json:"destination_connection_id"`
		MaxAttempts             httpx.Optional[int]             `json:"max_attempts"`
		Enabled                 httpx.Optional[bool]            `json:"enabled"`
	}
	if err := httpx.DecodeJSON(w, r, &req, maxBody); err != nil {
		return err
	}
	rt, err := h.store.Get(r.Context(), projectID(r), id)
	if err != nil {
		return apiError(err)
	}
	for field, o := range map[string]bool{
		"name": req.Name.Null, "destination_connection_id": req.DestinationConnectionID.Null,
		"max_attempts": req.MaxAttempts.Null, "enabled": req.Enabled.Null,
	} {
		if o {
			return invalid(field, "can't be null")
		}
	}
	if req.Name.Set {
		rt.Name = req.Name.Value
	}
	if req.SourceConnectionID.Set {
		rt.SourceConnectionID = nil
		if !req.SourceConnectionID.Null {
			rt.SourceConnectionID = &req.SourceConnectionID.Value
		}
	}
	if req.EventType.Set {
		rt.EventType = nil
		if !req.EventType.Null {
			rt.EventType = &req.EventType.Value
		}
	}
	if req.Filter.Set {
		if rt.Filter, err = parseFilter(req.Filter.Value); err != nil {
			return err
		}
	}
	if req.DestinationConnectionID.Set {
		rt.DestinationConnectionID = req.DestinationConnectionID.Value
	}
	if req.MaxAttempts.Set {
		rt.MaxAttempts = req.MaxAttempts.Value
	}
	if req.Enabled.Set {
		rt.Enabled = req.Enabled.Value
	}
	if err := h.validate(r.Context(), &rt); err != nil {
		return err
	}
	rt, err = h.store.Update(r.Context(), rt)
	if err != nil {
		return apiError(err)
	}
	httpx.WriteJSON(w, http.StatusOK, rt)
	return nil
}

func (h *Handler) delete(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathUUID(r, "id", "route")
	if err != nil {
		return err
	}
	if err := h.store.Delete(r.Context(), projectID(r), id); err != nil {
		return apiError(err)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
