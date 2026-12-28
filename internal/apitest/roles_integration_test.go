//go:build integration

package apitest

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// browserFor signs addr in and returns a browser with that session, on the
// same dashboard as e.ui.
func (e *loginEnv) browserFor(addr string) *browser {
	e.t.Helper()
	e.signIn(addr)
	b := &browser{t: e.t, srv: e.ui.srv, cookie: e.ui.cookie, headers: e.ui.headers}
	e.ui.cookie = nil
	return b
}

// csrfFor reads the CSRF token from a page the browser can open.
func (b *browser) csrfFor(path string) string {
	b.t.Helper()
	_, page := b.send("GET", path, nil)
	m := csrfPattern.FindStringSubmatch(page)
	if m == nil {
		b.t.Fatalf("no csrf token on %s", path)
	}
	return m[1]
}

func (b *browser) status(method, path string, form url.Values) int {
	b.t.Helper()
	res, _ := b.send(method, path, form)
	return res.StatusCode
}

// TestDashboardRoles: three users with different roles in two projects.
//
//	          A        B
//	owner     owner    –
//	editor    editor   viewer
//	viewer    viewer   owner
func TestDashboardRoles(t *testing.T) {
	e := newLoginEnv(t)
	ownerAddr, editorAddr, viewerAddr := uniqueEmail("owner"), uniqueEmail("editor"), uniqueEmail("viewer")
	owner, editor, viewer := e.a.newUser(ownerAddr), e.a.newUser(editorAddr), e.a.newUser(viewerAddr)
	a, aSlug := e.project(owner)
	e.a.must(e.a.setMember(a, editor, "editor"), 201)
	e.a.must(e.a.setMember(a, viewer, "viewer"), 201)
	b, bSlug := e.project(viewer)
	e.a.must(e.a.setMember(b, editor, "viewer"), 201)

	// A dead delivery in A.
	key := e.a.must(e.a.do("POST", "/v1/admin/projects/"+a+"/api-keys", adminToken, `{"name":"k"}`), 201).str("token")
	rcv := newReceiver(t)
	rcv.status.Store(503)
	e.a.setupRoute(key, rcv, 1, "")
	e.a.startWorkers()
	ev := e.a.must(e.a.do("POST", "/v1/events", key, `{"type":"app.order.created","payload":{"id":1}}`), 202).str("event_id")
	eventually(t, "event failed", func() bool { return e.a.eventStatus(ev) == "failed" })
	tl := e.a.must(e.a.do("GET", "/v1/events/"+ev, key, ""), 200)
	did := tl.body["deliveries"].([]any)[0].(map[string]any)["id"].(string)
	eventPage := "/ui/projects/" + a + "/events/" + ev
	retryPath := eventPage + "/deliveries/" + did + "/retry"
	exportPath := "/ui/projects/" + a + "/exports"

	ob, eb, vb := e.browserFor(ownerAddr), e.browserFor(editorAddr), e.browserFor(viewerAddr)

	// Project lists: each sees their own projects, with their role.
	for _, c := range []struct {
		b         *browser
		see, hide []string
	}{
		{ob, []string{aSlug, `<td class="role">owner</td>`}, []string{bSlug}},
		{eb, []string{aSlug, bSlug, `<td class="role">editor</td>`, `<td class="role">viewer</td>`}, nil},
		{vb, []string{aSlug, bSlug, `<td class="role">viewer</td>`, `<td class="role">owner</td>`}, nil},
	} {
		_, page := c.b.send("GET", "/ui/projects", nil)
		mustContain(t, page, c.see...)
		for _, h := range c.hide {
			if strings.Contains(page, h) {
				t.Errorf("%s shown", h)
			}
		}
	}

	// The header shows who is signed in and their role in the project.
	for b, want := range map[*browser]string{ob: ownerAddr + ` · <span class="role">owner</span>`,
		eb: editorAddr + ` · <span class="role">editor</span>`, vb: viewerAddr + ` · <span class="role">viewer</span>`} {
		_, page := b.send("GET", "/ui/projects/"+a, nil)
		mustContain(t, page, want)
	}

	// The retry button and the export form only for roles that may use them.
	for b, allowed := range map[*browser]bool{ob: true, eb: true, vb: false} {
		_, page := b.send("GET", eventPage, nil)
		if strings.Contains(page, "Retry this delivery") != allowed {
			t.Errorf("retry button shown=%v, want %v", !allowed, allowed)
		}
		_, page = b.send("GET", "/ui/projects/"+a, nil)
		if strings.Contains(page, `action="`+exportPath+`"`) != allowed {
			t.Errorf("export form shown=%v, want %v", !allowed, allowed)
		}
	}

	// A viewer is refused on the server, not only in the page.
	if s := vb.status("POST", retryPath, url.Values{"csrf": {vb.csrfFor(eventPage)}}); s != http.StatusForbidden {
		t.Fatalf("viewer retry: %d", s)
	}
	if s := vb.status("POST", exportPath, url.Values{"csrf": {vb.csrfFor(eventPage)}, "format": {"json"}}); s != http.StatusForbidden {
		t.Fatalf("viewer export: %d", s)
	}
	if st := e.a.eventStatus(ev); st != "failed" {
		t.Fatalf("a refused retry changed the event: %s", st)
	}
	exports := func() int {
		return len(e.a.must(e.a.do("GET", "/v1/exports", key, ""), 200).body["items"].([]any))
	}
	if n := exports(); n != 0 {
		t.Fatalf("a refused export was queued: %d", n)
	}

	// Without the session's CSRF token, nobody may act.
	if s := eb.status("POST", retryPath, url.Values{}); s != http.StatusForbidden {
		t.Fatalf("retry without csrf: %d", s)
	}
	if s := eb.status("POST", retryPath, url.Values{"csrf": {ob.csrfFor(eventPage)}}); s != http.StatusForbidden {
		t.Fatalf("retry with another session's csrf: %d", s)
	}

	// An editor retries the dead delivery.
	res, _ := eb.send("POST", retryPath, url.Values{"csrf": {eb.csrfFor(eventPage)}})
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != eventPage+"?notice=retried" {
		t.Fatalf("editor retry: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	_, page := eb.send("GET", eventPage+"?notice=retried", nil)
	mustContain(t, page, "The delivery will be tried again now.")
	eventually(t, "delivery dead again", func() bool { return rcv.count() >= 2 && e.a.eventStatus(ev) == "failed" })

	// …and so does the owner. Retrying a delivery that isn't dead says so.
	res, _ = ob.send("POST", retryPath, url.Values{"csrf": {ob.csrfFor(eventPage)}})
	if res.StatusCode != http.StatusSeeOther {
		t.Fatalf("owner retry: %d", res.StatusCode)
	}
	rcv.status.Store(200)
	eventually(t, "delivered", func() bool { return e.a.eventStatus(ev) == "delivered" })
	res, _ = ob.send("POST", retryPath, url.Values{"csrf": {ob.csrfFor(eventPage)}})
	if res.Header.Get("Location") != eventPage+"?notice=not-dead" {
		t.Fatalf("retry of a delivered delivery: %s", res.Header.Get("Location"))
	}

	// An editor requests an export; a bad one shows the problem and keeps the form.
	res, _ = eb.send("POST", exportPath, url.Values{"csrf": {eb.csrfFor(eventPage)}, "format": {"csv"},
		"type": {"app.order.created"}, "fields": {"payload.id, payload.total"}})
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/ui/projects/"+a+"?notice=export-requested#exports" {
		t.Fatalf("editor export: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	list := e.a.must(e.a.do("GET", "/v1/exports", key, ""), 200).body["items"].([]any)
	x := list[0].(map[string]any)
	if len(list) != 1 || x["format"] != "csv" || x["query"].(map[string]any)["type"] != "app.order.created" {
		t.Fatalf("queued export: %v", list)
	}
	res, page = eb.send("POST", exportPath, url.Values{"csrf": {eb.csrfFor(eventPage)}, "format": {"csv"}, "type": {"Not A Type"}})
	if res.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("bad export: %d", res.StatusCode)
	}
	mustContain(t, page, `class="error">query.type`, `value="Not A Type"`)
	if n := exports(); n != 1 {
		t.Fatalf("a bad export was queued: %d", n)
	}

	// Another project's pages and actions answer 404 to a non-member.
	for _, path := range []string{"/ui/projects/" + b, "/ui/projects/" + b + "/events/" + ev} {
		if s := ob.status("GET", path, nil); s != 404 {
			t.Errorf("owner of A, GET %s: %d", path, s)
		}
	}
	csrf := ob.csrfFor(eventPage)
	for _, path := range []string{"/ui/projects/" + b + "/events/" + ev + "/deliveries/" + did + "/retry", "/ui/projects/" + b + "/exports"} {
		if s := ob.status("POST", path, url.Values{"csrf": {csrf}, "format": {"json"}}); s != 404 {
			t.Errorf("owner of A, POST %s: %d", path, s)
		}
	}
	// A delivery of A can't be retried through B, even by B's owner.
	if s := vb.status("POST", "/ui/projects/"+b+"/events/"+ev+"/deliveries/"+did+"/retry", url.Values{"csrf": {vb.csrfFor(eventPage)}}); s != 404 {
		t.Errorf("A's delivery through B: %d", s)
	}
	// The editor is only a viewer in B.
	if s := eb.status("POST", "/ui/projects/"+b+"/exports", url.Values{"csrf": {eb.csrfFor(eventPage)}, "format": {"json"}}); s != http.StatusForbidden {
		t.Errorf("viewer in B exporting: %d", s)
	}

	// The admin token may do everything.
	admin := &browser{t: t, srv: e.ui.srv}
	admin.login()
	_, page = admin.send("GET", "/ui/projects", nil)
	mustContain(t, page, aSlug, bSlug)
	if strings.Contains(page, "Your role") {
		t.Error("admins get a role column")
	}
	if s := admin.status("POST", exportPath, url.Values{"csrf": {admin.csrfFor(eventPage)}, "format": {"json"}}); s != http.StatusSeeOther {
		t.Fatalf("admin export: %d", s)
	}
}
