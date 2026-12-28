//go:build integration

package apitest

import (
	"context"
	"crypto/sha256"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"synapse/internal/platform/dbtest"
)

var invitePattern = regexp.MustCompile(`https://synapse\.example\.com/ui/invite\?token=([A-Za-z0-9_-]{43})`)

// invitesTo lists the invitation links emailed to addr so far, with each email's subject.
func (e *loginEnv) invitesTo(addr string) (tokens, subjects []string) {
	e.svc.Wait()
	for _, r := range e.mail.requests() {
		if to, _ := r.body["to"].([]any); len(to) == 1 && to[0] == addr {
			if m := invitePattern.FindStringSubmatch(r.body["text"].(string)); m != nil {
				tokens, subjects = append(tokens, m[1]), append(subjects, r.body["subject"].(string))
			}
		}
	}
	return tokens, subjects
}

// lastInvite is the newest invitation link emailed to addr.
func (e *loginEnv) lastInvite(addr string) string {
	e.t.Helper()
	tokens, _ := e.invitesTo(addr)
	if len(tokens) == 0 {
		e.t.Fatalf("no invitation email to %s", addr)
	}
	return tokens[len(tokens)-1]
}

// userID finds a user by email through the admin API ("" if there's none).
func (a *api) userID(addr string) string {
	a.t.Helper()
	items := a.must(a.do("GET", "/v1/admin/users?email="+url.QueryEscape(addr), adminToken, ""), 200).body["items"].([]any)
	if len(items) == 0 {
		return ""
	}
	return items[0].(map[string]any)["id"].(string)
}

// post sends a form with the CSRF token of the page at csrfFrom.
func (b *browser) post(path, csrfFrom string, form url.Values) (*http.Response, string) {
	b.t.Helper()
	if form == nil {
		form = url.Values{}
	}
	form.Set("csrf", b.csrfFor(csrfFrom))
	return b.send("POST", path, form)
}

func redirectsTo(t *testing.T, res *http.Response, page, want string) {
	t.Helper()
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != want {
		t.Fatalf("got %d → %q, want 303 → %q\n%s", res.StatusCode, res.Header.Get("Location"), want, page)
	}
}

func TestDashboardMembers(t *testing.T) {
	e := newLoginEnv(t)
	ownerAddr, editorAddr, viewerAddr := uniqueEmail("owner"), uniqueEmail("editor"), uniqueEmail("viewer")
	owner, editor, viewer := e.a.newUser(ownerAddr), e.a.newUser(editorAddr), e.a.newUser(viewerAddr)
	a, aSlug := e.project(owner)
	e.a.must(e.a.setMember(a, editor, "editor"), 201)
	e.a.must(e.a.setMember(a, viewer, "viewer"), 201)
	ob, eb, vb := e.browserFor(ownerAddr), e.browserFor(editorAddr), e.browserFor(viewerAddr)
	proj := "/ui/projects/" + a
	members := proj + "/members"

	// Only owners get the links; every member may leave.
	_, page := ob.send("GET", proj, nil)
	mustContain(t, page, `href="`+members+`"`, `href="`+proj+`/keys"`, `action="`+proj+`/leave"`)
	for _, b := range []*browser{eb, vb} {
		_, page := b.send("GET", proj, nil)
		mustContain(t, page, `action="`+proj+`/leave"`)
		if strings.Contains(page, `href="`+members+`"`) || strings.Contains(page, `href="`+proj+`/keys"`) {
			t.Error("a non-owner gets the members or keys link")
		}
	}

	// Editors and viewers: every members and keys page and action is "not found".
	key := e.a.must(e.a.do("POST", "/v1/admin/projects/"+a+"/api-keys", adminToken, `{"name":"k"}`), 201).str("id")
	for _, b := range []*browser{eb, vb} {
		for _, path := range []string{members, proj + "/keys", proj + "/keys/" + key + "/revoke"} {
			if s := b.status("GET", path, nil); s != 404 {
				t.Errorf("GET %s: %d", path, s)
			}
		}
		csrf := b.csrfFor(proj)
		for _, path := range []string{members + "/" + owner + "/role", members + "/" + owner + "/remove",
			proj + "/invitations", proj + "/invitations/" + uuid.NewString() + "/cancel", proj + "/keys", proj + "/keys/" + key + "/revoke"} {
			if s := b.status("POST", path, url.Values{"csrf": {csrf}, "role": {"owner"}, "email": {uniqueEmail("x")}, "name": {"x"}}); s != 404 {
				t.Errorf("POST %s: %d", path, s)
			}
		}
	}
	if got := e.a.userProjects(editor); !slices.Equal(got, []string{aSlug + ":editor"}) {
		t.Fatalf("a refused action changed the editor: %v", got)
	}

	// The owner sees everyone, with their roles.
	_, page = ob.send("GET", members, nil)
	mustContain(t, page, ownerAddr+` <span class="sub">(you)</span>`, editorAddr, viewerAddr)

	// Change a role; members only (adding people goes through invitations).
	res, page := ob.post(members+"/"+editor+"/role", members, url.Values{"role": {"viewer"}})
	redirectsTo(t, res, page, members+"?notice=role-changed")
	if got := e.a.userProjects(editor); !slices.Equal(got, []string{aSlug + ":viewer"}) {
		t.Fatalf("role not changed: %v", got)
	}
	outsider := e.a.newUser(uniqueEmail("out"))
	if res, _ := ob.post(members+"/"+outsider+"/role", members, url.Values{"role": {"viewer"}}); res.StatusCode != 404 {
		t.Fatalf("role of a non-member: %d", res.StatusCode)
	}
	if res, _ := ob.post(members+"/"+editor+"/role", members, url.Values{"role": {"boss"}}); res.StatusCode != 422 {
		t.Fatalf("bad role: %d", res.StatusCode)
	}

	// The last owner can't demote themselves, be removed, or leave.
	res, page = ob.post(members+"/"+owner+"/role", members, url.Values{"role": {"editor"}})
	if res.StatusCode != http.StatusConflict || !strings.Contains(page, "at least one owner") {
		t.Fatalf("demote last owner: %d", res.StatusCode)
	}
	if res, _ := ob.post(members+"/"+owner+"/remove", members, nil); res.StatusCode != http.StatusConflict {
		t.Fatalf("remove last owner: %d", res.StatusCode)
	}
	res, page = ob.post(proj+"/leave", proj, nil)
	redirectsTo(t, res, page, proj+"?notice=last-owner")
	if got := e.a.userProjects(owner); !slices.Equal(got, []string{aSlug + ":owner"}) {
		t.Fatalf("the last owner changed: %v", got)
	}

	// Remove a member: they lose the project.
	res, page = ob.post(members+"/"+viewer+"/remove", members, nil)
	redirectsTo(t, res, page, members+"?notice=member-removed")
	if s := vb.status("GET", proj, nil); s != 404 {
		t.Fatalf("removed member: %d", s)
	}
	if res, _ := ob.post(members+"/"+viewer+"/remove", members, nil); res.StatusCode != 404 {
		t.Fatalf("remove twice: %d", res.StatusCode)
	}

	// With a second owner, the first may leave.
	e.a.must(e.a.setMember(a, editor, "owner"), 200)
	res, page = ob.post(proj+"/leave", proj, nil)
	redirectsTo(t, res, page, "/ui/projects?notice=left")
	if s := ob.status("GET", proj, nil); s != 404 {
		t.Fatalf("after leaving: %d", s)
	}
	_, page = ob.send("GET", "/ui/projects?notice=left", nil)
	mustContain(t, page, "You left the project.")

	// The admin token manages members too, and can't leave (it isn't a member).
	admin := &browser{t: t, srv: e.ui.srv}
	admin.login()
	_, page = admin.send("GET", members, nil)
	mustContain(t, page, editorAddr)
	if res, _ := admin.post(proj+"/leave", proj, nil); res.StatusCode != 404 {
		t.Fatalf("admin leave: %d", res.StatusCode)
	}
}

func TestDashboardInvitations(t *testing.T) {
	e := newLoginEnv(t)
	ownerAddr := uniqueEmail("owner")
	owner := e.a.newUser(ownerAddr)
	a, aSlug := e.project(owner)
	ob := e.browserFor(ownerAddr)
	proj := "/ui/projects/" + a
	members := proj + "/members"
	invite := func(b *browser, addr, role string) (*http.Response, string) {
		return b.post(proj+"/invitations", members, url.Values{"email": {addr}, "role": {role}})
	}

	// Inviting someone without an account creates it, and emails them a link.
	newAddr := uniqueEmail("new")
	res, page := invite(ob, strings.ToUpper(newAddr), "editor")
	redirectsTo(t, res, page, members+"?notice=invited")
	newID := e.a.userID(newAddr)
	if newID == "" {
		t.Fatal("no account for the invited address")
	}
	tokens, subjects := e.invitesTo(newAddr)
	if len(tokens) != 1 || subjects[0] != "Join "+aSlug+" on Synapse" {
		t.Fatalf("invitation emails: %v", subjects)
	}
	first := tokens[0]
	_, page = ob.send("GET", members, nil)
	mustContain(t, page, "Pending invitations", newAddr, ownerAddr) // invited by the owner
	h := sha256.Sum256([]byte(first))
	var stored int
	_ = e.pool.QueryRow(context.Background(), `SELECT count(*) FROM core.invitations WHERE token_hash = $1 AND invited_by = $2`, h[:], owner).Scan(&stored)
	if stored != 1 {
		t.Fatalf("invitation rows by hash: %d", stored)
	}

	// Inviting again replaces the earlier invitation.
	res, page = invite(ob, newAddr, "viewer")
	redirectsTo(t, res, page, members+"?notice=invited")
	second := e.lastInvite(newAddr)
	guest := &browser{t: t, srv: e.ui.srv, headers: e.ui.headers}
	if res, _ := guest.send("POST", "/ui/invite", url.Values{"token": {first}}); res.StatusCode != 400 {
		t.Fatalf("replaced invitation: %d", res.StatusCode)
	}

	// The link shows a button; accepting signs in and adds the membership.
	res, page = guest.send("GET", "/ui/invite?token="+second, nil)
	if res.StatusCode != 200 || len(res.Cookies()) != 0 {
		t.Fatalf("invite page: %d", res.StatusCode)
	}
	mustContain(t, page, "Join "+aSlug, "<strong>viewer</strong>", newAddr, `value="`+second+`"`)
	res, page = guest.send("POST", "/ui/invite", url.Values{"token": {second}})
	redirectsTo(t, res, page, proj+"?notice=joined")
	guest.cookie = sessionCookie(t, res)
	_, page = guest.send("GET", proj+"?notice=joined", nil)
	mustContain(t, page, "You joined this project.", newAddr+` · <span class="role">viewer</span>`)
	if got := e.a.userProjects(newID); !slices.Equal(got, []string{aSlug + ":viewer"}) {
		t.Fatalf("membership: %v", got)
	}
	// An invitation works once, and is no longer pending.
	if res, _ := (&browser{t: t, srv: e.ui.srv}).send("POST", "/ui/invite", url.Values{"token": {second}}); res.StatusCode != 400 {
		t.Fatalf("second use: %d", res.StatusCode)
	}
	_, page = ob.send("GET", members, nil)
	mustContain(t, page, "No pending invitations.")

	// Members, disabled accounts and bad input are refused.
	if res, page := invite(ob, newAddr, "editor"); res.StatusCode != 409 || !strings.Contains(page, "already a member") {
		t.Fatalf("invite a member: %d", res.StatusCode)
	}
	off := uniqueEmail("off")
	e.a.must(e.a.do("PATCH", "/v1/admin/users/"+e.a.newUser(off), adminToken, `{"disabled":true}`), 200)
	if res, _ := invite(ob, off, "viewer"); res.StatusCode != 409 {
		t.Fatalf("invite a disabled user: %d", res.StatusCode)
	}
	res, page = invite(ob, "not an address", "viewer")
	if res.StatusCode != 422 || !strings.Contains(page, `value="not an address"`) {
		t.Fatalf("bad address: %d", res.StatusCode)
	}
	if res, _ := invite(ob, uniqueEmail("x"), "boss"); res.StatusCode != 422 {
		t.Fatalf("bad role: %d", res.StatusCode)
	}

	// An expired invitation doesn't work.
	late := uniqueEmail("late")
	invite(ob, late, "viewer")
	lateToken := e.lastInvite(late)
	h = sha256.Sum256([]byte(lateToken))
	if _, err := e.pool.Exec(context.Background(), `UPDATE core.invitations SET expires_at = now() - interval '1 second' WHERE token_hash = $1`, h[:]); err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{"GET", "POST"} {
		res, page := guest.send(m, "/ui/invite?token="+lateToken, url.Values{"token": {lateToken}})
		if res.StatusCode != 400 || !strings.Contains(page, "has expired, was cancelled, or was already used") {
			t.Errorf("%s expired invitation: %d", m, res.StatusCode)
		}
	}

	// Nor does a cancelled one; cancelling twice is "not found".
	gone := uniqueEmail("gone")
	invite(ob, gone, "editor")
	goneToken := e.lastInvite(gone)
	var iid string
	h = sha256.Sum256([]byte(goneToken))
	_ = e.pool.QueryRow(context.Background(), `SELECT id::text FROM core.invitations WHERE token_hash = $1`, h[:]).Scan(&iid)
	res, page = ob.post(proj+"/invitations/"+iid+"/cancel", members, nil)
	redirectsTo(t, res, page, members+"?notice=invite-cancelled")
	if res, _ := ob.post(proj+"/invitations/"+iid+"/cancel", members, nil); res.StatusCode != 404 {
		t.Fatalf("cancel twice: %d", res.StatusCode)
	}
	if res, _ := guest.send("POST", "/ui/invite", url.Values{"token": {goneToken}}); res.StatusCode != 400 {
		t.Fatalf("cancelled invitation: %d", res.StatusCode)
	}
	for _, bad := range []string{"", "nonsense", strings.Repeat("A", 43)} {
		if res, _ := guest.send("POST", "/ui/invite", url.Values{"token": {bad}}); res.StatusCode != 400 {
			t.Errorf("token %q: %d", bad, res.StatusCode)
		}
	}

	// Another project's invitation can't be cancelled through this one.
	b, _ := e.project(owner)
	invite2 := uniqueEmail("b")
	ob.post("/ui/projects/"+b+"/invitations", "/ui/projects/"+b+"/members", url.Values{"email": {invite2}, "role": {"viewer"}})
	h = sha256.Sum256([]byte(e.lastInvite(invite2)))
	_ = e.pool.QueryRow(context.Background(), `SELECT id::text FROM core.invitations WHERE token_hash = $1`, h[:]).Scan(&iid)
	if res, _ := ob.post(proj+"/invitations/"+iid+"/cancel", members, nil); res.StatusCode != 404 {
		t.Fatalf("cancel through another project: %d", res.StatusCode)
	}

	// The admin token invites too; the email says "An admin".
	admin := &browser{t: t, srv: e.ui.srv}
	admin.login()
	byAdmin := uniqueEmail("adm")
	res, page = invite(admin, byAdmin, "owner")
	redirectsTo(t, res, page, members+"?notice=invited")
	e.svc.Wait()
	found := false
	for _, r := range e.mail.requests() {
		if to, _ := r.body["to"].([]any); len(to) == 1 && to[0] == byAdmin {
			found = strings.HasPrefix(r.body["text"].(string), "An admin invited you")
		}
	}
	if !found {
		t.Fatal("admin invitation email")
	}

	// 20 invitations per project per hour.
	c, _ := e.project(owner)
	cm := "/ui/projects/" + c + "/members"
	csrf := ob.csrfFor(cm)
	for i := range 21 {
		res, _ := ob.send("POST", "/ui/projects/"+c+"/invitations", url.Values{"csrf": {csrf}, "email": {uniqueEmail("n")}, "role": {"viewer"}})
		if want := map[bool]int{true: 303, false: 429}[i < 20]; res.StatusCode != want {
			t.Fatalf("invitation %d: %d, want %d", i+1, res.StatusCode, want)
		}
	}
}

var tokenPattern = regexp.MustCompile(`id="new-token" class="mono token" readonly value="([^"]+)"`)

func TestDashboardAPIKeys(t *testing.T) {
	e := newLoginEnv(t)
	ownerAddr := uniqueEmail("owner")
	owner := e.a.newUser(ownerAddr)
	a, _ := e.project(owner)
	ob := e.browserFor(ownerAddr)
	keys := "/ui/projects/" + a + "/keys"
	e.a.must(e.a.do("POST", "/v1/admin/projects/"+a+"/api-keys", adminToken, `{"name":"from-admin"}`), 201)

	// Create: the token is shown once, and works.
	res, page := ob.post(keys, keys, url.Values{"name": {"billing service"}})
	if res.StatusCode != 200 {
		t.Fatalf("create key: %d", res.StatusCode)
	}
	m := tokenPattern.FindStringSubmatch(page)
	if m == nil {
		t.Fatalf("no token on the page:\n%s", page)
	}
	token := m[1]
	mustContain(t, page, "shown only this once")
	e.a.must(e.a.do("GET", "/v1/project", token, ""), 200)
	_, page = ob.send("GET", keys, nil)
	if strings.Contains(page, token) {
		t.Fatal("the token is shown again")
	}
	// The list says who made each key.
	mustContain(t, page, "billing service", "from-admin", "<td class=\"hide-sm\">"+ownerAddr+"</td>", "<td class=\"hide-sm\">Admin</td>")
	var kid string
	for _, k := range e.a.must(e.a.do("GET", "/v1/admin/projects/"+a+"/api-keys", adminToken, ""), 200).body["items"].([]any) {
		k := k.(map[string]any)
		switch k["name"] {
		case "billing service":
			kid = k["id"].(string)
			if k["created_by"] != owner {
				t.Errorf("created_by = %v, want the owner", k["created_by"])
			}
		case "from-admin":
			if k["created_by"] != nil {
				t.Errorf("admin key created_by = %v", k["created_by"])
			}
		}
	}

	// A bad name is refused and kept in the form.
	if res, page := ob.post(keys, keys, url.Values{"name": {""}}); res.StatusCode != 422 || tokenPattern.MatchString(page) {
		t.Fatalf("empty name: %d", res.StatusCode)
	}

	// Revoke: a confirmation page, then the key stops working.
	revoke := keys + "/" + kid + "/revoke"
	_, page = ob.send("GET", revoke, nil)
	mustContain(t, page, "Revoke “billing service”?", `action="`+revoke+`"`)
	res, page = ob.post(revoke, revoke, nil)
	redirectsTo(t, res, page, keys+"?notice=key-revoked")
	e.a.must(e.a.do("GET", "/v1/project", token, ""), 401)
	_, page = ob.send("GET", keys, nil)
	mustContain(t, page, "revoked")
	if s := ob.status("GET", keys+"/"+uuid.NewString()+"/revoke", nil); s != 404 {
		t.Fatalf("unknown key: %d", s)
	}

	// A key of another project can't be revoked through this one.
	b, _ := e.project("")
	other := e.a.must(e.a.do("POST", "/v1/admin/projects/"+b+"/api-keys", adminToken, `{"name":"b"}`), 201)
	if res, _ := ob.post(keys+"/"+other.str("id")+"/revoke", keys, nil); res.StatusCode != 404 {
		t.Fatalf("another project's key: %d", res.StatusCode)
	}
	e.a.must(e.a.do("GET", "/v1/project", other.str("token"), ""), 200)
}

func TestNoInvitationsWithoutEmailSignIn(t *testing.T) {
	b := newDashboard(t, dbtest.DeadS3(t))
	b.login()
	a := newAPI(t)
	id := a.must(a.do("POST", "/v1/admin/projects", adminToken, `{"slug":"it-`+uuid.NewString()[:8]+`","name":"x"}`), 201).str("id")
	_, page := b.send("GET", "/ui/projects/"+id+"/members", nil)
	mustContain(t, page, "Invitations need email sign-in")
	if s := b.status("GET", "/ui/invite?token=x", nil); s != 404 {
		t.Fatalf("invite page: %d", s)
	}
	if s := b.status("POST", "/ui/projects/"+id+"/invitations", url.Values{"csrf": {b.csrfFor("/ui/projects/" + id)}, "email": {"a@example.com"}}); s != 404 {
		t.Fatalf("invite: %d", s)
	}
}
