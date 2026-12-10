// Package dashboard serves a small read-only web UI at /ui for inspecting
// integration activity (ARCHITECTURE.md §9). Pages are server-rendered with
// html/template and embedded in the binary; there is no JavaScript. Every
// number comes from the same services as the API: this package has no SQL.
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
	"time"

	"github.com/google/uuid"

	"synapse/internal/connection"
	"synapse/internal/export"
	"synapse/internal/monitor"
	"synapse/internal/platform/httpx"
	"synapse/internal/project"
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
}

// Handler serves /ui.
type Handler struct {
	svc      Services
	sessions sessions
	pages    map[string]*template.Template
	now      func() time.Time
}

func New(svc Services, adminToken string) (*Handler, error) {
	pages := map[string]*template.Template{}
	for _, name := range []string{"login", "projects", "project", "event"} {
		t, err := template.New("layout").Funcs(funcs).ParseFS(templateFS, "templates/layout.html", "templates/"+name+".html")
		if err != nil {
			return nil, fmt.Errorf("parse %s template: %w", name, err)
		}
		pages[name] = t
	}
	return &Handler{svc: svc, sessions: newSessions(adminToken), pages: pages, now: time.Now}, nil
}

func (h *Handler) Register(mux *http.ServeMux) {
	static, _ := fs.Sub(staticFS, "static")
	mux.Handle("GET /ui/static/", secure(http.StripPrefix("/ui/static/", http.FileServerFS(static))))
	mux.Handle("GET /ui/login", secure(http.HandlerFunc(h.loginPage)))
	mux.Handle("POST /ui/login", secure(http.HandlerFunc(h.login)))
	mux.Handle("POST /ui/logout", secure(http.HandlerFunc(h.logout)))
	mux.Handle("GET /ui/{$}", secure(h.auth(http.RedirectHandler("/ui/projects", http.StatusFound))))
	mux.Handle("GET /ui", http.RedirectHandler("/ui/projects", http.StatusFound))
	mux.Handle("GET /ui/projects", secure(h.auth(h.page(h.projects))))
	mux.Handle("GET /ui/projects/{pid}", secure(h.auth(h.page(h.project))))
	mux.Handle("GET /ui/projects/{pid}/events/{id}", secure(h.auth(h.page(h.event))))
	mux.Handle("GET /ui/projects/{pid}/exports/{id}/download", secure(h.auth(http.HandlerFunc(h.download))))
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

// auth sends visitors without a valid session to the login page.
func (h *Handler) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !h.sessions.valid(r, h.now()) {
			http.Redirect(w, r, "/ui/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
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
		v.data["LoggedIn"] = true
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

func (h *Handler) loginPage(w http.ResponseWriter, r *http.Request) {
	if h.sessions.valid(r, h.now()) {
		http.Redirect(w, r, safeNext(r.URL.Query().Get("next")), http.StatusSeeOther)
		return
	}
	h.render(w, r, view{name: "login", data: map[string]any{"Title": "Sign in", "Next": safeNext(r.URL.Query().Get("next"))}})
}

func (h *Handler) login(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	next := safeNext(r.PostForm.Get("next"))
	if !h.sessions.tokenMatches(r.PostForm.Get("token")) {
		h.render(w, r, view{name: "login", status: http.StatusUnauthorized,
			data: map[string]any{"Title": "Sign in", "Next": next, "Error": "That token is not the admin token."}})
		return
	}
	h.sessions.issue(w, r, h.now())
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func (h *Handler) logout(w http.ResponseWriter, r *http.Request) {
	h.sessions.clear(w)
	http.Redirect(w, r, "/ui/login", http.StatusSeeOther)
}

// ── pages ───────────────────────────────────────────────────────────────────

type projectRow struct {
	project.Project
	Total, Delivered, Failed, NoRoute int
}

const maxProjectsListed = 200

func (h *Handler) projects(r *http.Request) (view, error) {
	ps, err := h.svc.Projects.ListProjects(r.Context(), maxProjectsListed, nil)
	if err != nil {
		return view{}, err
	}
	if len(ps) > maxProjectsListed {
		ps = ps[:maxProjectsListed]
	}
	to := h.now().UTC()
	rows := make([]projectRow, 0, len(ps))
	for _, p := range ps {
		s, err := h.svc.Monitor.Summary(r.Context(), p.ID, to.Add(-24*time.Hour), to)
		if err != nil {
			return view{}, err
		}
		rows = append(rows, projectRow{Project: p, Total: s.Events.Total, Delivered: s.Events.ByStatus["delivered"],
			Failed: s.Events.ByStatus["failed"], NoRoute: s.Events.ByStatus["no_route"]})
	}
	return view{name: "projects", data: map[string]any{"Title": "Projects", "Projects": rows}}, nil
}

func (h *Handler) loadProject(r *http.Request) (project.Project, error) {
	id, err := uuid.Parse(r.PathValue("pid"))
	if err != nil {
		return project.Project{}, errNotFound
	}
	p, err := h.svc.Projects.GetProject(r.Context(), id)
	if errors.Is(err, project.ErrNotFound) {
		return project.Project{}, errNotFound
	}
	return p, err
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
	p, err := h.loadProject(r)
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
	p, err := h.loadProject(r)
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
	return view{name: "event", data: map[string]any{"Title": t.Type, "Project": p, "Event": t}}, nil
}

// download streams an export's file through Synapse, so the browser doesn't
// need to reach the object storage.
func (h *Handler) download(w http.ResponseWriter, r *http.Request) {
	p, err := h.loadProject(r)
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
