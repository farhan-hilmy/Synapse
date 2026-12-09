package monitor

import (
	"errors"
	"net/http"

	"github.com/google/uuid"

	"synapse/internal/connection"
	"synapse/internal/platform/httpx"
	"synapse/internal/project"
)

// Handler serves the read-only monitoring API.
type Handler struct {
	store *Store
	auth  func(http.Handler) http.Handler
}

func NewHandler(s *Store, auth func(http.Handler) http.Handler) *Handler {
	return &Handler{store: s, auth: auth}
}

func (h *Handler) Register(mux *http.ServeMux) {
	handle := func(pattern string, fn httpx.HandlerFunc) { mux.Handle(pattern, h.auth(httpx.Handle(fn))) }
	handle("GET /v1/events", h.listEvents)
	handle("GET /v1/events/{id}", h.getEvent)
	handle("GET /v1/connections/{id}/health", h.health)
	handle("GET /v1/reports/summary", h.summary)
}

func projectID(r *http.Request) uuid.UUID {
	id, ok := project.ID(r.Context())
	if !ok {
		panic("monitor: handler reached without project authentication")
	}
	return id
}

var eventStatuses = map[string]bool{"no_route": true, "pending": true, "delivered": true, "failed": true}

func (h *Handler) listEvents(w http.ResponseWriter, r *http.Request) error {
	page, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	if err := httpx.CursorUUID(page.Cursor); err != nil {
		return err
	}
	q := r.URL.Query()
	var f EventFilter
	if v := q.Get("type"); v != "" {
		if !connection.ValidEventType(v) {
			return httpx.InvalidRequest("type %s", connection.EventTypeRule)
		}
		f.Type = &v
	}
	if v := q.Get("status"); v != "" {
		if !eventStatuses[v] {
			return httpx.InvalidRequest("status must be one of no_route, pending, delivered, failed")
		}
		f.Status = &v
	}
	if v := q.Get("source_connection_id"); v != "" {
		id, err := uuid.Parse(v)
		if err != nil {
			return httpx.InvalidRequest("source_connection_id must be a UUID")
		}
		f.SourceID = &id
	}
	if f.From, err = optionalTime(r, "from"); err != nil {
		return err
	}
	if f.To, err = optionalTime(r, "to"); err != nil {
		return err
	}
	rows, err := h.store.ListEvents(r.Context(), projectID(r), f, page.Limit, page.Cursor)
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(rows, page.Limit, func(e EventSummary) httpx.Cursor {
		return httpx.Cursor{At: e.ReceivedAt, ID: e.ID.String()}
	}))
	return nil
}

func (h *Handler) getEvent(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathUUID(r, "id", "event")
	if err != nil {
		return err
	}
	t, err := h.store.EventTimeline(r.Context(), projectID(r), id)
	if errors.Is(err, ErrNotFound) {
		return httpx.NotFound("event")
	}
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusOK, t)
	return nil
}

func (h *Handler) health(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathUUID(r, "id", "connection")
	if err != nil {
		return err
	}
	window, label, err := parseWindow(r)
	if err != nil {
		return err
	}
	hl, err := h.store.ConnectionHealth(r.Context(), projectID(r), id, window, label)
	if errors.Is(err, ErrNotFound) {
		return httpx.NotFound("connection")
	}
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusOK, hl)
	return nil
}

func (h *Handler) summary(w http.ResponseWriter, r *http.Request) error {
	from, to, err := parseRange(r)
	if err != nil {
		return err
	}
	s, err := h.store.Summary(r.Context(), projectID(r), from, to)
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusOK, s)
	return nil
}
