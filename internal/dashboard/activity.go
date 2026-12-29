package dashboard

import (
	"net/http"
	"net/url"

	"github.com/google/uuid"

	"synapse/internal/access"
	"synapse/internal/audit"
	"synapse/internal/platform/httpx"
)

const activityPerPage = 50

// activityRow is one audit entry as the page shows it.
type activityRow struct {
	audit.LogEntry
	Who     string // the actor: an email, a key's prefix, "Admin", …
	Project string // the project's name, on the all-projects page
}

// activityForm is the filter as sent.
type activityForm struct{ Actor, Action, Project string }

// projectActivity is a project's audit log, for its owners (and admins).
func (h *Handler) projectActivity(r *http.Request) (view, error) {
	if h.svc.Audit == nil {
		return view{}, errNotFound
	}
	p, acc, err := h.manage(r, access.ViewAuditLog)
	if err != nil {
		return view{}, err
	}
	v, err := h.activity(r, &p.ID, "/ui/projects/"+p.ID.String()+"/activity")
	if err != nil {
		return view{}, err
	}
	v.data["Title"], v.data["Project"], v.data["RoleLabel"] = "Activity · "+p.Name, p, acc.label()
	return v, nil
}

// allActivity is the whole log, for admins (the admin token and platform admins).
func (h *Handler) allActivity(r *http.Request) (view, error) {
	if h.svc.Audit == nil || !principalFrom(r.Context()).seesEverything() {
		return view{}, errNotFound
	}
	var projectID *uuid.UUID
	if v := r.URL.Query().Get("project"); v != "" {
		id, err := uuid.Parse(v)
		if err != nil {
			return view{}, errNotFound
		}
		projectID = &id
	}
	v, err := h.activity(r, projectID, "/ui/activity")
	if err != nil {
		return view{}, err
	}
	ps, err := h.visibleProjects(r)
	if err != nil {
		return view{}, err
	}
	names := map[uuid.UUID]string{}
	for _, p := range ps {
		names[p.ID] = p.Name
	}
	rows := v.data["Entries"].([]activityRow)
	for i := range rows {
		if id := rows[i].ProjectID; id != nil {
			rows[i].Project = names[*id]
			if rows[i].Project == "" {
				rows[i].Project = id.String()
			}
		}
	}
	v.data["Title"], v.data["AllProjects"], v.data["Projects"] = "Activity", true, ps
	return v, nil
}

// activity reads one page of the log. A bad filter is shown on the page.
func (h *Handler) activity(r *http.Request, projectID *uuid.UUID, base string) (view, error) {
	q := r.URL.Query()
	form := activityForm{Actor: q.Get("actor"), Action: q.Get("action"), Project: q.Get("project")}
	data := map[string]any{"Form": form, "Actions": audit.Actions, "Base": base, "Entries": []activityRow{}}
	v := view{name: "activity", data: data}
	f, err := audit.ParseFilter(r)
	if err != nil {
		data["FilterError"] = "Choose an action from the list."
		return v, nil
	}
	f.ProjectID = projectID
	var after *httpx.Cursor
	if q.Get("cursor") != "" {
		page, err := httpx.ParsePage(r)
		if err != nil || httpx.CursorUUID(page.Cursor) != nil {
			data["FilterError"] = "That page link is no longer valid."
			return v, nil
		}
		after = page.Cursor
	}
	entries, err := h.svc.Audit.List(r.Context(), f, activityPerPage, after)
	if err != nil {
		return view{}, err
	}
	if len(entries) > activityPerPage {
		entries = entries[:activityPerPage]
		last := entries[len(entries)-1]
		next := url.Values{}
		for k, val := range map[string]string{"actor": form.Actor, "action": form.Action, "project": form.Project} {
			if val != "" {
				next.Set(k, val)
			}
		}
		next.Set("cursor", httpx.Cursor{At: last.At, ID: last.ID.String()}.Encode())
		data["NextURL"] = base + "?" + next.Encode()
	}
	rows := make([]activityRow, len(entries))
	for i, e := range entries {
		rows[i] = activityRow{LogEntry: e, Who: who(e.Actor)}
	}
	data["Entries"] = rows
	return v, nil
}

func who(a audit.Actor) string {
	switch a.Kind {
	case audit.KindAdmin:
		return "Admin"
	case audit.KindAPIKey:
		return "API key " + a.Label + "…"
	case audit.KindAnonymous:
		return "Not signed in"
	case audit.KindSystem:
		return "Synapse"
	}
	return a.Label
}
