package export

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"

	"synapse/internal/platform/httpx"
	"synapse/internal/project"
)

// presignExpiry is how long a download link works.
const presignExpiry = 15 * time.Minute

// Handler serves /v1/exports.
type Handler struct {
	repo    *Repo
	store   Storage
	maxRows int
	auth    func(http.Handler) http.Handler
}

// NewHandler takes the same MaxRows as the worker (0 = the default).
func NewHandler(repo *Repo, store Storage, maxRows int, auth func(http.Handler) http.Handler) *Handler {
	if maxRows <= 0 {
		maxRows = DefaultMaxRows
	}
	return &Handler{repo: repo, store: store, maxRows: maxRows, auth: auth}
}

func (h *Handler) Register(mux *http.ServeMux) {
	handle := func(pattern string, fn httpx.HandlerFunc) { mux.Handle(pattern, h.auth(httpx.Handle(fn))) }
	handle("POST /v1/exports", h.create)
	handle("GET /v1/exports", h.list)
	handle("GET /v1/exports/{id}", h.get)
	handle("GET /v1/exports/{id}/download", h.download)
}

func projectID(r *http.Request) uuid.UUID {
	id, ok := project.ID(r.Context())
	if !ok {
		panic("export: handler reached without project authentication")
	}
	return id
}

func (h *Handler) create(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		Format Format   `json:"format"`
		Query  Query    `json:"query"`
		Fields []string `json:"fields"`
	}
	if err := httpx.DecodeJSON(w, r, &req, 16<<10); err != nil {
		return err
	}
	if req.Fields == nil {
		req.Fields = []string{}
	}
	if err := validate(req.Format, req.Query, req.Fields); err != nil {
		fe := err.(*FieldError)
		return httpx.ValidationFailed(fe.Field, "%s", fe.Error())
	}
	pid := projectID(r)
	n, err := h.repo.count(r.Context(), pid, req.Query)
	if err != nil {
		return err
	}
	if n > h.maxRows {
		return httpx.ValidationFailed("query", "query: selects %d events; an export can hold at most %d, so narrow it with type, from or to", n, h.maxRows)
	}
	e, err := h.repo.create(r.Context(), Export{
		ID: uuid.Must(uuid.NewV7()), ProjectID: pid, Format: req.Format, Query: req.Query, Fields: req.Fields,
	})
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusAccepted, map[string]string{"export_id": e.ID.String(), "status": e.Status})
	return nil
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) error {
	page, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	if err := httpx.CursorUUID(page.Cursor); err != nil {
		return err
	}
	rows, err := h.repo.List(r.Context(), projectID(r), page.Limit, page.Cursor)
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(rows, page.Limit, func(e Export) httpx.Cursor {
		return httpx.Cursor{At: e.RequestedAt, ID: e.ID.String()}
	}))
	return nil
}

func (h *Handler) load(r *http.Request) (Export, error) {
	id, err := httpx.PathUUID(r, "id", "export")
	if err != nil {
		return Export{}, err
	}
	e, err := h.repo.Get(r.Context(), projectID(r), id)
	if errors.Is(err, ErrNotFound) {
		return Export{}, httpx.NotFound("export")
	}
	return e, err
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) error {
	e, err := h.load(r)
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusOK, e)
	return nil
}

// download serves the file: a redirect to a presigned URL (default), the URL
// as JSON (?mode=url), or the bytes through Synapse (?mode=stream) for clients
// that can't reach the object storage.
func (h *Handler) download(w http.ResponseWriter, r *http.Request) error {
	mode := r.URL.Query().Get("mode")
	if mode != "" && mode != "url" && mode != "stream" {
		return httpx.InvalidRequest("mode must be url or stream, or left out for a redirect")
	}
	e, err := h.load(r)
	if err != nil {
		return err
	}
	if e.Status != StatusSucceeded || e.Artifact == nil {
		return httpx.Conflict("the export is %s; only a succeeded export can be downloaded", e.Status)
	}
	filename := fmt.Sprintf("synapse-export-%s.%s", e.ID, e.Format.ext())

	if mode == "stream" {
		body, err := h.store.Open(r.Context(), e.Artifact.ObjectKey)
		if err != nil {
			slog.ErrorContext(r.Context(), "open artifact", "export_id", e.ID, "error", err)
			return httpx.Unavailable("object storage is unavailable")
		}
		defer body.Close()
		w.Header().Set("Content-Type", e.Artifact.ContentType)
		w.Header().Set("Content-Length", strconv.FormatInt(e.Artifact.SizeBytes, 10))
		w.Header().Set("Content-Disposition", `attachment; filename="`+filename+`"`)
		_, _ = io.Copy(w, body)
		return nil
	}

	u, err := h.store.PresignGet(r.Context(), e.Artifact.ObjectKey, presignExpiry, filename)
	if err != nil {
		slog.ErrorContext(r.Context(), "presign artifact", "export_id", e.ID, "error", err)
		return httpx.Unavailable("object storage is unavailable")
	}
	if mode == "url" {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"url": u.String(), "expires_at": time.Now().Add(presignExpiry).UTC(),
		})
		return nil
	}
	http.Redirect(w, r, u.String(), http.StatusFound)
	return nil
}
