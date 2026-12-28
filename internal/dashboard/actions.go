package dashboard

import (
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/google/uuid"

	"synapse/internal/access"
	"synapse/internal/delivery"
	"synapse/internal/export"
	"synapse/internal/project"
)

// projectAccess is what the signed-in person may do in one project.
type projectAccess struct {
	admin bool        // the admin token or a platform admin: everything
	role  access.Role // a member's role
}

func (a projectAccess) can(act access.Action) bool { return a.admin || access.Can(a.role, act) }

// label is shown in the header next to who is signed in.
func (a projectAccess) label() string {
	if a.admin {
		return "admin"
	}
	return string(a.role)
}

const maxProjectsListed = 200

type visibleProject struct {
	project.Project
	Role access.Role // "" for admins
}

// visibleProjects is every project for admins, and a user's own projects, with their role, otherwise.
func (h *Handler) visibleProjects(r *http.Request) ([]visibleProject, error) {
	p := principalFrom(r.Context())
	if p.seesEverything() {
		ps, err := h.svc.Projects.ListProjects(r.Context(), maxProjectsListed, nil)
		if len(ps) > maxProjectsListed {
			ps = ps[:maxProjectsListed]
		}
		out := make([]visibleProject, len(ps))
		for i, pr := range ps {
			out[i] = visibleProject{Project: pr}
		}
		return out, err
	}
	roles, err := h.svc.Users.UserProjects(r.Context(), p.user.UserID)
	if err != nil {
		return nil, err
	}
	out := make([]visibleProject, 0, len(roles))
	for _, role := range roles {
		pr, err := h.svc.Projects.GetProject(r.Context(), role.ProjectID)
		if errors.Is(err, project.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, visibleProject{Project: pr, Role: role.Role})
	}
	return out, nil
}

// accessTo is what the signed-in person may do in the project; ok is false
// when they aren't a member.
func (h *Handler) accessTo(r *http.Request, projectID uuid.UUID) (acc projectAccess, ok bool, err error) {
	p := principalFrom(r.Context())
	if p.seesEverything() {
		return projectAccess{admin: true}, true, nil
	}
	roles, err := h.svc.Users.UserProjects(r.Context(), p.user.UserID)
	if err != nil {
		return projectAccess{}, false, err
	}
	for _, role := range roles {
		if role.ProjectID == projectID {
			return projectAccess{role: role.Role}, true, nil
		}
	}
	return projectAccess{}, false, nil
}

// loadProject reads the {pid} project and what the signed-in person may do in
// it. A project they aren't a member of is "not found", so its existence
// isn't revealed.
func (h *Handler) loadProject(r *http.Request) (project.Project, projectAccess, error) {
	id, err := uuid.Parse(r.PathValue("pid"))
	if err != nil {
		return project.Project{}, projectAccess{}, errNotFound
	}
	acc, ok, err := h.accessTo(r, id)
	if err != nil {
		return project.Project{}, projectAccess{}, err
	}
	if !ok {
		return project.Project{}, projectAccess{}, errNotFound
	}
	p, err := h.svc.Projects.GetProject(r.Context(), id)
	if errors.Is(err, project.ErrNotFound) {
		return project.Project{}, projectAccess{}, errNotFound
	}
	return p, acc, err
}

// csrf parses the form and checks the session's CSRF token.
func (h *Handler) csrf(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !parseForm(w, r) {
			return
		}
		if !principalFrom(r.Context()).csrfOK(r) {
			http.Error(w, "This form has expired; reload the page and try again.", http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

func forbidden(w http.ResponseWriter, acc projectAccess) {
	http.Error(w, "Your role in this project ("+acc.label()+") doesn't allow this.", http.StatusForbidden)
}

// notices are the messages a redirect after an action may show, by code.
// Only these fixed texts are shown: nothing from the URL reaches the page.
var notices = map[string]string{
	"retried":          "The delivery will be tried again now.",
	"not-dead":         "Only a dead delivery can be retried; this one isn't.",
	"no-destination":   "This delivery's destination was deleted, so it can't be retried.",
	"export-requested": "Export requested. It appears below when it's built.",
	"role-changed":     "Role changed.",
	"member-removed":   "Member removed.",
	"invited":          "Invitation sent. It works for 7 days.",
	"invite-cancelled": "Invitation cancelled.",
	"left":             "You left the project.",
	"last-owner":       "You are this project's last owner: make someone else an owner before you leave.",
	"joined":           "Welcome! You joined this project.",
	"key-revoked":      "Key revoked. Requests with it are refused from now on.",
}

// retry gives a dead delivery a fresh attempt budget (editors and owners).
func (h *Handler) retry(w http.ResponseWriter, r *http.Request) {
	p, acc, err := h.loadProject(r)
	if err != nil {
		h.renderError(w, r, err)
		return
	}
	if !acc.can(access.RetryDelivery) {
		forbidden(w, acc)
		return
	}
	eventID, err1 := uuid.Parse(r.PathValue("eid"))
	id, err2 := uuid.Parse(r.PathValue("id"))
	if err1 != nil || err2 != nil {
		h.renderError(w, r, errNotFound)
		return
	}
	notice := "retried"
	switch err := h.svc.Deliveries.Retry(r.Context(), p.ID, id); {
	case errors.Is(err, delivery.ErrNotFound):
		h.renderError(w, r, errNotFound)
		return
	case errors.Is(err, delivery.ErrNotDead):
		notice = "not-dead"
	case errors.Is(err, delivery.ErrNoEndpoint):
		notice = "no-destination"
	case err != nil:
		h.renderError(w, r, err)
		return
	}
	http.Redirect(w, r, "/ui/projects/"+p.ID.String()+"/events/"+eventID.String()+"?notice="+notice, http.StatusSeeOther)
}

// exportForm is the dashboard's export request: a format, an optional type
// and status, and for CSV, comma-separated field paths.
type exportForm struct {
	Format, Type, Status, Fields string
}

// requestExport queues an export (editors and owners). A bad request shows
// the project page again with the problem.
func (h *Handler) requestExport(w http.ResponseWriter, r *http.Request) {
	p, acc, err := h.loadProject(r)
	if err != nil {
		h.renderError(w, r, err)
		return
	}
	if !acc.can(access.RequestExport) {
		forbidden(w, acc)
		return
	}
	f := exportForm{Format: r.PostForm.Get("format"), Type: strings.TrimSpace(r.PostForm.Get("type")),
		Status: r.PostForm.Get("status"), Fields: r.PostForm.Get("fields")}
	var fields []string
	if f.Format == string(export.FormatCSV) {
		for s := range strings.SplitSeq(f.Fields, ",") {
			if s = strings.TrimSpace(s); s != "" {
				fields = append(fields, s)
			}
		}
	}
	_, err = h.svc.Exports.Request(r.Context(), p.ID, export.Format(f.Format),
		export.Query{Type: f.Type, Status: f.Status}, fields, h.exportMaxRows)
	var fe *export.FieldError
	if errors.As(err, &fe) {
		// The project page, with the form as it was sent and the problem.
		r.URL.RawQuery = url.Values{}.Encode()
		v, perr := h.project(r)
		if perr != nil {
			h.renderError(w, r, perr)
			return
		}
		v.status, v.data["ExportForm"], v.data["ExportError"] = http.StatusUnprocessableEntity, f, fe.Error()
		h.page(func(*http.Request) (view, error) { return v, nil }).ServeHTTP(w, r)
		return
	}
	if err != nil {
		h.renderError(w, r, err)
		return
	}
	http.Redirect(w, r, "/ui/projects/"+p.ID.String()+"?notice=export-requested#exports", http.StatusSeeOther)
}
