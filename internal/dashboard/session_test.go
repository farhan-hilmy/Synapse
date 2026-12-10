package dashboard

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func cookieFrom(t *testing.T, rec *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	for _, c := range rec.Result().Cookies() {
		if c.Name == cookieName {
			return c
		}
	}
	t.Fatal("no session cookie set")
	return nil
}

func TestSessionRoundTrip(t *testing.T) {
	s := newSessions(strings.Repeat("a", 32))
	now := time.Unix(1_800_000_000, 0)
	rec := httptest.NewRecorder()
	s.issue(rec, httptest.NewRequest("POST", "/ui/login", nil), now)
	c := cookieFrom(t, rec)
	if !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Path != "/ui" {
		t.Fatalf("cookie attributes: %+v", c)
	}

	req := httptest.NewRequest("GET", "/ui/projects", nil)
	req.AddCookie(c)
	if !s.valid(req, now.Add(time.Hour)) {
		t.Fatal("fresh session rejected")
	}
	if s.valid(req, now.Add(sessionTTL+time.Second)) {
		t.Fatal("expired session accepted")
	}
	if newSessions(strings.Repeat("b", 32)).valid(req, now) {
		t.Fatal("session survived an admin token change")
	}
}

func TestSessionRejectsForgery(t *testing.T) {
	s := newSessions(strings.Repeat("a", 32))
	now := time.Unix(1_800_000_000, 0)
	far := strconv.FormatInt(now.Add(365*24*time.Hour).Unix(), 10)
	good := s.sign(now.Add(time.Hour).Unix())
	for _, v := range []string{"", "garbage", far + "." + good, far + ".", "x." + good} {
		req := httptest.NewRequest("GET", "/ui/projects", nil)
		req.AddCookie(&http.Cookie{Name: cookieName, Value: v})
		if s.valid(req, now) {
			t.Errorf("cookie %q accepted", v)
		}
	}
}

func TestTokenMatches(t *testing.T) {
	s := newSessions("the-admin-token-0123456789abcdefgh")
	if !s.tokenMatches("the-admin-token-0123456789abcdefgh") || s.tokenMatches("the-admin-token") || s.tokenMatches("") {
		t.Fatal("token comparison is wrong")
	}
}

func TestSafeNext(t *testing.T) {
	cases := map[string]string{
		"/ui/projects/x?type=a":  "/ui/projects/x?type=a",
		"":                       "/ui/projects",
		"https://evil.example":   "/ui/projects",
		"//evil.example/ui/":     "/ui/projects",
		"/ui/\\evil":             "/ui/projects",
		"/v1/admin/projects":     "/ui/projects",
		"/ui/x\r\nSet-Cookie: a": "/ui/projects",
	}
	for in, want := range cases {
		if got := safeNext(in); got != want {
			t.Errorf("safeNext(%q) = %q, want %q", in, got, want)
		}
	}
}
