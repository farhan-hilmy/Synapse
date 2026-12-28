package project

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"synapse/internal/platform/httpx"
)

// fakeStore is an in-memory store with the same semantics as Store.
type fakeStore struct {
	mu       sync.Mutex
	projects map[uuid.UUID]Project
	keys     map[uuid.UUID]APIKey
	hashes   map[string]uuid.UUID // token hash -> key id
}

func newFakeStore() *fakeStore {
	return &fakeStore{projects: map[uuid.UUID]Project{}, keys: map[uuid.UUID]APIKey{}, hashes: map[string]uuid.UUID{}}
}

func (f *fakeStore) CreateProject(_ context.Context, p Project, _ *uuid.UUID) (Project, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, q := range f.projects {
		if q.Slug == p.Slug {
			return Project{}, ErrSlugTaken
		}
	}
	p.CreatedAt = time.Now()
	p.RetentionDays = 30 // the column defaults
	p.AllowedSenders = []string{}
	f.projects[p.ID] = p
	return p, nil
}

func (f *fakeStore) UpdateProject(_ context.Context, p Project) (Project, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.projects[p.ID]; !ok {
		return Project{}, ErrNotFound
	}
	if p.AllowedSenders == nil {
		p.AllowedSenders = []string{}
	}
	f.projects[p.ID] = p
	return p, nil
}

func (f *fakeStore) GetProject(_ context.Context, id uuid.UUID) (Project, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.projects[id]
	if !ok {
		return Project{}, ErrNotFound
	}
	return p, nil
}

func (f *fakeStore) ListProjects(context.Context, int, *httpx.Cursor) ([]Project, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []Project{}
	for _, p := range f.projects {
		out = append(out, p)
	}
	return out, nil
}

func (f *fakeStore) CreateAPIKey(_ context.Context, k APIKey, hash []byte) (APIKey, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k.CreatedAt = time.Now()
	f.keys[k.ID] = k
	f.hashes[string(hash)] = k.ID
	return k, nil
}

func (f *fakeStore) ListAPIKeys(_ context.Context, projectID uuid.UUID) ([]APIKey, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []APIKey
	for _, k := range f.keys {
		if k.ProjectID == projectID {
			out = append(out, k)
		}
	}
	return out, nil
}

func (f *fakeStore) RevokeAPIKey(_ context.Context, projectID, keyID uuid.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	k, ok := f.keys[keyID]
	if !ok || k.ProjectID != projectID {
		return ErrNotFound
	}
	if k.RevokedAt == nil {
		now := time.Now()
		k.RevokedAt = &now
	}
	f.keys[keyID] = k
	return nil
}

func (f *fakeStore) Authenticate(_ context.Context, hash []byte) (APIKey, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id, ok := f.hashes[string(hash)]
	if !ok || f.keys[id].RevokedAt != nil {
		return APIKey{}, ErrNotFound
	}
	return f.keys[id], nil
}

var adminToken = strings.Repeat("A", 32)

type harness struct {
	t   *testing.T
	mux *http.ServeMux
}

func newHarness(t *testing.T) *harness {
	mux := http.NewServeMux()
	NewHandler(newFakeStore(), adminToken).Register(mux)
	return &harness{t: t, mux: mux}
}

func (h *harness) do(method, path, token string, body any) (*httptest.ResponseRecorder, map[string]any) {
	h.t.Helper()
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.mux.ServeHTTP(rec, req)
	var out map[string]any
	if rec.Body.Len() > 0 {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			h.t.Fatalf("%s %s: body is not JSON: %s", method, path, rec.Body)
		}
	}
	return rec, out
}

func (h *harness) mustStatus(rec *httptest.ResponseRecorder, want int) {
	h.t.Helper()
	if rec.Code != want {
		h.t.Fatalf("status = %d, want %d: %s", rec.Code, want, rec.Body)
	}
}

func errCode(body map[string]any) string {
	e, _ := body["error"].(map[string]any)
	s, _ := e["code"].(string)
	return s
}

func TestAdminRequiresToken(t *testing.T) {
	h := newHarness(t)
	for _, tok := range []string{"", "wrong", adminToken + "x"} {
		rec, body := h.do("GET", "/v1/admin/projects", tok, nil)
		h.mustStatus(rec, http.StatusUnauthorized)
		if errCode(body) != "unauthorized" {
			t.Fatalf("token %q: body %v", tok, body)
		}
	}
	rec, _ := h.do("GET", "/v1/admin/projects", adminToken, nil)
	h.mustStatus(rec, http.StatusOK)
}

func TestProjectAndKeyLifecycle(t *testing.T) {
	h := newHarness(t)

	rec, p := h.do("POST", "/v1/admin/projects", adminToken, map[string]string{"slug": "entropy", "name": " Entropy "})
	h.mustStatus(rec, http.StatusCreated)
	if p["slug"] != "entropy" || p["name"] != "Entropy" {
		t.Fatalf("project = %v", p)
	}
	pid := p["id"].(string)

	rec, body := h.do("POST", "/v1/admin/projects", adminToken, map[string]string{"slug": "entropy", "name": "Again"})
	h.mustStatus(rec, http.StatusConflict)
	if errCode(body) != "conflict" {
		t.Fatalf("duplicate slug: %v", body)
	}

	rec, k := h.do("POST", "/v1/admin/projects/"+pid+"/api-keys", adminToken, map[string]string{"name": "entropy poller"})
	h.mustStatus(rec, http.StatusCreated)
	token := k["token"].(string)
	if !strings.HasPrefix(token, k["prefix"].(string)) {
		t.Fatalf("prefix %v is not the start of the token", k["prefix"])
	}

	// The key authenticates and resolves to its project.
	rec, cur := h.do("GET", "/v1/project", token, nil)
	h.mustStatus(rec, http.StatusOK)
	if cur["id"] != pid {
		t.Fatalf("GET /v1/project = %v", cur)
	}

	// Listing keys never shows the token.
	rec, list := h.do("GET", "/v1/admin/projects/"+pid+"/api-keys", adminToken, nil)
	h.mustStatus(rec, http.StatusOK)
	if strings.Contains(fmtJSON(list), token) {
		t.Fatal("key list leaks the token")
	}

	// Revoke, idempotently; the key stops working.
	for range 2 {
		rec, _ = h.do("DELETE", "/v1/admin/projects/"+pid+"/api-keys/"+k["id"].(string), adminToken, nil)
		h.mustStatus(rec, http.StatusNoContent)
	}
	rec, _ = h.do("GET", "/v1/project", token, nil)
	h.mustStatus(rec, http.StatusUnauthorized)
}

func TestUpdateProjectRetention(t *testing.T) {
	h := newHarness(t)
	_, p := h.do("POST", "/v1/admin/projects", adminToken, map[string]string{"slug": "keep-me", "name": "Keep"})
	if p["retention_days"] != 30.0 {
		t.Fatalf("default retention = %v", p["retention_days"])
	}
	path := "/v1/admin/projects/" + p["id"].(string)

	rec, got := h.do("PATCH", path, adminToken, map[string]any{"retention_days": 7})
	h.mustStatus(rec, http.StatusOK)
	if got["retention_days"] != 7.0 || got["name"] != "Keep" || got["slug"] != "keep-me" {
		t.Fatalf("after patch: %v", got)
	}
	for _, body := range []map[string]any{{"retention_days": 0}, {"retention_days": 366}, {"retention_days": nil}, {"name": ""}} {
		rec, got := h.do("PATCH", path, adminToken, body)
		if rec.Code != http.StatusUnprocessableEntity || errCode(got) != "validation_failed" {
			t.Errorf("%v: got %d %v", body, rec.Code, got)
		}
	}
	rec, _ = h.do("PATCH", path, adminToken, map[string]any{"slug": "renamed"})
	h.mustStatus(rec, http.StatusBadRequest) // the slug can't change
	rec, _ = h.do("PATCH", path, "", map[string]any{"retention_days": 7})
	h.mustStatus(rec, http.StatusUnauthorized)
	rec, _ = h.do("PATCH", "/v1/admin/projects/"+uuid.NewString(), adminToken, map[string]any{"retention_days": 7})
	h.mustStatus(rec, http.StatusNotFound)
}

func TestUpdateProjectEmailSettings(t *testing.T) {
	h := newHarness(t)
	_, p := h.do("POST", "/v1/admin/projects", adminToken, map[string]string{"slug": "acme", "name": "Acme"})
	if p["platform_email"] != false || fmtJSON(p["allowed_senders"]) != "[]" {
		t.Fatalf("defaults: %v", p)
	}
	path := "/v1/admin/projects/" + p["id"].(string)

	rec, got := h.do("PATCH", path, adminToken, map[string]any{
		"platform_email": true, "allowed_senders": []string{"Acme.com", "news@ACME.com", "acme.com"}})
	h.mustStatus(rec, http.StatusOK)
	if got["platform_email"] != true || fmtJSON(got["allowed_senders"]) != `["acme.com","news@acme.com"]` || got["retention_days"] != 30.0 {
		t.Fatalf("after patch: %v", got)
	}

	// Other fields stay as they were; null clears the senders.
	rec, got = h.do("PATCH", path, adminToken, map[string]any{"allowed_senders": nil})
	h.mustStatus(rec, http.StatusOK)
	if got["platform_email"] != true || fmtJSON(got["allowed_senders"]) != "[]" {
		t.Fatalf("after clearing: %v", got)
	}

	many := make([]string, MaxSenders+1)
	for i := range many {
		many[i] = "a" + strings.Repeat("b", i%5) + ".example.com"
	}
	for _, body := range []map[string]any{
		{"platform_email": nil},
		{"allowed_senders": []string{"Acme <n@acme.com>"}},
		{"allowed_senders": []string{"acme"}},
		{"allowed_senders": many},
	} {
		rec, got := h.do("PATCH", path, adminToken, body)
		if rec.Code != http.StatusUnprocessableEntity || errCode(got) != "validation_failed" {
			t.Errorf("%v: got %d %v", body, rec.Code, got)
		}
	}
}

func TestPlatformEmailProblem(t *testing.T) {
	ok := Project{PlatformEmail: true, AllowedSenders: []string{"acme.com"}}
	if msg := ok.PlatformEmailProblem(true); msg != "" {
		t.Fatalf("allowed project: %q", msg)
	}
	for name, c := range map[string]struct {
		p          Project
		configured bool
		want       string
	}{
		"no account":  {ok, false, "SYNAPSE_PLATFORM_EMAIL_API_KEY"},
		"not allowed": {Project{AllowedSenders: []string{"acme.com"}}, true, "platform_email"},
		"no senders":  {Project{PlatformEmail: true}, true, "allowed_senders"},
	} {
		if msg := c.p.PlatformEmailProblem(c.configured); !strings.Contains(msg, c.want) {
			t.Errorf("%s: %q lacks %q", name, msg, c.want)
		}
	}
}

func TestKeyCannotBeRevokedThroughAnotherProject(t *testing.T) {
	h := newHarness(t)
	_, a := h.do("POST", "/v1/admin/projects", adminToken, map[string]string{"slug": "a-project", "name": "A"})
	_, b := h.do("POST", "/v1/admin/projects", adminToken, map[string]string{"slug": "b-project", "name": "B"})
	_, k := h.do("POST", "/v1/admin/projects/"+a["id"].(string)+"/api-keys", adminToken, map[string]string{"name": "k"})

	rec, _ := h.do("DELETE", "/v1/admin/projects/"+b["id"].(string)+"/api-keys/"+k["id"].(string), adminToken, nil)
	h.mustStatus(rec, http.StatusNotFound)
	rec, _ = h.do("GET", "/v1/project", k["token"].(string), nil)
	h.mustStatus(rec, http.StatusOK)
}

func TestValidationAndNotFound(t *testing.T) {
	h := newHarness(t)
	cases := []struct {
		method, path string
		body         any
		status       int
		code         string
	}{
		{"POST", "/v1/admin/projects", map[string]string{"slug": "Bad Slug", "name": "x"}, 422, "validation_failed"},
		{"POST", "/v1/admin/projects", map[string]string{"slug": "ok-slug", "name": ""}, 422, "validation_failed"},
		{"POST", "/v1/admin/projects", map[string]any{"slug": "ok-slug", "name": "x", "extra": 1}, 400, "invalid_request"},
		{"GET", "/v1/admin/projects/not-a-uuid", nil, 404, "not_found"},
		{"GET", "/v1/admin/projects/" + uuid.NewString(), nil, 404, "not_found"},
		{"POST", "/v1/admin/projects/" + uuid.NewString() + "/api-keys", map[string]string{"name": "k"}, 404, "not_found"},
		{"GET", "/v1/admin/projects?limit=0", nil, 400, "invalid_request"},
	}
	for _, tc := range cases {
		rec, body := h.do(tc.method, tc.path, adminToken, tc.body)
		if rec.Code != tc.status || errCode(body) != tc.code {
			t.Errorf("%s %s: got %d %v, want %d %s", tc.method, tc.path, rec.Code, body, tc.status, tc.code)
		}
	}
}

func TestRequireKeyRejectsBadTokens(t *testing.T) {
	h := newHarness(t)
	unknown, _, _ := newToken()
	for _, tok := range []string{"", "not-a-token", adminToken, unknown} {
		rec, _ := h.do("GET", "/v1/project", tok, nil)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("token %q: status %d", tok, rec.Code)
		}
	}
}

func TestBearerParsing(t *testing.T) {
	cases := map[string]string{
		"Bearer abc":  "abc",
		"bearer abc":  "abc",
		"Bearer  abc": "abc",
		"Basic abc":   "",
		"abc":         "",
		"":            "",
	}
	for header, want := range cases {
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("Authorization", header)
		if got := bearer(r); got != want {
			t.Errorf("%q: got %q, want %q", header, got, want)
		}
	}
}

func fmtJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
