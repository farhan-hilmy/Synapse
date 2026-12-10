package dashboard

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	cookieName = "synapse_session"
	sessionTTL = 12 * time.Hour
)

// sessions issues and checks login cookies. A cookie is
// "<expiry unix>.<hex hmac>", signed with a key derived from the admin token:
// nothing is stored server-side, and changing the token logs everyone out.
type sessions struct {
	key        []byte
	adminToken []byte
}

func newSessions(adminToken string) sessions {
	k := sha256.Sum256([]byte("synapse-dashboard-session:" + adminToken))
	return sessions{key: k[:], adminToken: []byte(adminToken)}
}

func (s sessions) sign(expiry int64) string {
	mac := hmac.New(sha256.New, s.key)
	mac.Write([]byte(strconv.FormatInt(expiry, 10)))
	return hex.EncodeToString(mac.Sum(nil))
}

// tokenMatches compares a submitted admin token in constant time.
func (s sessions) tokenMatches(token string) bool {
	a, b := sha256.Sum256([]byte(token)), sha256.Sum256(s.adminToken)
	return hmac.Equal(a[:], b[:])
}

func (s sessions) issue(w http.ResponseWriter, r *http.Request, now time.Time) {
	exp := now.Add(sessionTTL).Unix()
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: strconv.FormatInt(exp, 10) + "." + s.sign(exp),
		Path: "/ui", MaxAge: int(sessionTTL.Seconds()),
		HttpOnly: true, Secure: r.TLS != nil, SameSite: http.SameSiteStrictMode,
	})
}

func (s sessions) clear(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/ui", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode})
}

func (s sessions) valid(r *http.Request, now time.Time) bool {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return false
	}
	expStr, sig, ok := strings.Cut(c.Value, ".")
	if !ok {
		return false
	}
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || now.Unix() >= exp {
		return false
	}
	return hmac.Equal([]byte(sig), []byte(s.sign(exp)))
}

// safeNext keeps a post-login redirect inside the dashboard, so the login
// page can't be used to send people elsewhere (open redirect).
func safeNext(next string) string {
	if strings.HasPrefix(next, "/ui/") && !strings.HasPrefix(next, "//") && !strings.ContainsAny(next, "\\\r\n") {
		return next
	}
	return "/ui/projects"
}
