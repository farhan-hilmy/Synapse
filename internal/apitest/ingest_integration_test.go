//go:build integration

package apitest

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"synapse/internal/platform/dbtest"
)

type deliveryRow struct {
	routeName, status string
	maxAttempts       int
}

func (a *api) deliveries(eventID string) []deliveryRow {
	a.t.Helper()
	rows, err := dbtest.Pool(a.t).Query(context.Background(),
		`SELECT route_name, status, max_attempts FROM msg.deliveries WHERE event_id = $1 ORDER BY route_name`, eventID)
	if err != nil {
		a.t.Fatal(err)
	}
	defer rows.Close()
	var out []deliveryRow
	for rows.Next() {
		var d deliveryRow
		if err := rows.Scan(&d.routeName, &d.status, &d.maxAttempts); err != nil {
			a.t.Fatal(err)
		}
		out = append(out, d)
	}
	return out
}

func (a *api) eventCount(key string) int {
	a.t.Helper()
	var n int
	if err := dbtest.Pool(a.t).QueryRow(context.Background(),
		`SELECT count(*) FROM msg.events WHERE idempotency_key = $1`, key).Scan(&n); err != nil {
		a.t.Fatal(err)
	}
	return n
}

func TestIngestRoutesAndIdempotency(t *testing.T) {
	a := newAPI(t)
	key := a.newProjectKey()
	out := a.must(a.do("POST", "/v1/connections", key, outBody), 201)
	a.must(a.do("POST", "/v1/routes", key, `{"name":"failed-orders","event_type":"app.order.done",
		"filter":[{"path":"payload.verdict","op":"eq","value":"failed"}],"max_attempts":3,
		"destination_connection_id":"`+out.str("id")+`"}`), 201)
	a.must(a.do("POST", "/v1/routes", key, `{"name":"everything","destination_connection_id":"`+out.str("id")+`"}`), 201)
	a.must(a.do("POST", "/v1/routes", key, `{"name":"off","enabled":false,"destination_connection_id":"`+out.str("id")+`"}`), 201)

	// Matches both enabled routes.
	r := a.must(a.do("POST", "/v1/events", key, `{"type":"app.order.done","payload":{"verdict":"failed"}}`), 202)
	if r.str("status") != "pending" || r.body["duplicate"] != false {
		t.Fatalf("ingest: %v", r.body)
	}
	got := a.deliveries(r.str("event_id"))
	if len(got) != 2 || got[0] != (deliveryRow{"everything", "pending", 5}) || got[1] != (deliveryRow{"failed-orders", "pending", 3}) {
		t.Fatalf("deliveries = %+v", got)
	}

	// Matches only the catch-all route.
	r = a.must(a.do("POST", "/v1/events", key, `{"type":"app.order.done","payload":{"verdict":"passed"}}`), 202)
	if got := a.deliveries(r.str("event_id")); len(got) != 1 || got[0].routeName != "everything" {
		t.Fatalf("deliveries = %+v", got)
	}

	// Duplicate idempotency key: same event, 200, no new deliveries.
	h := http.Header{"Authorization": {"Bearer " + key}, "Idempotency-Key": {"order-42"}}
	first := a.must(a.doHeaders("POST", "/v1/events", h, `{"type":"app.order.done","payload":{"n":1}}`), 202)
	again := a.must(a.doHeaders("POST", "/v1/events", h, `{"type":"app.order.done","payload":{"n":2}}`), 200)
	if again.str("event_id") != first.str("event_id") || again.body["duplicate"] != true || again.str("status") != "pending" {
		t.Fatalf("duplicate: first %v, again %v", first.body, again.body)
	}
	if n := len(a.deliveries(first.str("event_id"))); n != 1 {
		t.Fatalf("duplicate created deliveries: %d", n)
	}
}

func TestIngestNoRoute(t *testing.T) {
	a := newAPI(t)
	key := a.newProjectKey()
	r := a.must(a.do("POST", "/v1/events", key, `{"type":"app.x","payload":{}}`), 202)
	if r.str("status") != "no_route" || len(a.deliveries(r.str("event_id"))) != 0 {
		t.Fatalf("no route: %v", r.body)
	}
	var completed bool
	_ = dbtest.Pool(t).QueryRow(context.Background(),
		`SELECT completed_at IS NOT NULL FROM msg.events WHERE id = $1`, r.str("event_id")).Scan(&completed)
	if !completed {
		t.Fatal("no_route event should be complete at once")
	}
}

func TestIngestConcurrentDuplicates(t *testing.T) {
	a := newAPI(t)
	key := a.newProjectKey()
	idem := "concurrent-" + key[4:12]
	h := http.Header{"Authorization": {"Bearer " + key}, "Idempotency-Key": {idem}}

	const n = 10
	ids := make(chan string, n)
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			req, _ := http.NewRequest("POST", a.srv.URL+"/v1/events", strings.NewReader(`{"type":"app.x","payload":{}}`))
			req.Header = h.Clone()
			res, err := a.srv.Client().Do(req)
			if err != nil {
				t.Error(err)
				return
			}
			defer res.Body.Close()
			if res.StatusCode != 202 && res.StatusCode != 200 {
				t.Errorf("status %d", res.StatusCode)
			}
			ids <- fmt.Sprint(res.StatusCode)
		})
	}
	wg.Wait()
	close(ids)
	created := 0
	for s := range ids {
		if s == "202" {
			created++
		}
	}
	if created != 1 || a.eventCount(idem) != 1 {
		t.Fatalf("%d requests created an event and %d events exist; want exactly 1", created, a.eventCount(idem))
	}
}

func TestIngestValidation(t *testing.T) {
	a := newAPI(t)
	key := a.newProjectKey()
	cases := []struct {
		body   string
		status int
		field  string
	}{
		{`{"type":"Bad Type","payload":{}}`, 422, "type"},
		{`{"type":"a","payload":[1]}`, 422, "payload"},
		{`{"type":"a"}`, 422, "payload"},
		{`{"type":"a","payload":{},"project_id":"x"}`, 400, ""},
		{`{"type":"a","payload":{"s":"` + strings.Repeat("x", 1<<20) + `"}}`, 413, ""},
	}
	for _, tc := range cases {
		r := a.do("POST", "/v1/events", key, tc.body)
		if r.status != tc.status || r.errField() != tc.field {
			t.Errorf("%.60s: got %d %v, want %d %q", tc.body, r.status, r.body["error"], tc.status, tc.field)
		}
	}
	a.must(a.do("POST", "/v1/events", "", `{"type":"a","payload":{}}`), 401)
}

func hmacHex(key, body string) string {
	m := hmac.New(sha256.New, []byte(key))
	m.Write([]byte(body))
	return hex.EncodeToString(m.Sum(nil))
}

func TestWebhookIngest(t *testing.T) {
	a := newAPI(t)
	key := a.newProjectKey()
	const secret = "webhook-secret-0123456789"
	hook := a.must(a.do("POST", "/v1/connections", key, `{"name":"orders-hook","kind":"webhook_in",
		"config":{"auth":"hmac_sha256","event_type_path":"type","idempotency_path":"id"},
		"secret":{"key":"`+secret+`"}}`), 201)
	out := a.must(a.do("POST", "/v1/connections", key, outBody), 201)
	a.must(a.do("POST", "/v1/routes", key, `{"name":"from-hook","source_connection_id":"`+hook.str("id")+`",
		"destination_connection_id":"`+out.str("id")+`"}`), 201)
	path := "/v1/hooks/" + hook.str("id")

	body := `{"id":"evt_1","type":"order.created","total":10}`
	signed := http.Header{"X-Signature": {"sha256=" + hmacHex(secret, body)}}

	r := a.must(a.doHeaders("POST", path, signed, body), 202)
	if r.str("status") != "pending" || len(a.deliveries(r.str("event_id"))) != 1 {
		t.Fatalf("webhook ingest: %v", r.body)
	}
	// The source-scoped route only fires for this webhook, not for the direct API.
	direct := a.must(a.do("POST", "/v1/events", key, `{"type":"order.created","payload":{}}`), 202)
	if direct.str("status") != "no_route" {
		t.Fatalf("direct API matched a source-scoped route: %v", direct.body)
	}
	// Same body id again: duplicate.
	again := a.must(a.doHeaders("POST", path, signed, body), 200)
	if again.str("event_id") != r.str("event_id") {
		t.Fatalf("webhook duplicate: %v", again.body)
	}
	if a.eventCount(hook.str("id")+":evt_1") != 1 {
		t.Fatal("idempotency key not namespaced by connection")
	}

	// Bad signature, missing signature, unknown and disabled webhooks.
	a.must(a.doHeaders("POST", path, http.Header{"X-Signature": {hmacHex("wrong-secret-0123456789", body)}}, body), 401)
	a.must(a.doHeaders("POST", path, http.Header{}, body), 401)
	a.must(a.doHeaders("POST", "/v1/hooks/"+out.str("id"), signed, body), 404) // not a webhook_in
	a.must(a.doHeaders("POST", "/v1/hooks/not-a-uuid", signed, body), 404)
	a.must(a.do("PATCH", "/v1/connections/"+hook.str("id"), key, `{"enabled":false}`), 200)
	a.must(a.doHeaders("POST", path, signed, body), 404)
	a.must(a.do("PATCH", "/v1/connections/"+hook.str("id"), key, `{"enabled":true}`), 200)

	// Signed but invalid bodies.
	for b, field := range map[string]string{
		`[1,2]`:                        "body",
		`{"id":"x","type":"Bad Type"}`: "body.type",
		`{"id":"x"}`:                   "body.type",
	} {
		r := a.doHeaders("POST", path, http.Header{"X-Signature": {hmacHex(secret, b)}}, b)
		if r.status != 422 || r.errField() != field {
			t.Errorf("%s: got %d %v, want 422 %s", b, r.status, r.body, field)
		}
	}
}

func TestWebhookTokenAuth(t *testing.T) {
	a := newAPI(t)
	key := a.newProjectKey()
	hook := a.must(a.do("POST", "/v1/connections", key, `{"name":"tok","kind":"webhook_in",
		"config":{"auth":"token","event_type":"ping.received"},"secret":{"key":"token-0123456789abcdef"}}`), 201)
	path := "/v1/hooks/" + hook.str("id")
	a.must(a.doHeaders("POST", path, http.Header{"Authorization": {"Bearer token-0123456789abcdef"}}, `{"a":1}`), 202)
	a.must(a.doHeaders("POST", path, http.Header{"Authorization": {"Bearer nope"}}, `{"a":1}`), 401)
	// Without an id path or header, the body hash deduplicates.
	a.must(a.doHeaders("POST", path, http.Header{"Authorization": {"Bearer token-0123456789abcdef"}}, `{"a":1}`), 200)
}
