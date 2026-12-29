package main

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"synapse"
	"synapse/internal/audit"
	"synapse/internal/platform/config"
	"synapse/internal/platform/outbound"
	"synapse/internal/platform/secrets"
	"synapse/internal/server"
)

// recorder collects the patterns modules register.
type recorder struct{ patterns []string }

func (r *recorder) Handle(pattern string, _ http.Handler) { r.patterns = append(r.patterns, pattern) }

func testApp(t *testing.T) *app {
	t.Helper()
	sealer, err := secrets.NewSealer(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	// Registering routes touches no database or storage, so nil is fine here.
	a, err := newApp(nil, nil, sealer, outbound.NewClient(false), slog.New(slog.NewTextHandler(io.Discard, nil)),
		config.Config{AdminToken: strings.Repeat("a", 32)})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// specOperations returns "METHOD /path" for every operation in the spec.
func specOperations(t *testing.T) map[string]bool {
	t.Helper()
	var doc struct {
		Paths map[string]map[string]any `yaml:"paths"`
	}
	if err := yaml.Unmarshal(synapse.OpenAPI, &doc); err != nil {
		t.Fatalf("api/openapi.yaml is not valid YAML: %v", err)
	}
	ops := map[string]bool{}
	for path, item := range doc.Paths {
		for method := range item {
			switch method {
			case "get", "post", "put", "patch", "delete":
				ops[strings.ToUpper(method)+" "+path] = true
			}
		}
	}
	return ops
}

// TestSpecMatchesRoutes fails when a /v1 route is served but not in the
// spec, or documented but not served.
func TestSpecMatchesRoutes(t *testing.T) {
	rec := &recorder{}
	for _, m := range testApp(t).modules {
		m.Register(rec)
	}
	served := map[string]bool{}
	for _, p := range rec.patterns {
		if strings.Contains(p, " /v1/") {
			served[p] = true
		}
	}
	documented := specOperations(t)

	var missing, extra []string
	for op := range served {
		if !documented[op] {
			missing = append(missing, op)
		}
	}
	for op := range documented {
		if !served[op] {
			extra = append(extra, op)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	if len(missing) > 0 {
		t.Errorf("served but not in api/openapi.yaml:\n  %s", strings.Join(missing, "\n  "))
	}
	if len(extra) > 0 {
		t.Errorf("in api/openapi.yaml but not served:\n  %s", strings.Join(extra, "\n  "))
	}
	if len(served) < 30 {
		t.Errorf("only %d /v1 routes recorded; is a module missing from newApp?", len(served))
	}
}

func TestSpecIsServed(t *testing.T) {
	h := server.New(slog.New(slog.NewTextHandler(io.Discard, nil)), nil, testApp(t).modules...)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/openapi.yaml", nil))
	if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/yaml") ||
		!strings.HasPrefix(rec.Body.String(), "openapi: 3.1.0") {
		t.Fatalf("GET /v1/openapi.yaml: %d %s %.40q", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
}

// The spec's AuditAction enum is exactly the actions package audit records.
func TestSpecAuditActions(t *testing.T) {
	var doc struct {
		Components struct {
			Schemas map[string]struct {
				Enum []string `yaml:"enum"`
			} `yaml:"schemas"`
		} `yaml:"components"`
	}
	if err := yaml.Unmarshal(synapse.OpenAPI, &doc); err != nil {
		t.Fatal(err)
	}
	got := doc.Components.Schemas["AuditAction"].Enum
	if strings.Join(got, ",") != strings.Join(audit.Actions, ",") {
		t.Fatalf("AuditAction enum:\n%v\nwant (audit.Actions):\n%v", got, audit.Actions)
	}
}
