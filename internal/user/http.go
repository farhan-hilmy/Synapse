package user

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"

	"synapse/internal/access"
	"synapse/internal/platform/httpx"
)

// store is what the handlers need; tests substitute a fake.
type store interface {
	CreateUser(ctx context.Context, u User) (User, error)
	GetUser(ctx context.Context, id uuid.UUID) (User, error)
	UpdateUser(ctx context.Context, u User) (User, error)
	ListUsers(ctx context.Context, limit int, after *httpx.Cursor, email string) ([]User, error)
	UserProjects(ctx context.Context, userID uuid.UUID) ([]ProjectRole, error)
	ListMembers(ctx context.Context, projectID uuid.UUID) ([]Member, error)
	SetMember(ctx context.Context, projectID, userID uuid.UUID, role access.Role) (Member, bool, error)
	RemoveMember(ctx context.Context, projectID, userID uuid.UUID) error
}

// Handler serves the admin API for users and project members.
type Handler struct {
	store store
	admin func(http.Handler) http.Handler
	now   func() time.Time
}

// NewHandler takes the admin middleware (project.Handler.RequireAdmin).
func NewHandler(s store, admin func(http.Handler) http.Handler) *Handler {
	return &Handler{store: s, admin: admin, now: time.Now}
}

const maxBody = 16 << 10

func (h *Handler) Register(mux httpx.Router) {
	handle := func(pattern string, fn httpx.HandlerFunc) { mux.Handle(pattern, h.admin(httpx.Handle(fn))) }
	handle("POST /v1/admin/users", h.createUser)
	handle("GET /v1/admin/users", h.listUsers)
	handle("GET /v1/admin/users/{id}", h.getUser)
	handle("PATCH /v1/admin/users/{id}", h.updateUser)
	handle("GET /v1/admin/projects/{id}/members", h.listMembers)
	handle("PUT /v1/admin/projects/{id}/members/{user_id}", h.setMember)
	handle("DELETE /v1/admin/projects/{id}/members/{user_id}", h.removeMember)
}

func apiError(err error) error {
	switch {
	case errors.Is(err, ErrNotFound):
		return httpx.NotFound("user")
	case errors.Is(err, ErrProjectNotFound):
		return httpx.NotFound("project")
	case errors.Is(err, ErrEmailTaken):
		return httpx.Conflict("a user with this email already exists")
	case errors.Is(err, ErrLastOwner):
		return httpx.Conflict("%s: make someone else an owner first", ErrLastOwner)
	}
	return err
}

// userWithProjects is a user and the projects they belong to.
type userWithProjects struct {
	User
	Projects []ProjectRole `json:"projects"`
}

func (h *Handler) createUser(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		Email         string `json:"email"`
		Name          string `json:"name"`
		PlatformAdmin bool   `json:"platform_admin"`
	}
	if err := httpx.DecodeJSON(w, r, &req, maxBody); err != nil {
		return err
	}
	addr, ok := NormalizeEmail(req.Email)
	if !ok {
		return httpx.ValidationFailed("email", "email must be an email address such as ana@example.com")
	}
	name, ok := validName(req.Name)
	if !ok {
		return httpx.ValidationFailed("name", "name must be one line of at most %d characters", maxNameLen)
	}
	u, err := h.store.CreateUser(r.Context(), User{ID: uuid.Must(uuid.NewV7()), Email: addr, Name: name, PlatformAdmin: req.PlatformAdmin})
	if err != nil {
		return apiError(err)
	}
	httpx.WriteJSON(w, http.StatusCreated, userWithProjects{User: u, Projects: []ProjectRole{}})
	return nil
}

func (h *Handler) listUsers(w http.ResponseWriter, r *http.Request) error {
	page, err := httpx.ParsePage(r)
	if err != nil {
		return err
	}
	if err := httpx.CursorUUID(page.Cursor); err != nil {
		return err
	}
	filter := ""
	if q := r.URL.Query().Get("email"); q != "" {
		var ok bool
		if filter, ok = NormalizeEmail(q); !ok {
			return httpx.InvalidRequest("email must be an email address")
		}
	}
	rows, err := h.store.ListUsers(r.Context(), page.Limit, page.Cursor, filter)
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(rows, page.Limit, func(u User) httpx.Cursor {
		return httpx.Cursor{At: u.CreatedAt, ID: u.ID.String()}
	}))
	return nil
}

func (h *Handler) getUser(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathUUID(r, "id", "user")
	if err != nil {
		return err
	}
	u, err := h.store.GetUser(r.Context(), id)
	if err != nil {
		return apiError(err)
	}
	return h.writeUser(w, r, http.StatusOK, u)
}

func (h *Handler) writeUser(w http.ResponseWriter, r *http.Request, status int, u User) error {
	projects, err := h.store.UserProjects(r.Context(), u.ID)
	if err != nil {
		return err
	}
	if projects == nil {
		projects = []ProjectRole{}
	}
	httpx.WriteJSON(w, status, userWithProjects{User: u, Projects: projects})
	return nil
}

// updateUser changes a user's name, platform admin flag, or disables them.
// The email can't change: it's how the person logs in.
func (h *Handler) updateUser(w http.ResponseWriter, r *http.Request) error {
	id, err := httpx.PathUUID(r, "id", "user")
	if err != nil {
		return err
	}
	var req struct {
		Name          httpx.Optional[string] `json:"name"`
		PlatformAdmin httpx.Optional[bool]   `json:"platform_admin"`
		Disabled      httpx.Optional[bool]   `json:"disabled"`
	}
	if err := httpx.DecodeJSON(w, r, &req, maxBody); err != nil {
		return err
	}
	u, err := h.store.GetUser(r.Context(), id)
	if err != nil {
		return apiError(err)
	}
	if req.Name.Set {
		name, ok := validName(req.Name.Value)
		if !ok {
			return httpx.ValidationFailed("name", "name must be one line of at most %d characters", maxNameLen)
		}
		u.Name = name // null clears it
	}
	if req.PlatformAdmin.Set {
		if req.PlatformAdmin.Null {
			return httpx.ValidationFailed("platform_admin", "platform_admin must be true or false")
		}
		u.PlatformAdmin = req.PlatformAdmin.Value
	}
	if req.Disabled.Set {
		if req.Disabled.Null {
			return httpx.ValidationFailed("disabled", "disabled must be true or false")
		}
		switch {
		case req.Disabled.Value && u.DisabledAt == nil:
			now := h.now().UTC()
			u.DisabledAt = &now
		case !req.Disabled.Value:
			u.DisabledAt = nil
		}
	}
	u, err = h.store.UpdateUser(r.Context(), u)
	if err != nil {
		return apiError(err)
	}
	return h.writeUser(w, r, http.StatusOK, u)
}

func (h *Handler) listMembers(w http.ResponseWriter, r *http.Request) error {
	projectID, err := httpx.PathUUID(r, "id", "project")
	if err != nil {
		return err
	}
	members, err := h.store.ListMembers(r.Context(), projectID)
	if err != nil {
		return apiError(err)
	}
	if members == nil {
		members = []Member{}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string][]Member{"items": members})
	return nil
}

// setMember adds a user to a project or changes their role: 201 when added, 200 when changed.
func (h *Handler) setMember(w http.ResponseWriter, r *http.Request) error {
	projectID, err := httpx.PathUUID(r, "id", "project")
	if err != nil {
		return err
	}
	userID, err := httpx.PathUUID(r, "user_id", "user")
	if err != nil {
		return err
	}
	var req struct {
		Role access.Role `json:"role"`
	}
	if err := httpx.DecodeJSON(w, r, &req, maxBody); err != nil {
		return err
	}
	if !req.Role.Valid() {
		return httpx.ValidationFailed("role", "role must be owner, editor or viewer")
	}
	m, created, err := h.store.SetMember(r.Context(), projectID, userID, req.Role)
	if err != nil {
		return apiError(err)
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	httpx.WriteJSON(w, status, m)
	return nil
}

func (h *Handler) removeMember(w http.ResponseWriter, r *http.Request) error {
	projectID, err := httpx.PathUUID(r, "id", "project")
	if err != nil {
		return err
	}
	userID, err := httpx.PathUUID(r, "user_id", "user")
	if err != nil {
		return err
	}
	if err := h.store.RemoveMember(r.Context(), projectID, userID); err != nil {
		if errors.Is(err, ErrNotFound) {
			return httpx.NotFound("member")
		}
		return apiError(err)
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
