//go:build integration

package apitest

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"synapse/internal/audit"
	"synapse/internal/connection"
	"synapse/internal/dashboard"
	"synapse/internal/delivery"
	"synapse/internal/export"
	"synapse/internal/monitor"
	"synapse/internal/platform/dbtest"
	"synapse/internal/project"
	"synapse/internal/user"
)

type browser struct {
	t       *testing.T
	srv     *httptest.Server
	cookie  *http.Cookie
	headers http.Header // sent with every request
}

func newDashboard(t *testing.T, storage export.Storage) *browser {
	return newDashboardWith(t, storage, dashboard.Options{AdminToken: adminToken})
}

func newDashboardWith(t *testing.T, storage export.Storage, o dashboard.Options) *browser {
	pool := dbtest.Pool(t)
	ui, err := dashboard.New(dashboard.Services{
		Projects: project.NewStore(pool), Connections: connection.NewStore(pool), Monitor: monitor.NewStore(pool),
		Exports: export.NewRepo(pool), Storage: storage, Users: user.NewStore(pool), Deliveries: delivery.NewRepo(pool), Audit: audit.NewStore(pool),
	}, o)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	ui.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &browser{t: t, srv: srv}
}

// get fetches a page without following redirects.
func (b *browser) send(method, path string, form url.Values) (*http.Response, string) {
	b.t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, _ := http.NewRequest(method, b.srv.URL+path, body)
	for k, v := range b.headers {
		req.Header[k] = v
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if b.cookie != nil {
		req.AddCookie(b.cookie)
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return res, string(raw)
}

func (b *browser) login() {
	b.t.Helper()
	res, _ := b.send("POST", "/ui/login", url.Values{"token": {adminToken}, "next": {"/ui/projects"}})
	if res.StatusCode != http.StatusSeeOther {
		b.t.Fatalf("login: %d", res.StatusCode)
	}
	for _, c := range res.Cookies() {
		if c.Name == "synapse_session" {
			b.cookie = c
		}
	}
	if b.cookie == nil {
		b.t.Fatal("login set no session cookie")
	}
}

func mustContain(t *testing.T, page string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(page, w) {
			t.Fatalf("page does not contain %q:\n%.2000s", w, page)
		}
	}
}

func TestDashboardLogin(t *testing.T) {
	b := newDashboard(t, dbtest.DeadS3(t))

	res, _ := b.send("GET", "/ui/projects?x=1", nil)
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/ui/login?next=%2Fui%2Fprojects%3Fx%3D1" {
		t.Fatalf("anonymous: %d %s", res.StatusCode, res.Header.Get("Location"))
	}

	res, page := b.send("POST", "/ui/login", url.Values{"token": {"wrong"}})
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong token: %d", res.StatusCode)
	}
	mustContain(t, page, "That token is not the admin token.")

	// After login, the page asked for originally; an outside next is ignored.
	res, _ = b.send("POST", "/ui/login", url.Values{"token": {adminToken}, "next": {"https://evil.example/"}})
	if res.Header.Get("Location") != "/ui/projects" {
		t.Fatalf("open redirect: %s", res.Header.Get("Location"))
	}
	b.login()
	res, _ = b.send("GET", "/ui/projects", nil)
	if res.StatusCode != 200 || !strings.Contains(res.Header.Get("Content-Security-Policy"), "default-src 'none'") ||
		res.Header.Get("X-Frame-Options") != "DENY" || res.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("projects page: %d %v", res.StatusCode, res.Header)
	}

	if res, _ := b.send("POST", "/ui/logout", url.Values{}); res.StatusCode != http.StatusForbidden {
		t.Fatalf("logout without the csrf token: %d", res.StatusCode)
	}
	_, page = b.send("GET", "/ui/projects", nil)
	res, _ = b.send("POST", "/ui/logout", url.Values{"csrf": {csrfPattern.FindStringSubmatch(page)[1]}})
	if res.StatusCode != http.StatusSeeOther {
		t.Fatalf("logout: %d", res.StatusCode)
	}
	cleared := false
	for _, c := range res.Cookies() {
		cleared = cleared || (c.Name == "synapse_session" && c.MaxAge < 0)
	}
	if !cleared {
		t.Fatalf("logout kept the cookie: %v", res.Cookies())
	}
	b.cookie = nil
	if res, _ := b.send("GET", "/ui/projects", nil); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("after logout: %d", res.StatusCode)
	}
}

func TestDashboardPages(t *testing.T) {
	a := newAPI(t)
	key := a.newProjectKey()
	p := a.must(a.do("GET", "/v1/project", key, ""), 200)
	pid := p.str("id")

	rcv := newReceiver(t)
	rcv.status.Store(503)
	a.setupRoute(key, rcv, 1, "")
	a.startWorkers()
	failed := a.must(a.do("POST", "/v1/events", key,
		`{"type":"app.order.created","payload":{"note":"<script>alert(1)</script>","total":10}}`), 202).str("event_id")
	eventually(t, "event failed", func() bool { return a.eventStatus(failed) == "failed" })

	b := newDashboard(t, dbtest.DeadS3(t))
	b.login()

	_, page := b.send("GET", "/ui/projects", nil)
	mustContain(t, page, "/ui/projects/"+pid, p.str("slug"))

	res, page := b.send("GET", "/ui/projects/"+pid, nil)
	if res.StatusCode != 200 {
		t.Fatalf("project page: %d", res.StatusCode)
	}
	mustContain(t, page, "app.order.created", "/ui/projects/"+pid+"/events/"+failed,
		`badge s-degraded`, "HTTP 503 Service Unavailable", "http_out") // one failure: degraded, not down

	_, page = b.send("GET", "/ui/projects/"+pid+"?status=delivered", nil)
	mustContain(t, page, "No events match.")
	_, page = b.send("GET", "/ui/projects/"+pid+"?type=Bad+Type", nil)
	mustContain(t, page, "Event type must be")

	// Event detail: payload shown escaped, never as live markup.
	res, page = b.send("GET", "/ui/projects/"+pid+"/events/"+failed, nil)
	if res.StatusCode != 200 {
		t.Fatalf("event page: %d", res.StatusCode)
	}
	mustContain(t, page, "&lt;script&gt;alert(1)&lt;/script&gt;", "retryable_error", "from receiver")
	if strings.Contains(page, "<script>alert") {
		t.Fatal("payload rendered as live HTML")
	}

	for _, path := range []string{
		"/ui/projects/" + "00000000-0000-0000-0000-000000000000",
		"/ui/projects/not-a-uuid",
		"/ui/projects/" + pid + "/events/" + "00000000-0000-0000-0000-000000000000",
	} {
		if res, _ := b.send("GET", path, nil); res.StatusCode != 404 {
			t.Errorf("%s: %d", path, res.StatusCode)
		}
	}
}

func TestDashboardDownloadsExport(t *testing.T) {
	store := dbtest.S3(t)
	a := newAPI(t)
	key := a.newProjectKey()
	pid := a.must(a.do("GET", "/v1/project", key, ""), 200).str("id")
	a.must(a.do("POST", "/v1/events", key, `{"type":"app.x","payload":{"v":"dashboard"}}`), 202)

	srv := exportAPI(t, store, 0)
	startExportWorker(t, store)
	_, created, _, _ := call(t, srv, "POST", "/v1/exports", key, `{"format":"csv","query":{},"fields":["payload.v"]}`)
	id := created["export_id"].(string)
	waitExport(t, srv, key, id, "succeeded")

	b := newDashboard(t, store)
	b.login()
	_, page := b.send("GET", "/ui/projects/"+pid, nil)
	mustContain(t, page, "/ui/projects/"+pid+"/exports/"+id+"/download")

	res, body := b.send("GET", "/ui/projects/"+pid+"/exports/"+id+"/download", nil)
	if res.StatusCode != 200 || !strings.Contains(body, "dashboard") || !strings.Contains(res.Header.Get("Content-Disposition"), ".csv") {
		t.Fatalf("download: %d %q %v", res.StatusCode, body, res.Header)
	}
}
