package connection

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"synapse/internal/platform/httpx"
	"synapse/internal/platform/secrets"
	"synapse/internal/project"
)

// store is what the handlers need; tests substitute a fake.
type store interface {
	Create(ctx context.Context, c Connection) (Connection, error)
	Get(ctx context.Context, projectID, id uuid.UUID) (Connection, error)
	List(ctx context.Context, projectID uuid.UUID, limit int, after *httpx.Cursor) ([]Connection, error)
	Update(ctx context.Context, c Connection) (Connection, error)
	Delete(ctx context.Context, projectID, id uuid.UUID) error
}

// Projects looks up a project's settings.
type Projects interface {
	GetProject(ctx context.Context, id uuid.UUID) (project.Project, error)
}

// Handler serves /v1/connections for the authenticated project.
type Handler struct {
	store  store
	sealer *secrets.Sealer
	auth   func(http.Handler) http.Handler

	projects      Projects // nil: no platform email
	platformEmail bool     // Synapse has a platform email account
}

// NewHandler takes the project-key middleware (project.Handler.RequireKey).
func NewHandler(s store, sealer *secrets.Sealer, auth func(http.Handler) http.Handler) *Handler {
	return &Handler{store: s, sealer: sealer, auth: auth}
}

// WithPlatformEmail lets email_out connections go without an API key of their
// own in projects allowed to use the platform email account. configured:
// Synapse has such an account.
func (h *Handler) WithPlatformEmail(projects Projects, configured bool) *Handler {
	h.projects, h.platformEmail = projects, configured
	return h
}

// checkPlatformEmail returns an error unless the project may send through the
// platform email account.
func (h *Handler) checkPlatformEmail(ctx context.Context, projectID uuid.UUID) error {
	if h.projects == nil || !h.platformEmail {
		return &FieldError{Field: "secret", Message: project.Project{}.PlatformEmailProblem(false)}
	}
	p, err := h.projects.GetProject(ctx, projectID)
	if err != nil {
		return err
	}
	if msg := p.PlatformEmailProblem(true); msg != "" {
		return &FieldError{Field: "secret", Message: msg}
	}
	return nil
}

const maxBody = 64 << 10

func (h *Handler) Register(mux httpx.Router) {
	handle := func(pattern string, fn httpx.HandlerFunc) { mux.Handle(pattern, h.auth(httpx.Handle(fn))) }
	handle("POST /v1/connections", h.create)
	handle("GET /v1/connections", h.list)
	handle("GET /v1/connections/{id}", h.get)
	handle("PATCH /v1/connections/{id}", h.patch)
	handle("DELETE /v1/connections/{id}", h.delete)
}

func projectID(r *http.Request) uuid.UUID {
	id, ok := project.ID(r.Context())
	if !ok {
		panic("connection: handler reached without project authentication")
	}
	return id
}

// apiError maps validation and store errors to API errors.
func apiError(err error) error {
	if fe, ok := errors.AsType[*FieldError](err); ok {
		return httpx.ValidationFailed(fe.Field, "%s", fe.Error())
	}
	switch {
	case errors.Is(err, ErrNotFound):
		return httpx.NotFound("connection")
	case errors.Is(err, ErrNameTaken):
		return httpx.Conflict("a connection with this name already exists")
	case errors.Is(err, ErrInUse):
		return httpx.Conflict("connection is the destination of a route; delete or change the route first")
	}
	return err
}

func validateName(name string) error {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > 100 {
		return &FieldError{Field: "name", Message: "must be 1–100 characters"}
	}
	return nil
}

// seal validates a secret for the kind and seals it to the connection id.
// A missing or null secret clears it (allowed only when the kind doesn't need
// one; for email_out, when the project may use the platform email account).
func (h *Handler) seal(ctx context.Context, projectID uuid.UUID, kind Kind, id uuid.UUID, raw json.RawMessage) ([]byte, error) {
	if len(raw) == 0 || string(raw) == "null" {
		if SecretRequired(kind) {
			return nil, &FieldError{Field: "secret", Message: "is required for " + string(kind)}
		}
		if kind == KindEmailOut {
			if err := h.checkPlatformEmail(ctx, projectID); err != nil {
				return nil, err
			}
		}
		return nil, nil
	}
	plain, err := ValidateSecret(kind, raw)
	if err != nil {
		return nil, err
	}
	return h.sealer.Seal(plain, id[:]), nil
}

// secretFits checks the connection's secret against its config as a whole
// (CheckSecretFits), so a config change can't leave an unusable secret.
func (h *Handler) secretFits(c Connection) error {
	if c.SealedSecret == nil {
		return nil
	}
	plain, err := h.sealer.Open(c.SealedSecret, c.ID[:])
	if err != nil {
		return err
	}
	return CheckSecretFits(c.Kind, c.Config, plain)
}

func (h *Handler) create(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		Name    string          `json:"name"`
		Kind    Kind            `json:"kind"`
		Config  json.RawMessage `json:"config"`
		Secret  json.RawMessage `json:"secret"`
		Enabled *bool           `json:"enabled"`
	}
	if err := httpx.DecodeJSON(w, r, &req, maxBody); err != nil {
		return err
	}
	if err := validateName(req.Name); err != nil {
		return apiError(err)
	}
	if !req.Kind.Valid() {
		return httpx.ValidationFailed("kind", "kind must be one of "+KindsList)
	}
	cfg, err := NormalizeConfig(req.Kind, req.Config)
	if err != nil {
		return apiError(err)
	}
	c := Connection{
		ID: uuid.Must(uuid.NewV7()), ProjectID: projectID(r), Name: strings.TrimSpace(req.Name),
		Kind: req.Kind, Config: cfg, Enabled: req.Enabled == nil || *req.Enabled,
	}
	if c.SealedSecret, err = h.seal(r.Context(), c.ProjectID, c.Kind, c.ID, req.Secret); err != nil {
		return apiError(err)
	}
	if err := h.secretFits(c); err != nil {
		return apiError(err)
	}
	c, err = h.store.Create(r.Context(), c)
	if err != nil {
		return apiError(err)
	}
	httpx.WriteJSON(w, http.StatusCreated, c)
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
	rows, err := h.store.List(r.Context(), projectID(r), page.Limit, page.Cursor)
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(rows, page.Limit, func(c Connection) httpx.Cursor {
		return httpx.Cursor{At: c.CreatedAt, ID: c.ID.String()}
	}))
	return nil
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathUUID(r, "id", "connection")
	if err != nil {
		return err
	}
	c, err := h.store.Get(r.Context(), projectID(r), id)
	if err != nil {
		return apiError(err)
	}
	httpx.WriteJSON(w, http.StatusOK, c)
	return nil
}

func (h *Handler) patch(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathUUID(r, "id", "connection")
	if err != nil {
		return err
	}
	var req struct {
		Name    httpx.Optional[string]          `json:"name"`
		Config  httpx.Optional[json.RawMessage] `json:"config"`
		Secret  httpx.Optional[json.RawMessage] `json:"secret"`
		Enabled httpx.Optional[bool]            `json:"enabled"`
	}
	if err := httpx.DecodeJSON(w, r, &req, maxBody); err != nil {
		return err
	}
	c, err := h.store.Get(r.Context(), projectID(r), id)
	if err != nil {
		return apiError(err)
	}
	if req.Name.Set {
		if err := validateName(req.Name.Value); req.Name.Null || err != nil {
			return apiError(&FieldError{Field: "name", Message: "must be 1–100 characters"})
		}
		c.Name = strings.TrimSpace(req.Name.Value)
	}
	if req.Config.Set {
		if c.Config, err = NormalizeConfig(c.Kind, req.Config.Value); err != nil {
			return apiError(err)
		}
	}
	if req.Secret.Set {
		if c.SealedSecret, err = h.seal(r.Context(), c.ProjectID, c.Kind, c.ID, req.Secret.Value); err != nil {
			return apiError(err)
		}
	}
	if req.Enabled.Set {
		if req.Enabled.Null {
			return httpx.ValidationFailed("enabled", "enabled must be true or false")
		}
		c.Enabled = req.Enabled.Value
	}
	if req.Config.Set || req.Secret.Set {
		if err := h.secretFits(c); err != nil {
			return apiError(err)
		}
	}
	c, err = h.store.Update(r.Context(), c)
	if err != nil {
		return apiError(err)
	}
	httpx.WriteJSON(w, http.StatusOK, c)
	return nil
}

func (h *Handler) delete(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathUUID(r, "id", "connection")
	if err != nil {
		return err
	}
	if err := h.store.Delete(r.Context(), projectID(r), id); err != nil {
		return apiError(err)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
