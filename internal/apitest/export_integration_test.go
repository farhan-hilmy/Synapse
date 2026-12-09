//go:build integration

package apitest

import (
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"synapse/internal/export"
	"synapse/internal/platform/dbtest"
	"synapse/internal/project"
)

// exportAPI serves /v1/exports on its own server, so tests can set the
// storage and the row limit.
func exportAPI(t *testing.T, store export.Storage, maxRows int) *httptest.Server {
	pool := dbtest.Pool(t)
	mux := http.NewServeMux()
	export.NewHandler(export.NewRepo(pool), store, maxRows,
		project.NewHandler(project.NewStore(pool), adminToken).RequireKey).Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func startExportWorker(t *testing.T, store export.Storage) {
	w := export.NewWorker(export.NewRepo(dbtest.Pool(t)), store, slog.New(slog.NewTextHandler(io.Discard, nil)),
		export.Options{Tick: 50 * time.Millisecond, RetryDelay: 50 * time.Millisecond, MaxAttempts: 3})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { w.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
}

// call sends a request to srv with a project key and decodes a JSON answer.
func call(t *testing.T, srv *httptest.Server, method, path, key, body string) (int, map[string]any, []byte, http.Header) {
	t.Helper()
	req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return res.StatusCode, out, raw, res.Header
}

func waitExport(t *testing.T, srv *httptest.Server, key, id, status string) map[string]any {
	t.Helper()
	var body map[string]any
	eventually(t, "export "+status, func() bool {
		_, body, _, _ = call(t, srv, "GET", "/v1/exports/"+id, key, "")
		return body["status"] == status
	})
	return body
}

func TestExportCSVAndDownload(t *testing.T) {
	store := dbtest.S3(t)
	a := newAPI(t)
	key := a.newProjectKey()
	for _, v := range []string{"passed", "failed", "inconclusive"} {
		a.must(a.do("POST", "/v1/events", key, `{"type":"entropy.run.finished","payload":{"experiment":"redis-down","verdict":"`+v+`"}}`), 202)
	}
	a.must(a.do("POST", "/v1/events", key, `{"type":"other.thing","payload":{}}`), 202)

	srv := exportAPI(t, store, 0)
	startExportWorker(t, store)
	status, created, _, _ := call(t, srv, "POST", "/v1/exports", key,
		`{"format":"csv","query":{"type":"entropy.run.finished"},"fields":["payload.experiment","payload.verdict"]}`)
	if status != 202 || created["status"] != "queued" {
		t.Fatalf("create: %d %v", status, created)
	}
	id := created["export_id"].(string)

	done := waitExport(t, srv, key, id, "succeeded")
	art := done["artifact"].(map[string]any)
	if done["row_count"] != 3.0 || art["content_type"] != "text/csv; charset=utf-8" || done["error"] != nil {
		t.Fatalf("export = %v", done)
	}

	// Streamed through Synapse.
	status, _, body, hdr := call(t, srv, "GET", "/v1/exports/"+id+"/download?mode=stream", key, "")
	if status != 200 || !strings.Contains(hdr.Get("Content-Disposition"), ".csv") {
		t.Fatalf("stream: %d %v", status, hdr)
	}
	recs, err := csv.NewReader(strings.NewReader(string(body))).ReadAll()
	if err != nil || len(recs) != 4 || recs[0][5] != "payload.verdict" || recs[1][5] != "passed" || recs[3][5] != "inconclusive" {
		t.Fatalf("csv = %v (%v)", recs, err)
	}
	sum := sha256.Sum256(body)
	if hex.EncodeToString(sum[:]) != art["sha256"] || float64(len(body)) != art["size_bytes"] {
		t.Fatalf("checksum or size mismatch: %v", art)
	}

	// A presigned URL, fetched directly from the object storage.
	status, u, _, _ := call(t, srv, "GET", "/v1/exports/"+id+"/download?mode=url", key, "")
	if status != 200 || u["expires_at"] == nil {
		t.Fatalf("url mode: %d %v", status, u)
	}
	res, err := http.Get(u["url"].(string))
	if err != nil {
		t.Fatal(err)
	}
	direct, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || string(direct) != string(body) {
		t.Fatalf("presigned download: %d %q", res.StatusCode, direct)
	}

	// Default: a redirect to a presigned URL.
	status, _, _, hdr = call(t, srv, "GET", "/v1/exports/"+id+"/download", key, "")
	if status != 302 || !strings.Contains(hdr.Get("Location"), "X-Amz-Signature") {
		t.Fatalf("redirect: %d %v", status, hdr)
	}

	// Listed, and invisible to another project.
	_, list, _, _ := call(t, srv, "GET", "/v1/exports", key, "")
	if items := list["items"].([]any); len(items) != 1 {
		t.Fatalf("list = %v", list)
	}
	other := a.newProjectKey()
	if status, _, _, _ := call(t, srv, "GET", "/v1/exports/"+id+"/download?mode=stream", other, ""); status != 404 {
		t.Fatalf("other project download: %d", status)
	}
}

func TestExportJSONLines(t *testing.T) {
	store := dbtest.S3(t)
	a := newAPI(t)
	key := a.newProjectKey()
	for range 3 {
		a.must(a.do("POST", "/v1/events", key, `{"type":"app.x","payload":{"n":1}}`), 202)
	}
	srv := exportAPI(t, store, 0)
	startExportWorker(t, store)
	_, created, _, _ := call(t, srv, "POST", "/v1/exports", key, `{"format":"json","query":{}}`)
	id := created["export_id"].(string)
	waitExport(t, srv, key, id, "succeeded")
	_, _, body, _ := call(t, srv, "GET", "/v1/exports/"+id+"/download?mode=stream", key, "")
	lines := strings.Split(strings.TrimSpace(string(body)), "\n")
	if len(lines) != 3 {
		t.Fatalf("got %d lines: %s", len(lines), body)
	}
	for _, l := range lines {
		var ev map[string]any
		if err := json.Unmarshal([]byte(l), &ev); err != nil || ev["type"] != "app.x" || ev["payload"] == nil {
			t.Fatalf("line %q: %v", l, err)
		}
	}
}

func TestExportRequestRules(t *testing.T) {
	a := newAPI(t)
	key := a.newProjectKey()
	for range 3 {
		a.must(a.do("POST", "/v1/events", key, `{"type":"app.x","payload":{}}`), 202)
	}
	srv := exportAPI(t, dbtest.DeadS3(t), 2) // at most 2 rows; no worker runs

	if status, body, _, _ := call(t, srv, "POST", "/v1/exports", key, `{"format":"csv","query":{}}`); status != 422 ||
		body["error"].(map[string]any)["details"].(map[string]any)["field"] != "query" {
		t.Fatalf("too many rows: %d %v", status, body)
	}
	if status, body, _, _ := call(t, srv, "POST", "/v1/exports", key, `{"format":"xlsx","query":{}}`); status != 422 ||
		body["error"].(map[string]any)["details"].(map[string]any)["field"] != "format" {
		t.Fatalf("bad format: %d %v", status, body)
	}
	if status, _, _, _ := call(t, srv, "POST", "/v1/exports", key, `{"format":"csv","query":{"project_id":"x"}}`); status != 400 {
		t.Fatalf("unknown query field: %d", status)
	}

	_, created, _, _ := call(t, srv, "POST", "/v1/exports", key, `{"format":"csv","query":{"type":"none.such"}}`)
	id := created["export_id"].(string)
	if status, _, _, _ := call(t, srv, "GET", "/v1/exports/"+id+"/download", key, ""); status != 409 {
		t.Fatalf("download before done: %d", status)
	}
	if status, _, _, _ := call(t, srv, "GET", "/v1/exports/"+id+"/download?mode=zip", key, ""); status != 400 {
		t.Fatalf("bad mode: %d", status)
	}
	if status, _, _, _ := call(t, srv, "GET", "/v1/exports/"+id, a.newProjectKey(), ""); status != 404 {
		t.Fatalf("other project: %d", status)
	}
}

func TestExportFailsWhenStorageIsDown(t *testing.T) {
	a := newAPI(t)
	key := a.newProjectKey()
	a.must(a.do("POST", "/v1/events", key, `{"type":"app.x","payload":{}}`), 202)
	dead := dbtest.DeadS3(t)
	srv := exportAPI(t, dead, 0)
	startExportWorker(t, dead)

	_, created, _, _ := call(t, srv, "POST", "/v1/exports", key, `{"format":"csv","query":{}}`)
	failed := waitExport(t, srv, key, created["export_id"].(string), "failed")
	msg, _ := failed["error"].(string)
	if !strings.HasPrefix(msg, "object storage unavailable:") || !strings.HasSuffix(msg, "(after 3 attempts)") || failed["artifact"] != nil {
		t.Fatalf("export = %v", failed)
	}
}
