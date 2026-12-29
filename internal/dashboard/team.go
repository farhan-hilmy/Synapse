package dashboard

import (
	"errors"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"synapse/internal/access"
	"synapse/internal/login"
	"synapse/internal/project"
	"synapse/internal/user"
)

// Members, invitations and API keys: owners (and admins) only. Everyone else
// gets "not found", as for a project they can't see.

// manage loads the {pid} project when the signed-in person may do act in it.
func (h *Handler) manage(r *http.Request, act access.Action) (project.Project, projectAccess, error) {
	p, acc, err := h.loadProject(r)
	if err != nil {
		return p, acc, err
	}
	if !acc.can(act) {
		return project.Project{}, projectAccess{}, errNotFound
	}
	return p, acc, nil
}

// show renders a prepared view through page (header, CSRF token, notice).
func (h *Handler) show(w http.ResponseWriter, r *http.Request, v view) {
	h.page(func(*http.Request) (view, error) { return v, nil }).ServeHTTP(w, r)
}

// selfID is the signed-in user's ID; uuid.Nil for the admin token.
func selfID(p principal) uuid.UUID {
	if p.user == nil {
		return uuid.Nil
	}
	return p.user.UserID
}

var roles = []access.Role{access.Owner, access.Editor, access.Viewer}

type inviteForm struct{ Email, Role string }

// ── members ─────────────────────────────────────────────────────────────────

func (h *Handler) members(r *http.Request) (view, error) {
	p, acc, err := h.manage(r, access.ManageMembers)
	if err != nil {
		return view{}, err
	}
	return h.membersView(r, p, acc)
}

func (h *Handler) membersView(r *http.Request, p project.Project, acc projectAccess) (view, error) {
	ms, err := h.svc.Users.ListMembers(r.Context(), p.ID)
	if err != nil {
		return view{}, err
	}
	data := map[string]any{"Title": "Members · " + p.Name, "Project": p, "Members": ms, "Roles": roles,
		"Self": selfID(principalFrom(r.Context())), "RoleLabel": acc.label(),
		"CanInvite": h.sessions.login != nil, "InviteForm": inviteForm{Role: string(access.Viewer)}}
	if h.sessions.login != nil {
		inv, err := h.sessions.login.Invitations(r.Context(), p.ID)
		if err != nil {
			return view{}, err
		}
		data["Invitations"] = inv
	}
	return view{name: "members", data: data}, nil
}

// membersError shows the members page again with a problem.
func (h *Handler) membersError(w http.ResponseWriter, r *http.Request, p project.Project, acc projectAccess, status int, msg string, form *inviteForm) {
	v, err := h.membersView(r, p, acc)
	if err != nil {
		h.renderError(w, r, err)
		return
	}
	v.status, v.data["Error"] = status, msg
	if form != nil {
		v.data["InviteForm"] = *form
	}
	h.show(w, r, v)
}

func (h *Handler) membersURL(p project.Project, notice string) string {
	return "/ui/projects/" + p.ID.String() + "/members?notice=" + notice
}

// setRole changes a member's role. Only existing members: adding people goes
// through an invitation.
func (h *Handler) setRole(w http.ResponseWriter, r *http.Request) {
	p, acc, err := h.manage(r, access.ManageMembers)
	if err != nil {
		h.renderError(w, r, err)
		return
	}
	uid, err := uuid.Parse(r.PathValue("uid"))
	if err != nil {
		h.renderError(w, r, errNotFound)
		return
	}
	role := access.Role(r.PostForm.Get("role"))
	if !role.Valid() {
		h.membersError(w, r, p, acc, http.StatusUnprocessableEntity, "Choose owner, editor or viewer.", nil)
		return
	}
	if ok, err := h.isMember(r, p.ID, uid); err != nil || !ok {
		h.renderError(w, r, cmpErr(err, errNotFound))
		return
	}
	_, _, err = h.svc.Users.SetMember(r.Context(), p.ID, uid, role)
	switch {
	case errors.Is(err, user.ErrLastOwner):
		h.membersError(w, r, p, acc, http.StatusConflict, "A project must keep at least one owner: make someone else an owner first.", nil)
		return
	case err != nil:
		h.renderError(w, r, err)
		return
	}
	http.Redirect(w, r, h.membersURL(p, "role-changed"), http.StatusSeeOther)
}

// cmpErr is err, or fallback when err is nil.
func cmpErr(err, fallback error) error {
	if err != nil {
		return err
	}
	return fallback
}

func (h *Handler) isMember(r *http.Request, projectID, userID uuid.UUID) (bool, error) {
	ms, err := h.svc.Users.ListMembers(r.Context(), projectID)
	if err != nil {
		return false, err
	}
	for _, m := range ms {
		if m.UserID == userID {
			return true, nil
		}
	}
	return false, nil
}

func (h *Handler) removeMember(w http.ResponseWriter, r *http.Request) {
	p, acc, err := h.manage(r, access.ManageMembers)
	if err != nil {
		h.renderError(w, r, err)
		return
	}
	uid, err := uuid.Parse(r.PathValue("uid"))
	if err != nil {
		h.renderError(w, r, errNotFound)
		return
	}
	switch err := h.svc.Users.RemoveMember(r.Context(), p.ID, uid); {
	case errors.Is(err, user.ErrNotFound), errors.Is(err, user.ErrProjectNotFound):
		h.renderError(w, r, errNotFound)
		return
	case errors.Is(err, user.ErrLastOwner):
		h.membersError(w, r, p, acc, http.StatusConflict, "A project must keep at least one owner: make someone else an owner first.", nil)
		return
	case err != nil:
		h.renderError(w, r, err)
		return
	}
	if uid == selfID(principalFrom(r.Context())) && !acc.admin {
		http.Redirect(w, r, "/ui/projects?notice=left", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, h.membersURL(p, "member-removed"), http.StatusSeeOther)
}

// leave takes the signed-in user out of the project.
func (h *Handler) leave(w http.ResponseWriter, r *http.Request) {
	pr := principalFrom(r.Context())
	if pr.user == nil {
		h.renderError(w, r, errNotFound)
		return
	}
	p, _, err := h.loadProject(r)
	if err != nil {
		h.renderError(w, r, err)
		return
	}
	switch err := h.svc.Users.RemoveMember(r.Context(), p.ID, pr.user.UserID); {
	case errors.Is(err, user.ErrNotFound), errors.Is(err, user.ErrProjectNotFound):
		h.renderError(w, r, errNotFound)
		return
	case errors.Is(err, user.ErrLastOwner):
		http.Redirect(w, r, "/ui/projects/"+p.ID.String()+"?notice=last-owner", http.StatusSeeOther)
		return
	case err != nil:
		h.renderError(w, r, err)
		return
	}
	http.Redirect(w, r, "/ui/projects?notice=left", http.StatusSeeOther)
}

// ── invitations ─────────────────────────────────────────────────────────────

func (h *Handler) invite(w http.ResponseWriter, r *http.Request) {
	if h.sessions.login == nil {
		h.renderError(w, r, errNotFound)
		return
	}
	p, acc, err := h.manage(r, access.ManageMembers)
	if err != nil {
		h.renderError(w, r, err)
		return
	}
	f := inviteForm{Email: strings.TrimSpace(r.PostForm.Get("email")), Role: r.PostForm.Get("role")}
	req := login.InviteRequest{ProjectID: p.ID, ProjectName: p.Name, Email: f.Email, Role: access.Role(f.Role)}
	if u := principalFrom(r.Context()).user; u != nil {
		id := u.UserID
		req.InvitedBy, req.InviterName = &id, u.Email
		if u.Name != "" {
			req.InviterName = u.Name
		}
	}
	_, err = h.sessions.login.Invite(r.Context(), req)
	status := 0
	switch {
	case errors.Is(err, login.ErrBadEmail):
		status, err = http.StatusUnprocessableEntity, errors.New("Enter an email address, such as ana@example.com.")
	case errors.Is(err, login.ErrBadRole):
		status, err = http.StatusUnprocessableEntity, errors.New("Choose owner, editor or viewer.")
	case errors.Is(err, login.ErrAlreadyMember):
		status, err = http.StatusConflict, errors.New("That person is already a member; change their role in the list instead.")
	case errors.Is(err, login.ErrUserDisabled):
		status, err = http.StatusConflict, errors.New("That person's account is disabled; an admin must turn it back on first.")
	case errors.Is(err, login.ErrTooManyInvite):
		status, err = http.StatusTooManyRequests, errors.New("Too many invitations from this project in the last hour; try again later.")
	case err != nil:
		h.renderError(w, r, err)
		return
	}
	if status != 0 {
		h.membersError(w, r, p, acc, status, err.Error(), &f)
		return
	}
	http.Redirect(w, r, h.membersURL(p, "invited"), http.StatusSeeOther)
}

func (h *Handler) cancelInvite(w http.ResponseWriter, r *http.Request) {
	if h.sessions.login == nil {
		h.renderError(w, r, errNotFound)
		return
	}
	p, _, err := h.manage(r, access.ManageMembers)
	if err != nil {
		h.renderError(w, r, err)
		return
	}
	id, err := uuid.Parse(r.PathValue("iid"))
	if err != nil {
		h.renderError(w, r, errNotFound)
		return
	}
	switch err := h.sessions.login.CancelInvite(r.Context(), p.ID, id); {
	case errors.Is(err, login.ErrNoInvite):
		h.renderError(w, r, errNotFound)
		return
	case err != nil:
		h.renderError(w, r, err)
		return
	}
	http.Redirect(w, r, h.membersURL(p, "invite-cancelled"), http.StatusSeeOther)
}

// invitePage is where an invitation's link lands. Like the sign-in link, it
// only shows a button: accepting happens on POST, so a mail scanner opening
// the link doesn't use it up.
func (h *Handler) invitePage(w http.ResponseWriter, r *http.Request) {
	if h.sessions.login == nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	token := r.URL.Query().Get("token")
	d, err := h.sessions.login.LookupInvite(r.Context(), token)
	if errors.Is(err, login.ErrInvalidInvite) {
		h.inviteError(w, r)
		return
	}
	if err != nil {
		h.renderError(w, r, err)
		return
	}
	h.render(w, r, view{name: "invite", data: map[string]any{"Title": "Join " + d.ProjectName, "Invite": d, "Token": token}})
}

func (h *Handler) inviteError(w http.ResponseWriter, r *http.Request) {
	h.render(w, r, view{name: "invite", status: http.StatusBadRequest, data: map[string]any{"Title": "Invitation",
		"Error": "This invitation has expired, was cancelled, or was already used. Ask the project's owner for a new one."}})
}

func (h *Handler) acceptInvite(w http.ResponseWriter, r *http.Request) {
	if h.sessions.login == nil {
		http.NotFound(w, r)
		return
	}
	if !parseForm(w, r) {
		return
	}
	r = h.anonymous(r)
	token, projectID, err := h.sessions.login.AcceptInvite(r.Context(), r.PostForm.Get("token"))
	if errors.Is(err, login.ErrInvalidInvite) {
		h.inviteError(w, r)
		return
	}
	if err != nil {
		h.renderError(w, r, err)
		return
	}
	h.sessions.issueUser(w, r, token)
	http.Redirect(w, r, "/ui/projects/"+projectID.String()+"?notice=joined", http.StatusSeeOther)
}

// ── API keys ────────────────────────────────────────────────────────────────

type keyRow struct {
	project.APIKey
	Creator string // the creator's email; "Admin" for keys made with the admin token
}

func (h *Handler) keys(r *http.Request) (view, error) {
	p, acc, err := h.manage(r, access.ManageAPIKeys)
	if err != nil {
		return view{}, err
	}
	return h.keysView(r, p, acc)
}

func (h *Handler) keysView(r *http.Request, p project.Project, acc projectAccess) (view, error) {
	ks, err := h.svc.Projects.ListAPIKeys(r.Context(), p.ID)
	if err != nil {
		return view{}, err
	}
	emails := map[uuid.UUID]string{}
	rows := make([]keyRow, len(ks))
	for i, k := range ks {
		rows[i] = keyRow{APIKey: k, Creator: "Admin"}
		if k.CreatedBy == nil {
			continue
		}
		e, ok := emails[*k.CreatedBy]
		if !ok {
			u, err := h.svc.Users.GetUser(r.Context(), *k.CreatedBy)
			switch {
			case errors.Is(err, user.ErrNotFound):
				e = "a deleted user"
			case err != nil:
				return view{}, err
			default:
				e = u.Email
			}
			emails[*k.CreatedBy] = e
		}
		rows[i].Creator = e
	}
	return view{name: "keys", data: map[string]any{"Title": "API keys · " + p.Name, "Project": p, "Keys": rows,
		"RoleLabel": acc.label()}}, nil
}

// createKey makes a key and shows its token, once.
func (h *Handler) createKey(w http.ResponseWriter, r *http.Request) {
	p, acc, err := h.manage(r, access.ManageAPIKeys)
	if err != nil {
		h.renderError(w, r, err)
		return
	}
	var by *uuid.UUID
	if u := principalFrom(r.Context()).user; u != nil {
		id := u.UserID
		by = &id
	}
	name := r.PostForm.Get("name")
	k, token, hash, kerr := project.NewAPIKey(p.ID, name, by)
	if kerr == nil {
		_, err = h.svc.Projects.CreateAPIKey(r.Context(), k, hash)
		if err != nil {
			h.renderError(w, r, err)
			return
		}
	}
	v, err := h.keysView(r, p, acc)
	if err != nil {
		h.renderError(w, r, err)
		return
	}
	if kerr != nil {
		v.status, v.data["Error"], v.data["Name"] = http.StatusUnprocessableEntity, "Name: "+kerr.Error()+".", name
	} else {
		v.data["NewKey"], v.data["NewToken"] = k, token
	}
	h.show(w, r, v)
}

// findKey reads the {kid} key of the project.
func (h *Handler) findKey(r *http.Request, projectID uuid.UUID) (project.APIKey, error) {
	id, err := uuid.Parse(r.PathValue("kid"))
	if err != nil {
		return project.APIKey{}, errNotFound
	}
	ks, err := h.svc.Projects.ListAPIKeys(r.Context(), projectID)
	if err != nil {
		return project.APIKey{}, err
	}
	for _, k := range ks {
		if k.ID == id {
			return k, nil
		}
	}
	return project.APIKey{}, errNotFound
}

// revokePage asks for confirmation before revoking a key.
func (h *Handler) revokePage(r *http.Request) (view, error) {
	p, acc, err := h.manage(r, access.ManageAPIKeys)
	if err != nil {
		return view{}, err
	}
	k, err := h.findKey(r, p.ID)
	if err != nil {
		return view{}, err
	}
	return view{name: "revoke", data: map[string]any{"Title": "Revoke " + k.Name, "Project": p, "Key": k,
		"RoleLabel": acc.label()}}, nil
}

func (h *Handler) revokeKey(w http.ResponseWriter, r *http.Request) {
	p, _, err := h.manage(r, access.ManageAPIKeys)
	if err != nil {
		h.renderError(w, r, err)
		return
	}
	k, err := h.findKey(r, p.ID)
	if err != nil {
		h.renderError(w, r, err)
		return
	}
	switch err := h.svc.Projects.RevokeAPIKey(r.Context(), p.ID, k.ID); {
	case errors.Is(err, project.ErrNotFound):
		h.renderError(w, r, errNotFound)
		return
	case err != nil:
		h.renderError(w, r, err)
		return
	}
	http.Redirect(w, r, "/ui/projects/"+p.ID.String()+"/keys?notice=key-revoked", http.StatusSeeOther)
}
