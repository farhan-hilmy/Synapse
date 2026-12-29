// Package dashboard serves a small read-only web UI at /ui for inspecting
// integration activity (ARCHITECTURE.md §9). Pages are server-rendered with
// html/template and embedded in the binary; there is no JavaScript. Every
// number comes from the same services as the API: this package has no SQL.
// People sign in with the admin token, or as a user with an emailed link
// (package login); users see only the projects they are members of.
package dashboard

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"synapse/internal/access"
	"synapse/internal/audit"
	"synapse/internal/connection"
	"synapse/internal/delivery"
	"synapse/internal/export"
	"synapse/internal/login"
	"synapse/internal/monitor"
	"synapse/internal/platform/httpx"
	"synapse/internal/project"
	"synapse/internal/user"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

// Services are what the pages read from.
type Services struct {
	Projects    *project.Store
	Connections *connection.Store
	Monitor     *monitor.Store
	Exports     *export.Repo
	Storage     export.Storage
	Users       *user.Store    // memberships: which projects a user sees, with which role
	Deliveries  *delivery.Repo // retrying dead deliveries
	Audit       *audit.Store   // the Activity pages, and admin-token sign-ins
}

// Options configure sign-in and actions.
type Options struct {
	AdminToken        string
	Login             *login.Service // email link sign-in; nil turns it off
	SecureCookies     bool           // set Secure on cookies (Synapse is reached over HTTPS)
	TrustProxyHeaders bool           // take the client's address from X-Forwarded-For
	ExportMaxRows     int            // the same limit as the API's; 0 = export.DefaultMaxRows
}

// Handler serves /ui.
type Handler struct {
	svc           Services
	sessions      sessions
	trustProxy    bool
	exportMaxRows int
	pages         map[string]*template.Template
	now           func() time.Time
}

func New(svc Services, o Options) (*Handler, error) {
	pages := map[string]*template.Template{}
	for _, name := range []string{"login", "link", "projects", "project", "event", "members", "keys", "revoke", "invite", "activity"} {
		t, err := template.New("layout").Funcs(funcs).ParseFS(templateFS, "templates/layout.html", "templates/"+name+".html")
		if err != nil {
			return nil, fmt.Errorf("parse %s template: %w", name, err)
		}
		pages[name] = t
	}
	s := newSessions(o.AdminToken)
	s.login, s.secure = o.Login, o.SecureCookies
	if o.ExportMaxRows <= 0 {
		o.ExportMaxRows = export.DefaultMaxRows
	}
	return &Handler{svc: svc, sessions: s, trustProxy: o.TrustProxyHeaders, exportMaxRows: o.ExportMaxRows,
		pages: pages, now: time.Now}, nil
}

func (h *Handler) Register(mux httpx.Router) {
	static, _ := fs.Sub(staticFS, "static")
	// Every form POST is refused when a browser says it comes from another
	// site (Sec-Fetch-Site, or Origin against Host): no cross-site request
	// forgery, including of the sign-in forms. Signed-in forms also carry a
	// per-session token (csrf).
	cop := http.NewCrossOriginProtection()
	post := func(fn http.HandlerFunc) http.Handler { return secure(cop.Handler(fn)) }
	mux.Handle("GET /ui/static/", secure(http.StripPrefix("/ui/static/", http.FileServerFS(static))))
	mux.Handle("GET /ui/login", secure(http.HandlerFunc(h.loginPage)))
	mux.Handle("POST /ui/login", post(h.login))
	mux.Handle("POST /ui/login/email", post(h.requestLink))
	mux.Handle("GET /ui/login/link", secure(http.HandlerFunc(h.linkPage)))
	mux.Handle("POST /ui/login/link", post(h.useLink))
	mux.Handle("POST /ui/logout", post(h.logout))
	mux.Handle("GET /ui/{$}", secure(h.auth(http.RedirectHandler("/ui/projects", http.StatusFound))))
	mux.Handle("GET /ui", http.RedirectHandler("/ui/projects", http.StatusFound))
	mux.Handle("GET /ui/projects", secure(h.auth(h.page(h.projects))))
	mux.Handle("GET /ui/projects/{pid}", secure(h.auth(h.page(h.project))))
	mux.Handle("GET /ui/projects/{pid}/events/{id}", secure(h.auth(h.page(h.event))))
	mux.Handle("GET /ui/projects/{pid}/exports/{id}/download", secure(h.auth(http.HandlerFunc(h.download))))
	// Actions: signed in, same site, the session's CSRF token, and a role that allows it.
	act := func(fn http.HandlerFunc) http.Handler { return secure(cop.Handler(h.auth(h.csrf(fn)))) }
	mux.Handle("POST /ui/projects/{pid}/events/{eid}/deliveries/{id}/retry", act(h.retry))
	mux.Handle("POST /ui/projects/{pid}/exports", act(h.requestExport))
	// Members, invitations and API keys (owners).
	mux.Handle("GET /ui/projects/{pid}/members", secure(h.auth(h.page(h.members))))
	mux.Handle("POST /ui/projects/{pid}/members/{uid}/role", act(h.setRole))
	mux.Handle("POST /ui/projects/{pid}/members/{uid}/remove", act(h.removeMember))
	mux.Handle("POST /ui/projects/{pid}/invitations", act(h.invite))
	mux.Handle("POST /ui/projects/{pid}/invitations/{iid}/cancel", act(h.cancelInvite))
	mux.Handle("POST /ui/projects/{pid}/leave", act(h.leave))
	mux.Handle("GET /ui/projects/{pid}/keys", secure(h.auth(h.page(h.keys))))
	mux.Handle("POST /ui/projects/{pid}/keys", act(h.createKey))
	mux.Handle("GET /ui/projects/{pid}/keys/{kid}/revoke", secure(h.auth(h.page(h.revokePage))))
	mux.Handle("POST /ui/projects/{pid}/keys/{kid}/revoke", act(h.revokeKey))
	// An invitation's link: no session needed; accepting signs the person in.
	mux.Handle("GET /ui/invite", secure(http.HandlerFunc(h.invitePage)))
	mux.Handle("POST /ui/invite", post(h.acceptInvite))
	// The audit log: a project's for its owners, everything for admins.
	mux.Handle("GET /ui/projects/{pid}/activity", secure(h.auth(h.page(h.projectActivity))))
	mux.Handle("GET /ui/activity", secure(h.auth(h.page(h.allActivity))))
}

// anonymous is r with a not-signed-in actor, for the audit log.
func (h *Handler) anonymous(r *http.Request) *http.Request {
	return r.WithContext(audit.WithActor(r.Context(), audit.Anonymous(clientIP(r, h.trustProxy))))
}

// record writes an audit entry that has no change of its own.
func (h *Handler) record(r *http.Request, e audit.Entry) error {
	if h.svc.Audit == nil {
		return nil
	}
	return h.svc.Audit.Write(r.Context(), e)
}

// secure sets headers that keep the pages from being framed, sniffed, or
// running anything but their own stylesheet.
func secure(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("X-Frame-Options", "DENY")
		hd.Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

// auth sends visitors without a valid session to the login page, and puts
// who is signed in into the request's context.
func (h *Handler) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok, err := h.sessions.resolve(r, h.now())
		if err != nil {
			h.renderError(w, r, err)
			return
		}
		if !ok {
			http.Redirect(w, r, "/ui/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		ctx := audit.WithActor(withPrincipal(r.Context(), p), p.actor(clientIP(r, h.trustProxy)))
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// view is a rendered page: its template and data.
type view struct {
	name   string
	status int
	data   map[string]any
}

// page renders what fn returns; fn's errors become an error page.
func (h *Handler) page(fn func(r *http.Request) (view, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v, err := fn(r)
		if err != nil {
			h.renderError(w, r, err)
			return
		}
		p := principalFrom(r.Context())
		v.data["LoggedIn"], v.data["CSRF"], v.data["Who"] = true, p.csrf, p.name()
		if p.admin {
			delete(v.data, "RoleLabel") // the header already says Admin
		}
		if msg, ok := notices[r.URL.Query().Get("notice")]; ok {
			v.data["Notice"] = msg
		}
		h.render(w, r, v)
	})
}

func (h *Handler) render(w http.ResponseWriter, r *http.Request, v view) {
	var buf bytes.Buffer
	if err := h.pages[v.name].ExecuteTemplate(&buf, "layout", v.data); err != nil {
		slog.ErrorContext(r.Context(), "render page", "page", v.name, "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if v.status != 0 {
		w.WriteHeader(v.status)
	}
	_, _ = buf.WriteTo(w)
}

var errNotFound = errors.New("not found")

func (h *Handler) renderError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, errNotFound) {
		http.Error(w, "Not found", http.StatusNotFound)
		return
	}
	slog.ErrorContext(r.Context(), "dashboard page failed", "path", r.URL.Path, "error", err)
	http.Error(w, "Something went wrong; see the server log.", http.StatusInternalServerError)
}

// ── login ───────────────────────────────────────────────────────────────────

// loginData is the login page's data.
func (h *Handler) loginData(next string) map[string]any {
	return map[string]any{"Title": "Sign in", "Next": safeNext(next), "EmailLogin": h.sessions.login != nil}
}

func (h *Handler) loginPage(w http.ResponseWriter, r *http.Request) {
	if _, ok, _ := h.sessions.resolve(r, h.now()); ok {
		http.Redirect(w, r, safeNext(r.URL.Query().Get("next")), http.StatusSeeOther)
		return
	}
	h.render(w, r, view{name: "login", data: h.loginData(r.URL.Query().Get("next"))})
}

func parseForm(w http.ResponseWriter, r *http.Request) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return false
	}
	return true
}

// login signs in with the admin token.
func (h *Handler) login(w http.ResponseWriter, r *http.Request) {
	if !parseForm(w, r) {
		return
	}
	next := safeNext(r.PostForm.Get("next"))
	r = h.anonymous(r)
	if !h.sessions.tokenMatches(r.PostForm.Get("token")) {
		if err := h.record(r, audit.Entry{Action: audit.LoginFailed, Details: map[string]any{"method": "admin_token"}}); err != nil {
			h.renderError(w, r, err)
			return
		}
		data := h.loginData(next)
		data["Error"], data["AdminOpen"] = "That token is not the admin token.", true
		h.render(w, r, view{name: "login", status: http.StatusUnauthorized, data: data})
		return
	}
	ip := audit.ActorFrom(r.Context()).IP
	if err := h.record(r.WithContext(audit.WithActor(r.Context(), audit.Admin(ip))),
		audit.Entry{Action: audit.LoginSucceeded, Details: map[string]any{"method": "admin_token"}}); err != nil {
		h.renderError(w, r, err)
		return
	}
	h.sessions.issue(w, r, h.now())
	http.Redirect(w, r, next, http.StatusSeeOther)
}

// requestLink emails a sign-in link. The page says the same whether or not
// the address has an account, and whether or not a rate limit was reached.
func (h *Handler) requestLink(w http.ResponseWriter, r *http.Request) {
	if h.sessions.login == nil {
		http.NotFound(w, r)
		return
	}
	if !parseForm(w, r) {
		return
	}
	data := h.loginData("")
	err := h.sessions.login.RequestLink(r.Context(), r.PostForm.Get("email"), clientIP(r, h.trustProxy))
	switch {
	case errors.Is(err, login.ErrBadEmail):
		data["Error"], data["Email"] = "Enter an email address, such as ana@example.com.", r.PostForm.Get("email")
		h.render(w, r, view{name: "login", status: http.StatusUnprocessableEntity, data: data})
		return
	case err != nil:
		h.renderError(w, r, err)
		return
	}
	data["Sent"] = true
	h.render(w, r, view{name: "login", data: data})
}

// linkPage is where the emailed link lands. It only shows a button: the
// sign-in happens on POST, so a mail scanner that opens links can't use the
// link up.
func (h *Handler) linkPage(w http.ResponseWriter, r *http.Request) {
	if h.sessions.login == nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	h.render(w, r, view{name: "link", data: map[string]any{"Title": "Sign in", "Token": r.URL.Query().Get("token")}})
}

func (h *Handler) useLink(w http.ResponseWriter, r *http.Request) {
	if h.sessions.login == nil {
		http.NotFound(w, r)
		return
	}
	if !parseForm(w, r) {
		return
	}
	r = h.anonymous(r)
	token, err := h.sessions.login.UseLink(r.Context(), r.PostForm.Get("token"))
	if errors.Is(err, login.ErrInvalidLink) {
		data := h.loginData("")
		data["Error"] = "That sign-in link has expired or was already used. Ask for a new one."
		h.render(w, r, view{name: "login", status: http.StatusBadRequest, data: data})
		return
	}
	if err != nil {
		h.renderError(w, r, err)
		return
	}
	h.sessions.issueUser(w, r, token)
	http.Redirect(w, r, "/ui/projects", http.StatusSeeOther)
}

// logout ends the session. It needs the session's CSRF token, so another
// site can't sign people out.
func (h *Handler) logout(w http.ResponseWriter, r *http.Request) {
	if !parseForm(w, r) {
		return
	}
	p, ok, err := h.sessions.resolve(r, h.now())
	if err != nil {
		h.renderError(w, r, err)
		return
	}
	if ok {
		if !p.csrfOK(r) {
			http.Error(w, "This form has expired; reload the page and try again.", http.StatusForbidden)
			return
		}
		r = h.anonymous(r)
		if p.user != nil {
			if err := h.sessions.login.Logout(r.Context(), strings.TrimPrefix(p.raw, userPrefix)); err != nil {
				h.renderError(w, r, err)
				return
			}
		} else {
			r = r.WithContext(audit.WithActor(r.Context(), audit.Admin(audit.ActorFrom(r.Context()).IP)))
			if err := h.record(r, audit.Entry{Action: audit.Logout}); err != nil {
				h.renderError(w, r, err)
				return
			}
		}
	}
	h.sessions.clear(w)
	http.Redirect(w, r, "/ui/login", http.StatusSeeOther)
}

// ── pages ───────────────────────────────────────────────────────────────────

type projectRow struct {
	project.Project
	Role                              string // the user's role; "" for admins
	Total, Delivered, Failed, NoRoute int
}

func (h *Handler) projects(r *http.Request) (view, error) {
	ps, err := h.visibleProjects(r)
	if err != nil {
		return view{}, err
	}
	to := h.now().UTC()
	rows := make([]projectRow, 0, len(ps))
	for _, p := range ps {
		s, err := h.svc.Monitor.Summary(r.Context(), p.ID, to.Add(-24*time.Hour), to)
		if err != nil {
			return view{}, err
		}
		rows = append(rows, projectRow{Project: p.Project, Role: string(p.Role), Total: s.Events.Total,
			Delivered: s.Events.ByStatus["delivered"], Failed: s.Events.ByStatus["failed"], NoRoute: s.Events.ByStatus["no_route"]})
	}
	sees := principalFrom(r.Context()).seesEverything()
	return view{name: "projects", data: map[string]any{"Title": "Projects", "Projects": rows,
		"ShowRoles": !sees, "AllActivity": sees && h.svc.Audit != nil}}, nil
}

type connectionCard struct {
	connection.Connection
	Health monitor.Health
}

const (
	eventsPerPage  = 50
	exportsListed  = 20
	connectionsMax = 100
)

var statuses = []string{"pending", "delivered", "failed", "no_route"}

func (h *Handler) project(r *http.Request) (view, error) {
	p, acc, err := h.loadProject(r)
	if err != nil {
		return view{}, err
	}
	ctx := r.Context()
	to := h.now().UTC()
	summary, err := h.svc.Monitor.Summary(ctx, p.ID, to.Add(-24*time.Hour), to)
	if err != nil {
		return view{}, err
	}

	conns, err := h.svc.Connections.List(ctx, p.ID, connectionsMax, nil)
	if err != nil {
		return view{}, err
	}
	cards := make([]connectionCard, 0, len(conns))
	for _, c := range conns {
		hl, err := h.svc.Monitor.ConnectionHealth(ctx, p.ID, c.ID, time.Hour, "1h")
		if err != nil {
			return view{}, err
		}
		cards = append(cards, connectionCard{Connection: c, Health: hl})
	}

	events, filter, nextURL, filterErr, err := h.events(ctx, r, p.ID)
	if err != nil {
		return view{}, err
	}
	exports, err := h.svc.Exports.List(ctx, p.ID, exportsListed, nil)
	if err != nil {
		return view{}, err
	}
	if len(exports) > exportsListed {
		exports = exports[:exportsListed]
	}
	return view{name: "project", data: map[string]any{
		"Title": p.Name, "Project": p, "Summary": summary, "Connections": cards,
		"Events": events, "Filter": filter, "FilterError": filterErr, "NextURL": nextURL,
		"Statuses": statuses, "Exports": exports,
		"RoleLabel": acc.label(), "CanExport": acc.can(access.RequestExport), "ExportForm": exportForm{Format: "csv"},
		"CanManageMembers": acc.can(access.ManageMembers), "CanManageKeys": acc.can(access.ManageAPIKeys),
		"CanLeave":    principalFrom(ctx).user != nil && acc.role != "",
		"CanActivity": acc.can(access.ViewAuditLog) && h.svc.Audit != nil,
	}}, nil
}

type eventFilter struct{ Type, Status string }

// events reads the filtered event list. A bad filter is shown on the page, not an error.
func (h *Handler) events(ctx context.Context, r *http.Request, projectID uuid.UUID) ([]monitor.EventSummary, eventFilter, string, string, error) {
	q := r.URL.Query()
	ef := eventFilter{Type: q.Get("type"), Status: q.Get("status")}
	var f monitor.EventFilter
	if ef.Type != "" {
		if !connection.ValidEventType(ef.Type) {
			return nil, ef, "", "Event type " + connection.EventTypeRule + ".", nil
		}
		f.Type = &ef.Type
	}
	if ef.Status != "" {
		f.Status = &ef.Status
	}
	var after *httpx.Cursor
	if c := q.Get("cursor"); c != "" {
		page, err := httpx.ParsePage(r)
		if err != nil || httpx.CursorUUID(page.Cursor) != nil {
			return nil, ef, "", "That page link is no longer valid.", nil
		}
		after = page.Cursor
	}
	rows, err := h.svc.Monitor.ListEvents(ctx, projectID, f, eventsPerPage, after)
	if err != nil {
		return nil, ef, "", "", err
	}
	next := ""
	if len(rows) > eventsPerPage {
		rows = rows[:eventsPerPage]
		last := rows[len(rows)-1]
		v := url.Values{}
		if ef.Type != "" {
			v.Set("type", ef.Type)
		}
		if ef.Status != "" {
			v.Set("status", ef.Status)
		}
		v.Set("cursor", httpx.Cursor{At: last.ReceivedAt, ID: last.ID.String()}.Encode())
		next = "/ui/projects/" + projectID.String() + "?" + v.Encode()
	}
	return rows, ef, next, "", nil
}

func (h *Handler) event(r *http.Request) (view, error) {
	p, acc, err := h.loadProject(r)
	if err != nil {
		return view{}, err
	}
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		return view{}, errNotFound
	}
	t, err := h.svc.Monitor.EventTimeline(r.Context(), p.ID, id)
	if errors.Is(err, monitor.ErrNotFound) {
		return view{}, errNotFound
	}
	if err != nil {
		return view{}, err
	}
	return view{name: "event", data: map[string]any{"Title": t.Type, "Project": p, "Event": t,
		"RoleLabel": acc.label(), "CanRetry": acc.can(access.RetryDelivery)}}, nil
}

// download streams an export's file through Synapse, so the browser doesn't
// need to reach the object storage.
func (h *Handler) download(w http.ResponseWriter, r *http.Request) {
	p, _, err := h.loadProject(r)
	if err != nil {
		h.renderError(w, r, err)
		return
	}
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		h.renderError(w, r, errNotFound)
		return
	}
	e, err := h.svc.Exports.Get(r.Context(), p.ID, id)
	if errors.Is(err, export.ErrNotFound) || (err == nil && e.Artifact == nil) {
		h.renderError(w, r, errNotFound)
		return
	}
	if err != nil {
		h.renderError(w, r, err)
		return
	}
	body, err := h.svc.Storage.Open(r.Context(), e.Artifact.ObjectKey)
	if err != nil {
		slog.ErrorContext(r.Context(), "open artifact", "export_id", e.ID, "error", err)
		http.Error(w, "The object storage is unavailable.", http.StatusServiceUnavailable)
		return
	}
	defer body.Close()
	ext := "csv"
	if e.Format == export.FormatJSON {
		ext = "jsonl"
	}
	w.Header().Set("Content-Type", e.Artifact.ContentType)
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="synapse-export-%s.%s"`, e.ID, ext))
	_, _ = io.Copy(w, body)
}

// ── template helpers ────────────────────────────────────────────────────────

var funcs = template.FuncMap{
	"when": func(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05 UTC") },
	"ms": func(v *float64) string {
		if v == nil {
			return "–"
		}
		if *v >= 1000 {
			return fmt.Sprintf("%.1f s", *v/1000)
		}
		return fmt.Sprintf("%.0f ms", *v)
	},
	"percent": func(v *float64) string {
		if v == nil {
			return "–"
		}
		return fmt.Sprintf("%.0f%%", *v*100)
	},
	"bytes": func(n int64) string {
		switch {
		case n >= 1<<20:
			return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
		case n >= 1<<10:
			return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
		}
		return fmt.Sprintf("%d B", n)
	},
	"truncate": func(s string, n int) string {
		r := []rune(s)
		if len(r) <= n {
			return s
		}
		return string(r[:n]) + "…"
	},
	"prettyJSON": func(raw json.RawMessage) string {
		var buf bytes.Buffer
		if err := json.Indent(&buf, raw, "", "  "); err != nil {
			return string(raw)
		}
		return buf.String()
	},
}
