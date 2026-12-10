//go:build e2e

// End-to-end validation of the Synapse MVP with a real Entropy
// (ARCHITECTURE.md §12; acceptance criteria A1–A9). It needs, all running:
// Synapse, Entropy with examples/entropy/entropy.yaml, the probe and the
// receiver. See examples/entropy/README.md.
//
//	go test -tags e2e -run TestEntropyEndToEnd ./examples/entropy/          # A1–A5, A7, A9
//	(stop Entropy)        E2E_ENTROPY_DOWN=1 go test -tags e2e -run TestA6 ./examples/entropy/
//	(stop the storage)    E2E_STORAGE_DOWN=1 go test -tags e2e -run TestA8 ./examples/entropy/
package entropy_e2e

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"synapse/internal/delivery"
)

const signingKey = "entropy-demo-signing-key"

func env(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

var (
	synapseURL  = env("SYNAPSE_URL", "http://127.0.0.1:18080")
	adminToken  = env("SYNAPSE_ADMIN_TOKEN", "dev-admin-token-change-me-0123456789")
	entropyURL  = env("ENTROPY_URL", "http://127.0.0.1:7400")
	receiverURL = env("RECEIVER_URL", "http://127.0.0.1:18099")
	statePath   = env("E2E_STATE", filepath.Join(os.TempDir(), "synapse-entropy-e2e.json"))
)

// state carries what later tests (A6, A8) need from the main run.
type state struct {
	APIKey string `json:"api_key"`
	PollID string `json:"poll_id"`
}

type client struct {
	t     *testing.T
	token string
}

func (c client) req(method, url, body string, out any) int {
	c.t.Helper()
	req, _ := http.NewRequest(method, url, strings.NewReader(body))
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatalf("%s %s: %v", method, url, err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			c.t.Fatalf("%s %s: %d %s", method, url, res.StatusCode, raw)
		}
	}
	return res.StatusCode
}

func (c client) must(method, url, body string, want int, out any) {
	c.t.Helper()
	var raw json.RawMessage
	if got := c.req(method, url, body, &raw); got != want {
		c.t.Fatalf("%s %s: status %d, want %d: %s", method, url, got, want, raw)
	}
	if out != nil {
		_ = json.Unmarshal(raw, out)
	}
}

func eventually(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", timeout, what)
		}
		time.Sleep(time.Second)
	}
}

// runExperiment starts an Entropy experiment and waits for its verdict.
func runExperiment(t *testing.T, name string) (id, verdict string) {
	t.Helper()
	ent := client{t: t}
	var run struct{ ID string }
	ent.must("POST", entropyURL+"/api/experiments/"+name+"/run", "", 200, &run)
	if run.ID == "" {
		ent.must("POST", entropyURL+"/api/experiments/"+name+"/run", "", 202, &run)
	}
	t.Logf("Entropy run %s (%s) started", run.ID, name)
	eventually(t, "Entropy run "+run.ID+" to finish", 3*time.Minute, func() bool {
		var r struct{ State, Verdict string }
		ent.req("GET", entropyURL+"/api/runs/"+run.ID, "", &r)
		verdict = r.Verdict
		return r.State == "done"
	})
	t.Logf("Entropy run %s finished: %s", run.ID, verdict)
	return run.ID, verdict
}

type event struct {
	ID      string
	Status  string
	Payload map[string]any
	Source  *struct {
		ConnectionID string `json:"connection_id"`
	}
	Deliveries []struct {
		ID             string
		Status         string
		Attempts       int
		LastError      *string `json:"last_error"`
		AttemptHistory []struct {
			HTTPStatus *int `json:"http_status"`
			Outcome    string
		} `json:"attempt_history"`
	}
}

// eventFor waits until Synapse has ingested the Entropy run.
func eventFor(t *testing.T, syn client, pollID, runID string) event {
	t.Helper()
	var ev event
	eventually(t, "Synapse to ingest run "+runID, 60*time.Second, func() bool {
		var list struct {
			Items []struct {
				ID             string `json:"id"`
				IdempotencyKey string `json:"idempotency_key"`
			}
		}
		syn.must("GET", synapseURL+"/v1/events?source_connection_id="+pollID+"&limit=200", "", 200, &list)
		for _, it := range list.Items {
			if it.IdempotencyKey == pollID+":"+runID {
				syn.must("GET", synapseURL+"/v1/events/"+it.ID, "", 200, &ev)
				return true
			}
		}
		return false
	})
	return ev
}

func TestEntropyEndToEnd(t *testing.T) {
	admin := client{t: t, token: adminToken}
	ent := client{t: t}
	rcv := client{t: t}
	if code := ent.req("GET", entropyURL+"/api/environment", "", nil); code != 200 {
		t.Fatalf("Entropy is not reachable at %s (status %d)", entropyURL, code)
	}
	rcv.must("POST", receiverURL+"/control?fail=0", "", 200, nil)

	// ── setup, through the API only ─────────────────────────────────────────
	var proj struct{ ID string }
	admin.must("POST", synapseURL+"/v1/admin/projects", fmt.Sprintf(`{"slug":"entropy-e2e-%d","name":"Entropy (e2e)"}`, time.Now().Unix()), 201, &proj)
	var key struct{ Token string }
	admin.must("POST", synapseURL+"/v1/admin/projects/"+proj.ID+"/api-keys", `{"name":"e2e"}`, 201, &key)
	syn := client{t: t, token: key.Token}

	var poll, out struct{ ID string }
	syn.must("POST", synapseURL+"/v1/connections", `{"name":"entropy-runs","kind":"poll_http","config":{
		"list_url":"`+entropyURL+`/api/runs","items_path":"","id_path":"id",
		"ready":[{"path":"state","op":"eq","value":"done"}],
		"detail_url":"`+entropyURL+`/api/runs/{id}","event_type":"entropy.run.finished","interval_sec":5}}`, 201, &poll)
	syn.must("POST", synapseURL+"/v1/connections", `{"name":"ops-webhook","kind":"http_out",
		"config":{"url":"`+receiverURL+`/hook"},"secret":{"signing_key":"`+signingKey+`"}}`, 201, &out)
	syn.must("POST", synapseURL+"/v1/routes", `{"name":"failed-runs","source_connection_id":"`+poll.ID+`",
		"event_type":"entropy.run.finished","filter":[{"path":"payload.verdict","op":"in","value":["failed","inconclusive"]}],
		"max_attempts":3,"destination_connection_id":"`+out.ID+`"}`, 201, nil)
	st, _ := json.Marshal(state{APIKey: key.Token, PollID: poll.ID})
	if err := os.WriteFile(statePath, st, 0o600); err != nil {
		t.Fatal(err)
	}

	var passedRun, failedRun string
	var failedEvent event

	t.Run("A1 passing run is ingested with no route", func(t *testing.T) {
		id, verdict := runExperiment(t, "redis-outage-fails-fast")
		if verdict != "passed" {
			t.Fatalf("expected the experiment to pass, got %s", verdict)
		}
		passedRun = id
		ev := eventFor(t, syn, poll.ID, id)
		if ev.Status != "no_route" || ev.Payload["verdict"] != "passed" || ev.Payload["assertions"] == nil || ev.Source == nil {
			t.Fatalf("event = %+v", ev)
		}
	})

	t.Run("A2 polling again creates no duplicate", func(t *testing.T) {
		var run struct {
			ItemsSeen int `json:"items_seen"`
			ItemsNew  int `json:"items_new"`
		}
		syn.must("POST", synapseURL+"/v1/connections/"+poll.ID+"/poll", "", 200, &run)
		if run.ItemsSeen < 1 || run.ItemsNew != 0 {
			t.Fatalf("poll = %+v", run)
		}
		var list struct {
			Items []struct {
				IdempotencyKey string `json:"idempotency_key"`
			}
		}
		syn.must("GET", synapseURL+"/v1/events?source_connection_id="+poll.ID, "", 200, &list)
		n := 0
		for _, it := range list.Items {
			if it.IdempotencyKey == poll.ID+":"+passedRun {
				n++
			}
		}
		if n != 1 {
			t.Fatalf("run %s has %d events", passedRun, n)
		}
	})

	t.Run("A3 failing run is delivered with a signed envelope", func(t *testing.T) {
		id, verdict := runExperiment(t, "redis-outage-expects-uptime")
		if verdict != "failed" {
			t.Fatalf("expected the experiment to fail, got %s", verdict)
		}
		failedRun = id
		var ev event
		eventually(t, "event delivered", 60*time.Second, func() bool {
			ev = eventFor(t, syn, poll.ID, id)
			return ev.Status == "delivered"
		})
		var got []struct {
			EventID   string          `json:"event_id"`
			Signature string          `json:"signature"`
			Body      json.RawMessage `json:"body"`
		}
		rcv.must("GET", receiverURL+"/received", "", 200, &got)
		for _, d := range got {
			if d.EventID != ev.ID {
				continue
			}
			var ts int64
			fmt.Sscanf(d.Signature, "t=%d,", &ts)
			if delivery.Sign(signingKey, time.Unix(ts, 0), d.Body) != d.Signature {
				t.Fatalf("signature does not verify: %s", d.Signature)
			}
			var env struct {
				Type    string
				Payload map[string]any
			}
			_ = json.Unmarshal(d.Body, &env)
			if env.Type != "entropy.run.finished" || env.Payload["id"] != id {
				t.Fatalf("envelope = %s", d.Body)
			}
			return
		}
		t.Fatalf("receiver never got event %s", ev.ID)
	})

	t.Run("A4 receiver failing: retries, then dead with every attempt shown", func(t *testing.T) {
		rcv.must("POST", receiverURL+"/control?fail=503", "", 200, nil)
		id, _ := runExperiment(t, "redis-outage-expects-uptime")
		eventually(t, "event failed after retries", 3*time.Minute, func() bool {
			failedEvent = eventFor(t, syn, poll.ID, id)
			return failedEvent.Status == "failed"
		})
		d := failedEvent.Deliveries[0]
		if d.Status != "dead" || d.Attempts != 3 || len(d.AttemptHistory) != 3 || d.LastError == nil || *d.LastError != "HTTP 503 Service Unavailable" {
			t.Fatalf("delivery = %+v", d)
		}
		for _, a := range d.AttemptHistory {
			if a.HTTPStatus == nil || *a.HTTPStatus != 503 || a.Outcome != "retryable_error" {
				t.Fatalf("attempt = %+v", a)
			}
		}
	})

	t.Run("A5 manual retry after recovery delivers", func(t *testing.T) {
		rcv.must("POST", receiverURL+"/control?fail=0", "", 200, nil)
		syn.must("POST", synapseURL+"/v1/deliveries/"+failedEvent.Deliveries[0].ID+"/retry", "", 202, nil)
		var ev event
		eventually(t, "event delivered after retry", 60*time.Second, func() bool {
			syn.must("GET", synapseURL+"/v1/events/"+failedEvent.ID, "", 200, &ev)
			return ev.Status == "delivered"
		})
		if ev.Deliveries[0].Status != "succeeded" {
			t.Fatalf("delivery = %+v", ev.Deliveries[0])
		}
	})

	t.Run("A7 CSV export of the runs, downloaded", func(t *testing.T) {
		var created struct {
			ExportID string `json:"export_id"`
		}
		syn.must("POST", synapseURL+"/v1/exports", `{"format":"csv","query":{"type":"entropy.run.finished"},
			"fields":["payload.experiment","payload.verdict","payload.reason"]}`, 202, &created)
		var x struct {
			Status   string
			RowCount *int `json:"row_count"`
			Error    *string
		}
		eventually(t, "export succeeded", 60*time.Second, func() bool {
			syn.must("GET", synapseURL+"/v1/exports/"+created.ExportID, "", 200, &x)
			return x.Status == "succeeded" || x.Status == "failed"
		})
		if x.Status != "succeeded" || x.RowCount == nil || *x.RowCount < 3 {
			t.Fatalf("export = %+v", x)
		}
		req, _ := http.NewRequest("GET", synapseURL+"/v1/exports/"+created.ExportID+"/download", nil)
		req.Header.Set("Authorization", "Bearer "+key.Token)
		res, err := http.DefaultClient.Do(req) // follows the 302 to the presigned object storage URL
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		recs, err := csv.NewReader(res.Body).ReadAll()
		if err != nil || res.StatusCode != 200 {
			t.Fatalf("download: %d %v", res.StatusCode, err)
		}
		if strings.Join(recs[0][4:], ",") != "payload.experiment,payload.verdict,payload.reason" || len(recs)-1 != *x.RowCount {
			t.Fatalf("csv header %v, %d rows", recs[0], len(recs)-1)
		}
		seen := map[string]bool{}
		for _, r := range recs[1:] {
			seen[r[5]] = true
		}
		if !seen["passed"] || !seen["failed"] {
			t.Fatalf("verdicts in csv: %v", seen)
		}
	})

	t.Run("A9 another project's key can't see Entropy events", func(t *testing.T) {
		var other struct{ ID string }
		admin.must("POST", synapseURL+"/v1/admin/projects", fmt.Sprintf(`{"slug":"e2e-other-%d","name":"Other"}`, time.Now().UnixNano()), 201, &other)
		var k struct{ Token string }
		admin.must("POST", synapseURL+"/v1/admin/projects/"+other.ID+"/api-keys", `{"name":"x"}`, 201, &k)
		outsider := client{t: t, token: k.Token}
		outsider.must("GET", synapseURL+"/v1/events/"+failedEvent.ID, "", 404, nil)
		outsider.must("GET", synapseURL+"/v1/connections/"+poll.ID+"/health", "", 404, nil)
	})

	var h struct{ Status string }
	syn.must("GET", synapseURL+"/v1/connections/"+poll.ID+"/health", "", 200, &h)
	t.Logf("poll connection health with Entropy up: %s; runs %s (passed) and %s (failed)", h.Status, passedRun, failedRun)
}

func loadState(t *testing.T) (state, client) {
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("run TestEntropyEndToEnd first: %v", err)
	}
	var s state
	_ = json.Unmarshal(raw, &s)
	return s, client{t: t, token: s.APIKey}
}

func TestA6EntropyDown(t *testing.T) {
	if os.Getenv("E2E_ENTROPY_DOWN") != "1" {
		t.Skip("stop Entropy, then run with E2E_ENTROPY_DOWN=1")
	}
	s, syn := loadState(t)
	var h struct {
		Status    string
		LastError *struct{ Message string } `json:"last_error"`
	}
	for i := range 3 {
		syn.must("POST", synapseURL+"/v1/connections/"+s.PollID+"/poll", "", 200, nil)
		syn.must("GET", synapseURL+"/v1/connections/"+s.PollID+"/health", "", 200, &h)
		t.Logf("after failed poll %d: %s", i+1, h.Status)
		if i == 0 && h.Status != "degraded" && h.Status != "down" {
			t.Fatalf("after one failed poll: %s", h.Status)
		}
	}
	if h.Status != "down" || h.LastError == nil || !strings.Contains(strings.ToLower(h.LastError.Message), "refused") {
		t.Fatalf("health = %+v", h)
	}
	t.Logf("last_error: %s", h.LastError.Message)
}

func TestA8StorageDown(t *testing.T) {
	if os.Getenv("E2E_STORAGE_DOWN") != "1" {
		t.Skip("stop the object storage, then run with E2E_STORAGE_DOWN=1")
	}
	_, syn := loadState(t)
	var created struct {
		ExportID string `json:"export_id"`
	}
	syn.must("POST", synapseURL+"/v1/exports", `{"format":"csv","query":{}}`, 202, &created)
	var x struct {
		Status string
		Error  *string
	}
	eventually(t, "export to fail", 3*time.Minute, func() bool {
		syn.must("GET", synapseURL+"/v1/exports/"+created.ExportID, "", 200, &x)
		return x.Status == "failed" || x.Status == "succeeded"
	})
	if x.Status != "failed" || x.Error == nil || !strings.HasPrefix(*x.Error, "object storage unavailable") {
		t.Fatalf("export = %+v", x)
	}
	t.Logf("error: %s", *x.Error)
}
