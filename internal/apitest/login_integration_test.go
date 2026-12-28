//go:build integration

package apitest

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"synapse/internal/dashboard"
	"synapse/internal/email"
	"synapse/internal/login"
	"synapse/internal/platform/dbtest"
	"synapse/internal/user"
)

// loginEnv is the admin API plus a dashboard with email sign-in, sending
// through a fake Resend.
type loginEnv struct {
	t    *testing.T
	a    *api
	svc  *login.Service
	mail *fakeResend
	pool *pgxpool.Pool
	ui   *browser
}

func newLoginEnv(t *testing.T) *loginEnv {
	pool := dbtest.Pool(t)
	mail := newFakeResend(t)
	svc := login.New(login.NewStore(pool), user.NewStore(pool),
		email.Resend{Client: mail.srv.Client(), BaseURL: mail.srv.URL, APIKey: "re_platform_key"},
		login.Options{PublicURL: "https://synapse.example.com/", From: "Synapse <login@example.com>",
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	ui := newDashboardWith(t, dbtest.DeadS3(t), dashboard.Options{AdminToken: adminToken, Login: svc, TrustProxyHeaders: true})
	e := &loginEnv{t: t, a: newAPI(t), svc: svc, mail: mail, pool: pool, ui: ui}
	e.from(randomIP())
	return e
}

// randomIP gives each test its own client address, so rate limits recorded
// by earlier runs don't apply.
func randomIP() string {
	b := uuid.New()
	return fmt.Sprintf("10.%d.%d.%d", b[0], b[1], b[2])
}

// from makes the browser's requests come from ip (through the trusted proxy).
func (e *loginEnv) from(ip string) {
	e.ui.headers = http.Header{"X-Forwarded-For": {"203.0.113.9, " + ip}}
}

var linkPattern = regexp.MustCompile(`https://synapse\.example\.com/ui/login/link\?token=([A-Za-z0-9_-]{43})`)

// emailsTo lists the sign-in links emailed to addr so far.
func (e *loginEnv) emailsTo(addr string) []string {
	e.svc.Wait()
	var links []string
	for _, r := range e.mail.requests() {
		if to, _ := r.body["to"].([]any); len(to) == 1 && to[0] == addr {
			if m := linkPattern.FindStringSubmatch(r.body["text"].(string)); m != nil {
				links = append(links, m[1])
			}
		}
	}
	return links
}

func (e *loginEnv) requestLink(addr string) (int, string) {
	e.t.Helper()
	res, page := e.ui.send("POST", "/ui/login/email", url.Values{"email": {addr}})
	return res.StatusCode, page
}

// signIn requests a link for addr and uses it; the browser keeps the session.
func (e *loginEnv) signIn(addr string) {
	e.t.Helper()
	e.requestLink(addr)
	links := e.emailsTo(addr)
	if len(links) == 0 {
		e.t.Fatalf("no sign-in email to %s", addr)
	}
	res, page := e.ui.send("POST", "/ui/login/link", url.Values{"token": {links[len(links)-1]}})
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/ui/projects" {
		e.t.Fatalf("sign in: %d %s", res.StatusCode, page)
	}
	e.ui.cookie = sessionCookie(e.t, res)
}

func sessionCookie(t *testing.T, res *http.Response) *http.Cookie {
	t.Helper()
	for _, c := range res.Cookies() {
		if c.Name == "synapse_session" {
			return c
		}
	}
	t.Fatal("no session cookie")
	return nil
}

var csrfPattern = regexp.MustCompile(`name="csrf" value="([0-9a-f]+)"`)

func (e *loginEnv) project(owner string) (id, slug string) {
	slug = "it-" + uuid.NewString()[:8]
	body := `{"slug":"` + slug + `","name":"` + slug + `"`
	if owner != "" {
		body += `,"owner_user_id":"` + owner + `"`
	}
	return e.a.must(e.a.do("POST", "/v1/admin/projects", adminToken, body+"}"), 201).str("id"), slug
}

func TestEmailSignIn(t *testing.T) {
	e := newLoginEnv(t)
	addr := uniqueEmail("ana")
	ana := e.a.newUser(addr)
	mine, mySlug := e.project(ana)
	other, otherSlug := e.project("")

	_, page := e.ui.send("GET", "/ui/login", nil)
	mustContain(t, page, `action="/ui/login/email"`, "Email me a sign-in link", "Sign in with the admin token")

	// The answer is the same for a known address, an unknown one, and a disabled user.
	status, known := e.requestLink(strings.ToUpper(addr))
	if status != 200 {
		t.Fatalf("request link: %d", status)
	}
	mustContain(t, known, "If that address has an account, a sign-in link is on its way.")
	_, unknown := e.requestLink(uniqueEmail("nobody"))
	off := e.a.newUser(uniqueEmail("off"))
	offAddr := e.a.must(e.a.do("PATCH", "/v1/admin/users/"+off, adminToken, `{"disabled":true}`), 200).str("email")
	_, disabled := e.requestLink(offAddr)
	if unknown != known || disabled != known {
		t.Fatal("the page differs between known, unknown and disabled addresses")
	}
	if status, page := e.requestLink("not an address"); status != 422 || !strings.Contains(page, "Enter an email address") {
		t.Fatalf("bad address: %d", status)
	}

	// One email, from the configured sender, through the platform account.
	links := e.emailsTo(addr)
	if len(links) != 1 || len(e.emailsTo(offAddr)) != 0 {
		t.Fatalf("emails: %d to ana, %d to the disabled user", len(links), len(e.emailsTo(offAddr)))
	}
	for _, r := range e.mail.requests() {
		if r.auth != "Bearer re_platform_key" || r.body["from"] != "Synapse <login@example.com>" || r.body["subject"] != "Sign in to Synapse" {
			t.Fatalf("email request: %s %v", r.auth, r.body)
		}
	}
	token := links[0]

	// Only hashes are stored.
	var stored int
	h := sha256.Sum256([]byte(token))
	_ = e.pool.QueryRow(context.Background(), `SELECT count(*) FROM core.login_links WHERE token_hash = $1`, h[:]).Scan(&stored)
	if stored != 1 {
		t.Fatalf("link hash rows: %d", stored)
	}

	// Opening the link only shows a button; it doesn't use the link up.
	res, page := e.ui.send("GET", "/ui/login/link?token="+token, nil)
	if res.StatusCode != 200 || len(res.Cookies()) != 0 {
		t.Fatalf("link page: %d %v", res.StatusCode, res.Cookies())
	}
	mustContain(t, page, `action="/ui/login/link"`, `value="`+token+`"`)

	res, _ = e.ui.send("POST", "/ui/login/link", url.Values{"token": {token}})
	if res.StatusCode != http.StatusSeeOther {
		t.Fatalf("sign in: %d", res.StatusCode)
	}
	c := sessionCookie(t, res)
	if !strings.HasPrefix(c.Value, "u.") || !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Path != "/ui" {
		t.Fatalf("cookie: %+v", c)
	}
	sh := sha256.Sum256([]byte(strings.TrimPrefix(c.Value, "u.")))
	_ = e.pool.QueryRow(context.Background(), `SELECT count(*) FROM core.sessions WHERE id_hash = $1`, sh[:]).Scan(&stored)
	if stored != 1 {
		t.Fatalf("session hash rows: %d", stored)
	}

	// A link works once.
	if res, page := e.ui.send("POST", "/ui/login/link", url.Values{"token": {token}}); res.StatusCode != 400 ||
		!strings.Contains(page, "expired or was already used") {
		t.Fatalf("second use: %d", res.StatusCode)
	}
	for _, bad := range []string{"", "nonsense", strings.Repeat("A", 43)} {
		if res, _ := e.ui.send("POST", "/ui/login/link", url.Values{"token": {bad}}); res.StatusCode != 400 {
			t.Errorf("token %q: %d", bad, res.StatusCode)
		}
	}

	// Signed in: only the user's own projects; another project is a 404.
	e.ui.cookie = c
	_, page = e.ui.send("GET", "/ui/projects", nil)
	mustContain(t, page, mySlug, addr)
	if strings.Contains(page, otherSlug) {
		t.Fatal("a user sees a project they don't belong to")
	}
	if res, _ := e.ui.send("GET", "/ui/projects/"+mine, nil); res.StatusCode != 200 {
		t.Fatalf("own project: %d", res.StatusCode)
	}
	for _, path := range []string{"/ui/projects/" + other, "/ui/projects/" + other + "/events/" + uuid.NewString(),
		"/ui/projects/" + other + "/exports/" + uuid.NewString() + "/download"} {
		if res, _ := e.ui.send("GET", path, nil); res.StatusCode != 404 {
			t.Errorf("%s: %d", path, res.StatusCode)
		}
	}

	// Logging out needs the page's CSRF token, and ends the session for good.
	if res, _ := e.ui.send("POST", "/ui/logout", url.Values{}); res.StatusCode != http.StatusForbidden {
		t.Fatalf("logout without csrf: %d", res.StatusCode)
	}
	csrf := csrfPattern.FindStringSubmatch(page)[1]
	if res, _ := e.ui.send("POST", "/ui/logout", url.Values{"csrf": {csrf}}); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("logout: %d", res.StatusCode)
	}
	if res, _ := e.ui.send("GET", "/ui/projects", nil); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("old cookie after logout: %d", res.StatusCode)
	}
}

func TestSignInLinkExpires(t *testing.T) {
	e := newLoginEnv(t)
	addr := uniqueEmail("ana")
	e.a.newUser(addr)
	e.requestLink(addr)
	token := e.emailsTo(addr)[0]
	h := sha256.Sum256([]byte(token))
	// Its 15 minutes are over.
	if _, err := e.pool.Exec(context.Background(), `UPDATE core.login_links SET expires_at = now() - interval '1 second' WHERE token_hash = $1`, h[:]); err != nil {
		t.Fatal(err)
	}
	if res, _ := e.ui.send("POST", "/ui/login/link", url.Values{"token": {token}}); res.StatusCode != 400 {
		t.Fatalf("expired link: %d", res.StatusCode)
	}
	// A fresh link is valid for 15 minutes.
	e.requestLink(addr)
	links := e.emailsTo(addr)
	h = sha256.Sum256([]byte(links[len(links)-1]))
	var ttl time.Duration
	_ = e.pool.QueryRow(context.Background(), `SELECT extract(epoch FROM expires_at - created_at)::bigint * 1000000000 FROM core.login_links WHERE token_hash = $1`, h[:]).Scan(&ttl)
	if ttl != 15*time.Minute {
		t.Fatalf("link lifetime %v", ttl)
	}
}

func TestSessionLifetime(t *testing.T) {
	e := newLoginEnv(t)
	addr := uniqueEmail("ana")
	e.a.newUser(addr)
	e.signIn(addr)
	h := sha256.Sum256([]byte(strings.TrimPrefix(e.ui.cookie.Value, "u.")))
	expiry := func() (exp, max time.Time) {
		_ = e.pool.QueryRow(context.Background(), `SELECT expires_at, max_expires_at FROM core.sessions WHERE id_hash = $1`, h[:]).Scan(&exp, &max)
		return
	}
	exp, max := expiry()
	if d := time.Until(exp); d < 11*time.Hour || d > 12*time.Hour+time.Minute {
		t.Fatalf("idle expiry in %v", d)
	}
	if d := time.Until(max); d < 7*24*time.Hour-time.Hour || d > 7*24*time.Hour+time.Minute {
		t.Fatalf("max expiry in %v", d)
	}

	// Using the session moves its expiry forward…
	_, _ = e.pool.Exec(context.Background(), `UPDATE core.sessions SET expires_at = now() + interval '1 minute' WHERE id_hash = $1`, h[:])
	if res, _ := e.ui.send("GET", "/ui/projects", nil); res.StatusCode != 200 {
		t.Fatalf("page: %d", res.StatusCode)
	}
	if exp, _ := expiry(); time.Until(exp) < 11*time.Hour {
		t.Fatalf("not extended: %v", time.Until(exp))
	}
	// …but never past the maximum.
	_, _ = e.pool.Exec(context.Background(), `UPDATE core.sessions SET max_expires_at = now() + interval '1 minute' WHERE id_hash = $1`, h[:])
	e.ui.send("GET", "/ui/projects", nil)
	if exp, max := expiry(); exp.After(max) {
		t.Fatalf("expiry %v after max %v", exp, max)
	}
	// An expired session is gone.
	_, _ = e.pool.Exec(context.Background(), `UPDATE core.sessions SET expires_at = now() - interval '1 second' WHERE id_hash = $1`, h[:])
	if res, _ := e.ui.send("GET", "/ui/projects", nil); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("expired session: %d", res.StatusCode)
	}
}

func TestDisablingAUserSignsThemOut(t *testing.T) {
	e := newLoginEnv(t)
	addr := uniqueEmail("ana")
	ana := e.a.newUser(addr)
	e.signIn(addr)
	// A second browser, and an unused link.
	session1 := e.ui.cookie
	e.signIn(addr)
	e.requestLink(addr)
	links := e.emailsTo(addr)
	unused := links[len(links)-1]

	e.a.must(e.a.do("PATCH", "/v1/admin/users/"+ana, adminToken, `{"disabled":true}`), 200)
	e.a.must(e.a.do("PATCH", "/v1/admin/users/"+ana, adminToken, `{"disabled":false}`), 200)
	for _, c := range []*http.Cookie{session1, e.ui.cookie} {
		e.ui.cookie = c
		if res, _ := e.ui.send("GET", "/ui/projects", nil); res.StatusCode != http.StatusSeeOther {
			t.Fatalf("session survived disabling: %d", res.StatusCode)
		}
	}
	if res, _ := e.ui.send("POST", "/ui/login/link", url.Values{"token": {unused}}); res.StatusCode != 400 {
		t.Fatalf("link survived disabling: %d", res.StatusCode)
	}
	// Signing in again works.
	e.signIn(addr)
}

func TestPlatformAdminSeesEveryProject(t *testing.T) {
	e := newLoginEnv(t)
	addr := uniqueEmail("root")
	id := e.a.newUser(addr)
	e.a.must(e.a.do("PATCH", "/v1/admin/users/"+id, adminToken, `{"platform_admin":true}`), 200)
	other, otherSlug := e.project("")
	e.signIn(addr)
	_, page := e.ui.send("GET", "/ui/projects", nil)
	mustContain(t, page, otherSlug)
	if res, _ := e.ui.send("GET", "/ui/projects/"+other, nil); res.StatusCode != 200 {
		t.Fatalf("platform admin: %d", res.StatusCode)
	}
}

func TestSignInRateLimits(t *testing.T) {
	e := newLoginEnv(t)
	addr := uniqueEmail("ana")
	e.a.newUser(addr)

	// 5 links per address per hour, from any IP address.
	for i := range 6 {
		e.from(randomIP())
		if status, page := e.requestLink(addr); status != 200 || !strings.Contains(page, "is on its way") {
			t.Fatalf("request %d: %d", i+1, status)
		}
	}
	if n := len(e.emailsTo(addr)); n != 5 {
		t.Fatalf("%d emails, want 5", n)
	}

	// 20 requests per IP address per hour, whatever the addresses.
	other := uniqueEmail("bo")
	e.a.newUser(other)
	ip := randomIP()
	e.from(ip)
	for range 20 {
		e.requestLink(uniqueEmail("nobody"))
	}
	if status, page := e.requestLink(other); status != 200 || !strings.Contains(page, "is on its way") {
		t.Fatalf("over the IP limit: %d", status)
	}
	if n := len(e.emailsTo(other)); n != 0 {
		t.Fatalf("over the IP limit, %d emails sent", n)
	}
	e.from(randomIP())
	e.requestLink(other)
	if n := len(e.emailsTo(other)); n != 1 {
		t.Fatalf("from another IP address: %d emails", n)
	}
}

func TestDashboardFormsRefuseOtherSites(t *testing.T) {
	e := newLoginEnv(t)
	for _, h := range []http.Header{{"Sec-Fetch-Site": {"cross-site"}}, {"Origin": {"https://evil.example"}}} {
		e.ui.headers = h
		for _, path := range []string{"/ui/login", "/ui/login/email", "/ui/login/link", "/ui/logout"} {
			if res, _ := e.ui.send("POST", path, url.Values{"email": {"a@example.com"}}); res.StatusCode != http.StatusForbidden {
				t.Errorf("%s with %v: %d", path, h, res.StatusCode)
			}
		}
	}
	// The same site is fine.
	e.ui.headers = http.Header{"Sec-Fetch-Site": {"same-origin"}}
	if res, _ := e.ui.send("POST", "/ui/login/email", url.Values{"email": {uniqueEmail("x")}}); res.StatusCode != 200 {
		t.Fatalf("same origin: %d", res.StatusCode)
	}
}

func TestNoEmailSignInConfigured(t *testing.T) {
	b := newDashboard(t, dbtest.DeadS3(t))
	_, page := b.send("GET", "/ui/login", nil)
	mustContain(t, page, "Signing in by email isn't set up on this server")
	if strings.Contains(page, `action="/ui/login/email"`) {
		t.Fatal("email form shown without email sign-in")
	}
	for _, path := range []string{"/ui/login/email", "/ui/login/link"} {
		if res, _ := b.send("POST", path, url.Values{}); res.StatusCode != 404 {
			t.Errorf("%s: %d", path, res.StatusCode)
		}
	}
	// A user cookie means nothing without email sign-in.
	b.cookie = &http.Cookie{Name: "synapse_session", Value: "u." + strings.Repeat("A", 43)}
	if res, _ := b.send("GET", "/ui/projects", nil); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("user cookie without email sign-in: %d", res.StatusCode)
	}
}
