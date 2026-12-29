package audit

import (
	"net/http"
	"slices"

	"github.com/google/uuid"

	"synapse/internal/platform/httpx"
)

// Handler serves GET /v1/admin/audit: the whole log, for admins.
type Handler struct {
	store *Store
	admin func(http.Handler) http.Handler
}

// NewHandler takes the admin middleware (project.Handler.RequireAdmin).
func NewHandler(s *Store, admin func(http.Handler) http.Handler) *Handler {
	return &Handler{store: s, admin: admin}
}

func (h *Handler) Register(mux httpx.Router) {
	mux.Handle("GET /v1/admin/audit", h.admin(httpx.Handle(h.list)))
}

// ParseFilter reads ?project_id=, ?actor= and ?action=.
func ParseFilter(r *http.Request) (Filter, error) {
	q := r.URL.Query()
	f := Filter{Actor: q.Get("actor"), Action: q.Get("action")}
	if v := q.Get("project_id"); v != "" {
		id, err := uuid.Parse(v)
		if err != nil {
			return f, httpx.InvalidRequest("project_id must be a UUID")
		}
		f.ProjectID = &id
	}
	if f.Action != "" && !slices.Contains(Actions, f.Action) {
		return f, httpx.InvalidRequest("action %q is not a recorded action", f.Action)
	}
	return f, nil
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) error {
	page, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	if page.Cursor != nil {
		if _, err := uuid.Parse(page.Cursor.ID); err != nil {
			return httpx.InvalidRequest("cursor is invalid")
		}
	}
	f, err := ParseFilter(r)
	if err != nil {
		return err
	}
	rows, err := h.store.List(r.Context(), f, page.Limit, page.Cursor)
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(rows, page.Limit, func(e LogEntry) httpx.Cursor {
		return httpx.Cursor{At: e.At, ID: e.ID.String()}
	}))
	return nil
}
