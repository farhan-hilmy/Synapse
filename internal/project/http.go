package project

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"synapse/internal/audit"
	"synapse/internal/platform/httpx"
)

// store is what the handlers need from Store; tests substitute a fake.
type store interface {
	CreateProject(ctx context.Context, p Project, owner *uuid.UUID) (Project, error)
	GetProject(ctx context.Context, id uuid.UUID) (Project, error)
	UpdateProject(ctx context.Context, p Project) (Project, error)
	ListProjects(ctx context.Context, limit int, after *httpx.Cursor) ([]Project, error)
	CreateAPIKey(ctx context.Context, k APIKey, hash []byte) (APIKey, error)
	ListAPIKeys(ctx context.Context, projectID uuid.UUID) ([]APIKey, error)
	RevokeAPIKey(ctx context.Context, projectID, keyID uuid.UUID) error
	Authenticate(ctx context.Context, hash []byte) (APIKey, error)
}

// Handler serves the admin API and authenticates project requests.
type Handler struct {
	store      store
	adminHash  [32]byte
	trustProxy bool // the client's address comes from X-Forwarded-For (audit log)
}

func NewHandler(s store, adminToken string) *Handler {
	return &Handler{store: s, adminHash: sha256.Sum256([]byte(adminToken))}
}

// WithTrustProxyHeaders takes the client's address, recorded in the audit log,
// from X-Forwarded-For (Synapse is behind a reverse proxy).
func (h *Handler) WithTrustProxyHeaders(trust bool) *Handler {
	h.trustProxy = trust
	return h
}

const maxBody = 16 << 10

// Register mounts the admin API and GET /v1/project.
func (h *Handler) Register(mux httpx.Router) {
	admin := func(pattern string, fn httpx.HandlerFunc) {
		mux.Handle(pattern, h.RequireAdmin(httpx.Handle(fn)))
	}
	admin("POST /v1/admin/projects", h.createProject)
	admin("GET /v1/admin/projects", h.listProjects)
	admin("GET /v1/admin/projects/{id}", h.getProject)
	admin("PATCH /v1/admin/projects/{id}", h.updateProject)
	admin("POST /v1/admin/projects/{id}/api-keys", h.createAPIKey)
	admin("GET /v1/admin/projects/{id}/api-keys", h.listAPIKeys)
	admin("DELETE /v1/admin/projects/{id}/api-keys/{key_id}", h.revokeAPIKey)

	mux.Handle("GET /v1/project", h.RequireKey(httpx.Handle(h.currentProject)))
}

// ── authentication ──────────────────────────────────────────────────────────

type ctxKey struct{}

// ID returns the project of the authenticated request. Every project-scoped
// handler takes the project from here, never from the request body or path.
func ID(ctx context.Context) (uuid.UUID, bool) {
	id, ok := ctx.Value(ctxKey{}).(uuid.UUID)
	return id, ok
}

// WithID returns ctx carrying the project id (used by RequireKey and tests).
func WithID(ctx context.Context, id uuid.UUID) context.Context {
	return context.WithValue(ctx, ctxKey{}, id)
}

func bearer(r *http.Request) string {
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}

// RequireAdmin allows requests bearing SYNAPSE_ADMIN_TOKEN. Hashing both sides
// makes the comparison constant-time regardless of the token's length. The
// admin is the request's actor in the audit log.
func (h *Handler) RequireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := sha256.Sum256([]byte(bearer(r)))
		if subtle.ConstantTimeCompare(got[:], h.adminHash[:]) != 1 {
			httpx.WriteError(w, r, httpx.Unauthorized())
			return
		}
		next.ServeHTTP(w, r.WithContext(audit.WithActor(r.Context(), audit.Admin(httpx.ClientIP(r, h.trustProxy)))))
	})
}

// RequireKey allows requests bearing an active project API key and puts the
// key's project into the request context. The key, by its prefix, is the
// request's actor in the audit log.
func (h *Handler) RequireKey(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := bearer(r)
		if !looksLikeToken(token) {
			httpx.WriteError(w, r, httpx.Unauthorized())
			return
		}
		key, err := h.store.Authenticate(r.Context(), hashToken(token))
		if errors.Is(err, ErrNotFound) {
			httpx.WriteError(w, r, httpx.Unauthorized())
			return
		}
		if err != nil {
			httpx.WriteError(w, r, err)
			return
		}
		ctx := audit.WithActor(r.Context(), audit.APIKey(key.Prefix, httpx.ClientIP(r, h.trustProxy)))
		next.ServeHTTP(w, r.WithContext(WithID(ctx, key.ProjectID)))
	})
}

// ── handlers ────────────────────────────────────────────────────────────────

func pathID(r *http.Request, name, what string) (uuid.UUID, error) {
	id, err := uuid.Parse(r.PathValue(name))
	if err != nil {
		return uuid.Nil, httpx.NotFound(what) // a malformed id can't exist
	}
	return id, nil
}

func notFound(err error, what string) error {
	if errors.Is(err, ErrNotFound) {
		return httpx.NotFound(what)
	}
	return err
}

func (h *Handler) createProject(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		Slug        string     `json:"slug"`
		Name        string     `json:"name"`
		OwnerUserID *uuid.UUID `json:"owner_user_id"` // optional: the project's first owner
	}
	if err := httpx.DecodeJSON(w, r, &req, maxBody); err != nil {
		return err
	}
	if msg := validateSlug(req.Slug); msg != "" {
		return httpx.ValidationFailed("slug", "%s", msg)
	}
	if msg := validateName("name", req.Name); msg != "" {
		return httpx.ValidationFailed("name", "%s", msg)
	}
	p, err := h.store.CreateProject(r.Context(), Project{ID: uuid.Must(uuid.NewV7()), Slug: req.Slug, Name: strings.TrimSpace(req.Name)}, req.OwnerUserID)
	if errors.Is(err, ErrSlugTaken) {
		return httpx.Conflict("a project with slug %q already exists", req.Slug)
	}
	if errors.Is(err, ErrOwnerNotFound) {
		return httpx.ValidationFailed("owner_user_id", "owner_user_id must be an active user")
	}
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusCreated, p)
	return nil
}

func (h *Handler) listProjects(w http.ResponseWriter, r *http.Request) error {
	page, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	if page.Cursor != nil {
		if _, err := uuid.Parse(page.Cursor.ID); err != nil {
			return httpx.InvalidRequest("cursor is invalid")
		}
	}
	rows, err := h.store.ListProjects(r.Context(), page.Limit, page.Cursor)
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(rows, page.Limit, func(p Project) httpx.Cursor {
		return httpx.Cursor{At: p.CreatedAt, ID: p.ID.String()}
	}))
	return nil
}

func (h *Handler) getProject(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "id", "project")
	if err != nil {
		return err
	}
	p, err := h.store.GetProject(r.Context(), id)
	if err != nil {
		return notFound(err, "project")
	}
	httpx.WriteJSON(w, http.StatusOK, p)
	return nil
}

// updateProject changes a project's name, retention period or email
// settings; the slug is fixed. Only admins can reach it, so a project can't
// widen its own email permissions.
func (h *Handler) updateProject(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r, "id", "project")
	if err != nil {
		return err
	}
	var req struct {
		Name           httpx.Optional[string]   `json:"name"`
		RetentionDays  httpx.Optional[int]      `json:"retention_days"`
		PlatformEmail  httpx.Optional[bool]     `json:"platform_email"`
		AllowedSenders httpx.Optional[[]string] `json:"allowed_senders"`
	}
	if err := httpx.DecodeJSON(w, r, &req, maxBody); err != nil {
		return err
	}
	p, err := h.store.GetProject(r.Context(), id)
	if err != nil {
		return notFound(err, "project")
	}
	if req.Name.Set {
		if msg := validateName("name", req.Name.Value); req.Name.Null || msg != "" {
			return httpx.ValidationFailed("name", "name must be 1–200 characters")
		}
		p.Name = strings.TrimSpace(req.Name.Value)
	}
	if req.RetentionDays.Set {
		n := req.RetentionDays.Value
		if req.RetentionDays.Null || n < MinRetentionDays || n > MaxRetentionDays {
			return httpx.ValidationFailed("retention_days", "retention_days must be between %d and %d", MinRetentionDays, MaxRetentionDays)
		}
		p.RetentionDays = n
	}
	if req.PlatformEmail.Set {
		if req.PlatformEmail.Null {
			return httpx.ValidationFailed("platform_email", "platform_email must be true or false")
		}
		p.PlatformEmail = req.PlatformEmail.Value
	}
	if req.AllowedSenders.Set {
		senders, msg := normalizeSenders(req.AllowedSenders.Value) // null clears the list
		if msg != "" {
			return httpx.ValidationFailed("allowed_senders", "%s", msg)
		}
		p.AllowedSenders = senders
	}
	p, err = h.store.UpdateProject(r.Context(), p)
	if err != nil {
		return notFound(err, "project")
	}
	httpx.WriteJSON(w, http.StatusOK, p)
	return nil
}

// createdKey is the only response that ever contains the token.
type createdKey struct {
	APIKey
	Token string `json:"token"`
}

func (h *Handler) createAPIKey(w http.ResponseWriter, r *http.Request) error {
	projectID, err := pathID(r, "id", "project")
	if err != nil {
		return err
	}
	var req struct {
		Name string `json:"name"`
	}
	if err := httpx.DecodeJSON(w, r, &req, maxBody); err != nil {
		return err
	}
	k, token, hash, err := NewAPIKey(projectID, req.Name, nil)
	if err != nil {
		return httpx.ValidationFailed("name", "%s", err.Error())
	}
	if _, err := h.store.GetProject(r.Context(), projectID); err != nil {
		return notFound(err, "project")
	}
	k, err = h.store.CreateAPIKey(r.Context(), k, hash)
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusCreated, createdKey{APIKey: k, Token: token})
	return nil
}

func (h *Handler) listAPIKeys(w http.ResponseWriter, r *http.Request) error {
	projectID, err := pathID(r, "id", "project")
	if err != nil {
		return err
	}
	if _, err := h.store.GetProject(r.Context(), projectID); err != nil {
		return notFound(err, "project")
	}
	keys, err := h.store.ListAPIKeys(r.Context(), projectID)
	if err != nil {
		return err
	}
	if keys == nil {
		keys = []APIKey{}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string][]APIKey{"items": keys})
	return nil
}

func (h *Handler) revokeAPIKey(w http.ResponseWriter, r *http.Request) error {
	projectID, err := pathID(r, "id", "project")
	if err != nil {
		return err
	}
	keyID, err := pathID(r, "key_id", "api key")
	if err != nil {
		return err
	}
	if err := h.store.RevokeAPIKey(r.Context(), projectID, keyID); err != nil {
		return notFound(err, "api key")
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// currentProject lets a client check its key: GET /v1/project.
func (h *Handler) currentProject(w http.ResponseWriter, r *http.Request) error {
	id, _ := ID(r.Context())
	p, err := h.store.GetProject(r.Context(), id)
	if err != nil {
		return notFound(err, "project")
	}
	httpx.WriteJSON(w, http.StatusOK, p)
	return nil
}
