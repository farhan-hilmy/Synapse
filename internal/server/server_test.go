package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type fakeChecker struct {
	name string
	err  error
	wait time.Duration
}

func (f fakeChecker) Name() string { return f.name }

func (f fakeChecker) Check(ctx context.Context) error {
	if f.wait > 0 {
		select {
		case <-time.After(f.wait):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return f.err
}

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func get(t *testing.T, h http.Handler, path string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("%s: body is not JSON: %s", path, rec.Body)
	}
	return rec, body
}

func TestHealthz(t *testing.T) {
	h := New(quiet, []Checker{fakeChecker{name: "postgres", err: errors.New("down")}})
	rec, body := get(t, h, "/healthz")
	if rec.Code != http.StatusOK || body["status"] != "ok" {
		t.Fatalf("liveness must not depend on dependencies: %d %v", rec.Code, body)
	}
}

func TestReadyzAllOK(t *testing.T) {
	h := New(quiet, []Checker{fakeChecker{name: "postgres"}, fakeChecker{name: "object_storage"}})
	rec, body := get(t, h, "/readyz")
	if rec.Code != http.StatusOK || body["status"] != "ready" {
		t.Fatalf("got %d %v", rec.Code, body)
	}
	checks := body["checks"].(map[string]any)
	if checks["postgres"] != "ok" || checks["object_storage"] != "ok" {
		t.Fatalf("checks = %v", checks)
	}
}

func TestReadyzNamesFailingDependency(t *testing.T) {
	h := New(quiet, []Checker{
		fakeChecker{name: "postgres"},
		fakeChecker{name: "object_storage", err: errors.New("dial tcp minio:9000: connection refused")},
	})
	rec, body := get(t, h, "/readyz")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d", rec.Code)
	}
	e := body["error"].(map[string]any)
	if e["code"] != "unavailable" || e["message"] != "not ready: object_storage" {
		t.Fatalf("error = %v", e)
	}
	checks := e["details"].(map[string]any)["checks"].(map[string]any)
	if checks["postgres"] != "ok" || checks["object_storage"] != "dial tcp minio:9000: connection refused" {
		t.Fatalf("checks = %v", checks)
	}
}

func TestReadyzTimesOutHungDependency(t *testing.T) {
	h := New(quiet, []Checker{fakeChecker{name: "postgres", wait: time.Minute}})
	start := time.Now()
	rec, _ := get(t, h, "/readyz")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d", rec.Code)
	}
	if took := time.Since(start); took > checkTimeout+time.Second {
		t.Fatalf("readyz took %s; the check timeout did not apply", took)
	}
}

func TestRecovererAnswersInErrorFormat(t *testing.T) {
	h := recoverer(quiet, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") }))
	rec, body := get(t, h, "/")
	if rec.Code != http.StatusInternalServerError || body["error"].(map[string]any)["code"] != "internal_error" {
		t.Fatalf("got %d %v", rec.Code, body)
	}
}

func TestUnknownRouteIs404InErrorFormat(t *testing.T) {
	rec, body := get(t, New(quiet, nil), "/nope")
	if rec.Code != http.StatusNotFound || body["error"].(map[string]any)["code"] != "not_found" {
		t.Fatalf("got %d %v", rec.Code, body)
	}
}
