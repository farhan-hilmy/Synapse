//go:build integration

package apitest

import (
	"context"
	"io"
	"log/slog"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"synapse/internal/audit"
	"synapse/internal/retention"
)

// auditEntries lists GET /v1/admin/audit with the query, up to 200 entries.
func (a *api) auditEntries(query string) []map[string]any {
	a.t.Helper()
	var out []map[string]any
	for _, it := range a.must(a.do("GET", "/v1/admin/audit?limit=200&"+query, adminToken, ""), 200).body["items"].([]any) {
		out = append(out, it.(map[string]any))
	}
	return out
}

// who is an entry's actor label, or its kind when it has none.
func who(e map[string]any) string {
	actor := e["actor"].(map[string]any)
	if l := actor["label"].(string); l != "" {
		return l
	}
	return actor["kind"].(string)
}

// findEntry returns the first entry with the action and actor, or fails.
func findEntry(t *testing.T, entries []map[string]any, action, actor string) map[string]any {
	t.Helper()
	for _, e := range entries {
		if e["action"] == action && who(e) == actor {
			return e
		}
	}
	var got []string
	for _, e := range entries {
		got = append(got, e["action"].(string)+" by "+who(e))
	}
	t.Fatalf("no %s by %s; got:\n%s", action, actor, strings.Join(got, "\n"))
	return nil
}

func details(e map[string]any) map[string]any { return e["details"].(map[string]any) }

func TestAuditLog(t *testing.T) {
	e := newLoginEnv(t)
	start := time.Now().Add(-time.Second)
	secrets := []string{adminToken}

	// Admin API: a user, a project, its settings, a key.
	ownerAddr := uniqueEmail("owner")
	owner := e.a.newUser(ownerAddr)
	pid, slug := e.project(owner)
	e.a.must(e.a.do("PATCH", "/v1/admin/projects/"+pid, adminToken, `{"retention_days":14,"allowed_senders":["ops@example.com"]}`), 200)
	k := e.a.must(e.a.do("POST", "/v1/admin/projects/"+pid+"/api-keys", adminToken, `{"name":"ci"}`), 201)
	key, prefix := k.str("token"), k.str("prefix")
	secrets = append(secrets, key)

	// Project API, with the key: connections, routes, a retry, an export.
	signing1, signing2 := "audit-signing-"+uuid.NewString(), "audit-signing-"+uuid.NewString()
	secrets = append(secrets, signing1, signing2)
	conn := e.a.must(e.a.do("POST", "/v1/connections", key, `{"name":"audit-dest","kind":"http_out",
		"config":{"url":"http://127.0.0.1:1/hook","timeout_sec":1},"secret":{"signing_key":"`+signing1+`"}}`), 201).str("id")
	e.a.must(e.a.do("PATCH", "/v1/connections/"+conn, key, `{"name":"audit-dest-2"}`), 200)
	e.a.must(e.a.do("PATCH", "/v1/connections/"+conn, key, `{"secret":{"signing_key":"`+signing2+`"}}`), 200)
	route := e.a.must(e.a.do("POST", "/v1/routes", key, `{"name":"audit-route","destination_connection_id":"`+conn+`","enabled":false}`), 201).str("id")
	e.a.must(e.a.do("PATCH", "/v1/routes/"+route, key, `{"max_attempts":3}`), 200)
	e.a.must(e.a.do("DELETE", "/v1/routes/"+route, key, ""), 204)
	e.a.must(e.a.do("DELETE", "/v1/connections/"+conn, key, ""), 204)

	rcv := newReceiver(t)
	rcv.status.Store(503)
	e.a.setupRoute(key, rcv, 1, "")
	e.a.startWorkers()
	ev := e.a.must(e.a.do("POST", "/v1/events", key, `{"type":"app.audit","payload":{"n":1}}`), 202).str("event_id")
	eventually(t, "event failed", func() bool { return e.a.eventStatus(ev) == "failed" })
	did := e.a.deliveryOf(ev).id
	e.a.must(e.a.do("POST", "/v1/deliveries/"+did+"/retry", key, ""), 202)
	e.a.must(e.a.do("POST", "/v1/exports", key, `{"format":"json"}`), 202)

	// Dashboard: a failed sign-in link, then the owner signs in from a known address.
	failIP, ownerIP := randomIP(), randomIP()
	e.from(failIP)
	e.ui.send("POST", "/ui/login/link", url.Values{"token": {strings.Repeat("A", 43)}})
	e.from(ownerIP)
	ob := e.browserFor(ownerAddr)
	secrets = append(secrets, ob.cookie.Value, strings.TrimPrefix(ob.cookie.Value, "u."))
	secrets = append(secrets, e.emailsTo(ownerAddr)...)
	proj, members, keys := "/ui/projects/"+pid, "/ui/projects/"+pid+"/members", "/ui/projects/"+pid+"/keys"

	// The owner invites someone, who accepts; then changes their role.
	guestAddr := uniqueEmail("guest")
	ob.post(proj+"/invitations", members, url.Values{"email": {guestAddr}, "role": {"editor"}})
	invite := e.lastInvite(guestAddr)
	secrets = append(secrets, invite)
	guest := &browser{t: t, srv: e.ui.srv, headers: e.ui.headers}
	res, _ := guest.send("POST", "/ui/invite", url.Values{"token": {invite}})
	guest.cookie = sessionCookie(t, res)
	secrets = append(secrets, guest.cookie.Value)
	guestID := e.a.userID(guestAddr)
	ob.post(members+"/"+guestID+"/role", members, url.Values{"role": {"viewer"}})

	// The owner makes a key in the dashboard and revokes it.
	_, page := ob.post(keys, keys, url.Values{"name": {"from-ui"}})
	uiToken := tokenPattern.FindStringSubmatch(page)[1]
	secrets = append(secrets, uiToken)
	var uiKey string
	for _, it := range e.a.must(e.a.do("GET", "/v1/admin/projects/"+pid+"/api-keys", adminToken, ""), 200).body["items"].([]any) {
		if it.(map[string]any)["name"] == "from-ui" {
			uiKey = it.(map[string]any)["id"].(string)
		}
	}
	ob.post(keys+"/"+uiKey+"/revoke", keys+"/"+uiKey+"/revoke", nil)

	// The guest leaves; the owner signs out.
	guest.post(proj+"/leave", proj, nil)
	ob.post("/ui/logout", "/ui/projects", nil)

	// The admin token in the dashboard: wrong, then right; then user changes.
	admin := &browser{t: t, srv: e.ui.srv, headers: e.ui.headers}
	admin.send("POST", "/ui/login", url.Values{"token": {"not-the-admin-token"}, "next": {"/ui/projects"}})
	admin.login()
	e.a.must(e.a.do("PATCH", "/v1/admin/users/"+guestID, adminToken, `{"platform_admin":true,"disabled":true,"name":"Gus"}`), 200)

	t.Run("project actions", func(t *testing.T) {
		got := e.a.auditEntries("project_id=" + pid)
		findEntry(t, got, audit.ProjectCreated, "admin")
		upd := details(findEntry(t, got, audit.ProjectUpdated, "admin"))["changes"].(map[string]any)
		if upd["retention_days"].(map[string]any)["to"] != float64(14) || upd["allowed_senders"] == nil || upd["name"] != nil {
			t.Errorf("project.updated changes: %v", upd)
		}
		if findEntry(t, got, audit.APIKeyCreated, "admin")["target"].(map[string]any)["label"] != "ci" {
			t.Error("api_key.created target")
		}
		findEntry(t, got, audit.ConnectionCreated, prefix)
		var changed []string
		for _, x := range got {
			if x["action"] == audit.ConnectionUpdated {
				for _, c := range details(x)["changed"].([]any) {
					changed = append(changed, c.(string))
				}
			}
		}
		if strings.Join(changed, ",") != "secret,name" { // newest first
			t.Errorf("connection.updated changed: %v", changed)
		}
		findEntry(t, got, audit.RouteCreated, prefix)
		findEntry(t, got, audit.RouteUpdated, prefix)
		findEntry(t, got, audit.RouteDeleted, prefix)
		findEntry(t, got, audit.ConnectionDeleted, prefix)
		if r := findEntry(t, got, audit.DeliveryRetried, prefix); r["target"].(map[string]any)["id"] != did || details(r)["event_id"] != ev {
			t.Errorf("delivery.retried: %v", r)
		}
		findEntry(t, got, audit.ExportRequested, prefix)
		inv := findEntry(t, got, audit.InvitationSent, ownerAddr)
		if inv["target"].(map[string]any)["label"] != guestAddr || details(inv)["role"] != "editor" || inv["ip"] != ownerIP {
			t.Errorf("invitation.sent: %v", inv)
		}
		if details(findEntry(t, got, audit.InvitationAccepted, guestAddr))["joined"] != true {
			t.Error("invitation.accepted joined")
		}
		rc := details(findEntry(t, got, audit.MemberRoleChanged, ownerAddr))["changes"].(map[string]any)["role"].(map[string]any)
		if rc["from"] != "editor" || rc["to"] != "viewer" {
			t.Errorf("role change: %v", rc)
		}
		if findEntry(t, got, audit.APIKeyCreated, ownerAddr)["target"].(map[string]any)["label"] != "from-ui" {
			t.Error("dashboard key")
		}
		findEntry(t, got, audit.APIKeyRevoked, ownerAddr)
		findEntry(t, got, audit.MemberLeft, guestAddr)
	})

	t.Run("sign-ins and users", func(t *testing.T) {
		mine := e.a.auditEntries("actor=" + url.QueryEscape(ownerAddr))
		in := findEntry(t, mine, audit.LoginSucceeded, ownerAddr)
		if details(in)["method"] != "email_link" || in["ip"] != ownerIP || in["project_id"] != nil {
			t.Errorf("login: %v", in)
		}
		findEntry(t, mine, audit.Logout, ownerAddr)
		if details(findEntry(t, e.a.auditEntries("actor="+url.QueryEscape(guestAddr)), audit.LoginSucceeded, guestAddr))["method"] != "invitation" {
			t.Error("sign-in by invitation")
		}
		failed := false
		for _, x := range e.a.auditEntries("action=login.failed") {
			if x["ip"] == failIP && who(x) == "anonymous" && details(x)["method"] == "email_link" {
				failed = true
			}
		}
		if !failed {
			t.Error("failed sign-in link not recorded")
		}
		var adminIn, adminFailed bool
		for _, x := range e.a.auditEntries("") {
			at, _ := time.Parse(time.RFC3339Nano, x["at"].(string))
			if at.Before(start) || details(x)["method"] != "admin_token" {
				continue
			}
			adminIn = adminIn || (x["action"] == audit.LoginSucceeded && who(x) == "admin")
			adminFailed = adminFailed || (x["action"] == audit.LoginFailed && who(x) == "anonymous")
		}
		if !adminIn || !adminFailed {
			t.Errorf("admin token sign-ins: succeeded %v, failed %v", adminIn, adminFailed)
		}
		var userActions []string
		for _, x := range e.a.auditEntries("") {
			if x["target"].(map[string]any)["id"] == guestID && x["project_id"] == nil {
				userActions = append(userActions, x["action"].(string))
			}
		}
		for _, want := range []string{audit.UserCreated, audit.UserUpdated, audit.UserDisabled, audit.UserPlatformAdminGranted} {
			if !strings.Contains(strings.Join(userActions, " "), want) {
				t.Errorf("%s missing for the guest: %v", want, userActions)
			}
		}
	})

	t.Run("filters and pages", func(t *testing.T) {
		for _, x := range e.a.auditEntries("project_id=" + pid + "&action=" + audit.RouteDeleted) {
			if x["action"] != audit.RouteDeleted {
				t.Fatalf("action filter: %v", x["action"])
			}
		}
		for _, x := range e.a.auditEntries("project_id=" + pid + "&actor=admin") {
			if who(x) != "admin" {
				t.Fatalf("actor filter: %v", who(x))
			}
		}
		p1 := e.a.must(e.a.do("GET", "/v1/admin/audit?limit=2&project_id="+pid, adminToken, ""), 200)
		next, _ := p1.body["next_cursor"].(string)
		if next == "" {
			t.Fatal("no next page")
		}
		p2 := e.a.must(e.a.do("GET", "/v1/admin/audit?limit=2&project_id="+pid+"&cursor="+next, adminToken, ""), 200)
		if p2.body["items"].([]any)[0].(map[string]any)["id"] == p1.body["items"].([]any)[1].(map[string]any)["id"] {
			t.Fatal("page 2 repeats page 1")
		}
		e.a.must(e.a.do("GET", "/v1/admin/audit?action=nonsense", adminToken, ""), 400)
		e.a.must(e.a.do("GET", "/v1/admin/audit?project_id=nope", adminToken, ""), 400)
		e.a.must(e.a.do("GET", "/v1/admin/audit", key, ""), 401)
	})

	t.Run("activity pages", func(t *testing.T) {
		ob2 := e.browserFor(ownerAddr)
		_, page := ob2.send("GET", proj, nil)
		mustContain(t, page, `href="`+proj+`/activity"`)
		_, page = ob2.send("GET", proj+"/activity", nil)
		mustContain(t, page, "member.role_changed", guestAddr, "API key "+prefix+"…", ownerIP)
		_, page = ob2.send("GET", proj+"/activity?action=api_key.revoked", nil)
		if strings.Contains(page, "member.role_changed</td>") || !strings.Contains(page, "api_key.revoked</td>") {
			t.Error("action filter on the page")
		}
		_, page = ob2.send("GET", proj+"/activity?actor="+url.QueryEscape(guestAddr), nil)
		mustContain(t, page, "member.left")
		if strings.Contains(page, "member.role_changed</td>") {
			t.Error("actor filter on the page")
		}
		// Only owners and admins; the whole log only for admins.
		viewerAddr := uniqueEmail("viewer")
		e.a.must(e.a.setMember(pid, e.a.newUser(viewerAddr), "editor"), 201)
		vb := e.browserFor(viewerAddr)
		if s := vb.status("GET", proj+"/activity", nil); s != 404 {
			t.Errorf("editor: %d", s)
		}
		if s := ob2.status("GET", "/ui/activity", nil); s != 404 {
			t.Errorf("owner, all activity: %d", s)
		}
		_, page = admin.send("GET", "/ui/activity?project="+pid, nil)
		mustContain(t, page, slug, "project.created")
		_, page = admin.send("GET", "/ui/projects", nil)
		mustContain(t, page, `href="/ui/activity"`)
	})

	t.Run("no secrets", func(t *testing.T) {
		rows, err := e.pool.Query(context.Background(), `SELECT row_to_json(a)::text FROM core.audit_log a WHERE at >= $1`, start)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		n := 0
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			n++
			for _, secret := range secrets {
				if secret != "" && strings.Contains(s, secret) {
					t.Errorf("an entry holds a secret (%.6s…): %s", secret, s)
				}
			}
		}
		if n < 30 {
			t.Fatalf("only %d entries checked", n)
		}
	})
}

type noStorage struct{}

func (noStorage) Delete(context.Context, string) error { return nil }

func TestAuditLogIsAppendOnly(t *testing.T) {
	e := newLoginEnv(t)
	ctx := context.Background()
	label := "append-only-" + uuid.NewString()
	if err := audit.Record(ctx, e.pool, audit.Entry{Action: audit.UserUpdated, Target: audit.Target{Type: "user", Label: label}}); err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{
		`UPDATE core.audit_log SET action = 'logout' WHERE target_label = $1`,
		`DELETE FROM core.audit_log WHERE target_label = $1`,
	} {
		if _, err := e.pool.Exec(ctx, sql, label); err == nil || !strings.Contains(err.Error(), "append-only") {
			t.Errorf("%s: %v", sql, err)
		}
	}
	if _, err := e.pool.Exec(ctx, `TRUNCATE core.audit_log`); err == nil {
		t.Error("TRUNCATE allowed")
	}

	// Entries over 365 days old go with the retention job; younger ones stay.
	old := "old-" + uuid.NewString()
	if _, err := e.pool.Exec(ctx, `INSERT INTO core.audit_log (id, at, actor_kind, action, target_label)
		VALUES ($1, now() - interval '366 days', 'system', 'logout', $2)`, uuid.Must(uuid.NewV7()), old); err != nil {
		t.Fatal(err)
	}
	job := retention.New(e.pool, noStorage{}, slog.New(slog.NewTextHandler(io.Discard, nil)), retention.Options{})
	eventually(t, "retention run", func() bool { _, ran, err := job.RunOnce(ctx); return ran && err == nil })
	count := func(l string) (n int) {
		_ = e.pool.QueryRow(ctx, `SELECT count(*) FROM core.audit_log WHERE target_label = $1`, l).Scan(&n)
		return n
	}
	if count(old) != 0 || count(label) != 1 {
		t.Fatalf("after retention: old %d, young %d", count(old), count(label))
	}
}
