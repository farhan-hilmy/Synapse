package dashboard

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"synapse/internal/login"
)

const (
	cookieName = "synapse_session"
	sessionTTL = 12 * time.Hour // admin-token sessions
	userPrefix = "u."           // a user session's cookie is "u.<session token>"
)

// sessions issues and checks login cookies. There are two kinds:
//
//   - Admin token: "<expiry unix>.<hex hmac>", signed with a key derived from
//     the admin token. Nothing is stored server-side, and changing the token
//     logs everyone out.
//   - User (email link): "u.<token>", a server-side session in package login.
type sessions struct {
	key        []byte
	adminToken []byte
	login      *login.Service // nil when email sign-in is off
	secure     bool           // always set Secure (Synapse is behind HTTPS)
}

func newSessions(adminToken string) sessions {
	k := sha256.Sum256([]byte("synapse-dashboard-session:" + adminToken))
	return sessions{key: k[:], adminToken: []byte(adminToken)}
}

func (s sessions) mac(msg string) string {
	m := hmac.New(sha256.New, s.key)
	m.Write([]byte(msg))
	return hex.EncodeToString(m.Sum(nil))
}

func (s sessions) sign(expiry int64) string { return s.mac(strconv.FormatInt(expiry, 10)) }

// tokenMatches compares a submitted admin token in constant time.
func (s sessions) tokenMatches(token string) bool {
	a, b := sha256.Sum256([]byte(token)), sha256.Sum256(s.adminToken)
	return hmac.Equal(a[:], b[:])
}

func (s sessions) setCookie(w http.ResponseWriter, r *http.Request, value string, maxAge time.Duration) {
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: value, Path: "/ui", MaxAge: int(maxAge.Seconds()),
		HttpOnly: true, Secure: s.secure || r.TLS != nil, SameSite: http.SameSiteStrictMode,
	})
}

// issue starts an admin-token session.
func (s sessions) issue(w http.ResponseWriter, r *http.Request, now time.Time) {
	exp := now.Add(sessionTTL).Unix()
	s.setCookie(w, r, strconv.FormatInt(exp, 10)+"."+s.sign(exp), sessionTTL)
}

// issueUser sets the cookie of a user session. The server ends it after 12
// idle hours; the cookie lasts as long as a session can.
func (s sessions) issueUser(w http.ResponseWriter, r *http.Request, token string) {
	s.setCookie(w, r, userPrefix+token, s.login.MaxTTL())
}

func (s sessions) clear(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/ui", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode})
}

// valid checks an admin-token session.
func (s sessions) valid(r *http.Request, now time.Time) bool {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return false
	}
	return s.validAdmin(c.Value, now)
}

func (s sessions) validAdmin(value string, now time.Time) bool {
	expStr, sig, ok := strings.Cut(value, ".")
	if !ok {
		return false
	}
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || now.Unix() >= exp {
		return false
	}
	return hmac.Equal([]byte(sig), []byte(s.sign(exp)))
}

// principal is who is signed in.
type principal struct {
	admin bool           // signed in with the admin token
	user  *login.Session // signed in with an email link
	csrf  string         // the token every form POST must carry
	raw   string         // the cookie's value
}

// seesEverything: the admin token and platform admins see every project.
func (p principal) seesEverything() bool { return p.admin || (p.user != nil && p.user.PlatformAdmin) }

func (p principal) name() string {
	switch {
	case p.user != nil && p.user.Name != "":
		return p.user.Name + " (" + p.user.Email + ")"
	case p.user != nil:
		return p.user.Email
	}
	return "Admin"
}

// resolve finds the session of the request, if any. A user session is kept alive by it.
func (s sessions) resolve(r *http.Request, now time.Time) (principal, bool, error) {
	c, err := r.Cookie(cookieName)
	if err != nil || c.Value == "" {
		return principal{}, false, nil
	}
	p := principal{raw: c.Value, csrf: s.mac("csrf:" + c.Value)}
	if token, ok := strings.CutPrefix(c.Value, userPrefix); ok {
		if s.login == nil {
			return principal{}, false, nil
		}
		sess, err := s.login.Session(r.Context(), token)
		if errors.Is(err, login.ErrNoSession) {
			return principal{}, false, nil
		}
		if err != nil {
			return principal{}, false, err
		}
		p.user = &sess
		return p, true, nil
	}
	if !s.validAdmin(c.Value, now) {
		return principal{}, false, nil
	}
	p.admin = true
	return p, true, nil
}

// csrfOK checks the form's CSRF token against the session's, in constant time.
func (p principal) csrfOK(r *http.Request) bool {
	return hmac.Equal([]byte(r.PostForm.Get("csrf")), []byte(p.csrf))
}

type principalKey struct{}

func withPrincipal(ctx context.Context, p principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

func principalFrom(ctx context.Context) principal {
	p, _ := ctx.Value(principalKey{}).(principal)
	return p
}

// clientIP is the caller's address: the last X-Forwarded-For entry when
// Synapse is behind a trusted reverse proxy, otherwise the connection's.
func clientIP(r *http.Request, trustProxy bool) string {
	if trustProxy {
		if xff := r.Header.Values("X-Forwarded-For"); len(xff) > 0 {
			parts := strings.Split(xff[len(xff)-1], ",")
			if ip := strings.TrimSpace(parts[len(parts)-1]); net.ParseIP(ip) != nil {
				return ip
			}
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// safeNext keeps a post-login redirect inside the dashboard, so the login
// page can't be used to send people elsewhere (open redirect).
func safeNext(next string) string {
	if strings.HasPrefix(next, "/ui/") && !strings.HasPrefix(next, "//") && !strings.ContainsAny(next, "\\\r\n") {
		return next
	}
	return "/ui/projects"
}
