// Package server builds Synapse's HTTP handler: routes and shared middleware.
package server

import (
	"context"
	"log/slog"
	"net/http"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"

	"synapse/internal/platform/httpx"
)

// Checker is a dependency that GET /readyz verifies.
type Checker interface {
	Name() string
	Check(ctx context.Context) error
}

// checkTimeout bounds each readiness check so a hung dependency can't hang /readyz.
const checkTimeout = 2 * time.Second

// Module mounts its routes on the mux.
type Module interface {
	Register(mux *http.ServeMux)
}

// New returns the root handler: health checks, every module's routes, and a
// JSON 404 for anything else.
func New(logger *slog.Logger, checkers []Checker, modules ...Module) http.Handler {
	mux := http.NewServeMux()
	for _, m := range modules {
		m.Register(mux)
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.Handle("GET /readyz", httpx.Handle(readyz(checkers)))
	mux.Handle("/", httpx.Handle(func(http.ResponseWriter, *http.Request) error {
		return httpx.NotFound("route")
	}))
	return recoverer(logger, accessLog(logger, mux))
}

// readyz runs every check in parallel. 200 lists each as "ok"; 503 uses the
// error format with every check's result in details.checks.
func readyz(checkers []Checker) httpx.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		results := make(map[string]string, len(checkers))
		var mu sync.Mutex
		var wg sync.WaitGroup
		for _, c := range checkers {
			wg.Go(func() {
				ctx, cancel := context.WithTimeout(r.Context(), checkTimeout)
				defer cancel()
				res := "ok"
				if err := c.Check(ctx); err != nil {
					res = err.Error()
				}
				mu.Lock()
				results[c.Name()] = res
				mu.Unlock()
			})
		}
		wg.Wait()

		var failing []string
		for name, res := range results {
			if res != "ok" {
				failing = append(failing, name)
			}
		}
		if len(failing) == 0 {
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"status": "ready", "checks": results})
			return nil
		}
		sort.Strings(failing)
		e := httpx.Unavailable("not ready: %s", strings.Join(failing, ", "))
		e.Details = map[string]any{"checks": results}
		return e
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

func accessLog(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		logger.LogAttrs(r.Context(), slog.LevelInfo, "http request",
			slog.String("method", r.Method),
			slog.String("path", r.URL.Path),
			slog.Int("status", rec.status),
			slog.Duration("duration", time.Since(start)),
		)
	})
}

// recoverer turns a panic into a 500 in the API error format and logs the stack.
func recoverer(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				if v == http.ErrAbortHandler {
					panic(v)
				}
				logger.ErrorContext(r.Context(), "panic", "value", v, "stack", string(debug.Stack()))
				httpx.WriteJSON(w, http.StatusInternalServerError, map[string]any{
					"error": map[string]string{"code": "internal_error", "message": "internal error"},
				})
			}
		}()
		next.ServeHTTP(w, r)
	})
}
