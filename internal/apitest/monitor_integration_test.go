//go:build integration

package apitest

import (
	"strings"
	"testing"
)

func items(r resp) []map[string]any {
	raw, _ := r.body["items"].([]any)
	out := make([]map[string]any, len(raw))
	for i, v := range raw {
		out[i] = v.(map[string]any)
	}
	return out
}

func (a *api) health(key, connID string) resp {
	a.t.Helper()
	return a.must(a.do("GET", "/v1/connections/"+connID+"/health", key, ""), 200)
}

func TestEventListAndTimeline(t *testing.T) {
	a := newAPI(t)
	key := a.newProjectKey()
	rcv := newReceiver(t)
	rcv.status.Store(503)
	a.setupRoute(key, rcv, 2, "")
	a.startWorkers()

	failed := a.must(a.do("POST", "/v1/events", key, `{"type":"order.created","payload":{"n":1}}`), 202).str("event_id")
	other := a.must(a.do("POST", "/v1/events", key, `{"type":"order.cancelled","payload":{"n":2}}`), 202).str("event_id")
	eventually(t, "both events failed", func() bool {
		return a.eventStatus(failed) == "failed" && a.eventStatus(other) == "failed"
	})

	// List: newest first, filters, pagination, no payloads.
	all := items(a.must(a.do("GET", "/v1/events", key, ""), 200))
	if len(all) != 2 || all[0]["id"] != other || all[1]["id"] != failed || all[0]["payload"] != nil {
		t.Fatalf("list = %v", all)
	}
	if got := items(a.must(a.do("GET", "/v1/events?type=order.created", key, ""), 200)); len(got) != 1 || got[0]["id"] != failed {
		t.Fatalf("type filter = %v", got)
	}
	if got := items(a.must(a.do("GET", "/v1/events?status=delivered", key, ""), 200)); len(got) != 0 {
		t.Fatalf("status filter = %v", got)
	}
	page := a.must(a.do("GET", "/v1/events?limit=1", key, ""), 200)
	next, _ := page.body["next_cursor"].(string)
	if len(items(page)) != 1 || next == "" {
		t.Fatalf("page 1 = %v", page.body)
	}
	if got := items(a.must(a.do("GET", "/v1/events?limit=1&cursor="+next, key, ""), 200)); len(got) != 1 || got[0]["id"] != failed {
		t.Fatalf("page 2 = %v", got)
	}
	a.must(a.do("GET", "/v1/events?status=lost", key, ""), 400)
	a.must(a.do("GET", "/v1/events?from=yesterday", key, ""), 400)

	// Timeline: the delivery, its attempts and their details.
	tl := a.must(a.do("GET", "/v1/events/"+failed, key, ""), 200)
	if tl.str("status") != "failed" || tl.body["source"] != nil || tl.body["payload"].(map[string]any)["n"] != 1.0 {
		t.Fatalf("timeline = %v", tl.body)
	}
	ds := tl.body["deliveries"].([]any)
	if len(ds) != 1 {
		t.Fatalf("deliveries = %v", ds)
	}
	d := ds[0].(map[string]any)
	hist := d["attempt_history"].([]any)
	if d["status"] != "dead" || d["attempts"] != 2.0 || d["last_error"] != "HTTP 503 Service Unavailable" ||
		d["destination"] == nil || d["route"] == "" || len(hist) != 2 {
		t.Fatalf("delivery = %v", d)
	}
	first := hist[0].(map[string]any)
	if first["attempt"] != 1.0 || first["http_status"] != 503.0 || first["outcome"] != "retryable_error" ||
		!strings.Contains(first["response_excerpt"].(string), "from receiver") {
		t.Fatalf("attempt 1 = %v", first)
	}

	// Another project sees nothing.
	other2 := a.newProjectKey()
	a.must(a.do("GET", "/v1/events/"+failed, other2, ""), 404)
	if got := items(a.must(a.do("GET", "/v1/events", other2, ""), 200)); len(got) != 0 {
		t.Fatalf("other project lists %d events", len(got))
	}
}

func TestDestinationHealth(t *testing.T) {
	a := newAPI(t)
	key := a.newProjectKey()
	rcv := newReceiver(t)
	rcv.status.Store(503)
	dest := a.setupRoute(key, rcv, 3, "")

	if h := a.health(key, dest); h.str("status") != "unknown" || h.body["polls"] != nil || h.body["events"] != nil {
		t.Fatalf("before any delivery: %v", h.body)
	}
	a.startWorkers()

	ev := a.must(a.do("POST", "/v1/events", key, `{"type":"app.x","payload":{}}`), 202).str("event_id")
	eventually(t, "event failed", func() bool { return a.eventStatus(ev) == "failed" })
	h := a.health(key, dest)
	ds := h.body["deliveries"].(map[string]any)
	if h.str("status") != "down" || ds["succeeded"] != 0.0 || ds["retried"] != 2.0 || ds["dead"] != 1.0 ||
		h.body["last_error"].(map[string]any)["message"] != "HTTP 503 Service Unavailable" || h.body["last_success_at"] != nil {
		t.Fatalf("after 3 failures: %v", h.body)
	}

	rcv.status.Store(200)
	ok := a.must(a.do("POST", "/v1/events", key, `{"type":"app.x","payload":{}}`), 202).str("event_id")
	eventually(t, "event delivered", func() bool { return a.eventStatus(ok) == "delivered" })
	h = a.health(key, dest)
	if h.str("status") != "degraded" || h.body["last_success_at"] == nil || h.body["deliveries"].(map[string]any)["p95_ms"] == nil {
		t.Fatalf("after a success: %v", h.body)
	}

	a.must(a.do("GET", "/v1/connections/"+dest+"/health?window=1m", key, ""), 400)
	a.must(a.do("GET", "/v1/connections/"+dest+"/health", a.newProjectKey(), ""), 404)
}

func TestPollHealth(t *testing.T) {
	a := newAPI(t)
	key := a.newProjectKey()
	app := newFakeApp(t, run("r1", "done", "passed"))
	conn := a.pollConnection(key, app, "")

	app.listStatus.Store(503)
	for range 3 {
		a.pollNow(key, conn)
	}
	h := a.health(key, conn)
	if h.str("status") != "down" || h.body["polls"].(map[string]any)["failed"] != 3.0 ||
		h.body["last_error"].(map[string]any)["message"] != "list: HTTP 503 Service Unavailable" {
		t.Fatalf("after 3 failed polls: %v", h.body)
	}

	app.listStatus.Store(200)
	a.pollNow(key, conn)
	h = a.health(key, conn)
	polls := h.body["polls"].(map[string]any)
	if h.str("status") != "degraded" || h.body["last_success_at"] == nil || polls["total"] != 4.0 || polls["items_new"] != 1.0 ||
		h.body["events"].(map[string]any)["received"] != 1.0 {
		t.Fatalf("after a good poll: %v", h.body)
	}
}

func TestWebhookHealth(t *testing.T) {
	a := newAPI(t)
	key := a.newProjectKey()
	hook := a.must(a.do("POST", "/v1/connections", key, `{"name":"tok","kind":"webhook_in",
		"config":{"auth":"token","event_type":"ping.received"},"secret":{"key":"token-0123456789abcdef"}}`), 201).str("id")
	if h := a.health(key, hook); h.str("status") != "unknown" {
		t.Fatalf("before: %v", h.body)
	}
	a.must(a.doHeaders("POST", "/v1/hooks/"+hook, map[string][]string{"Authorization": {"Bearer token-0123456789abcdef"}}, `{"a":1}`), 202)
	if h := a.health(key, hook); h.str("status") != "healthy" || h.body["events"].(map[string]any)["received"] != 1.0 {
		t.Fatalf("after: %v", h.body)
	}
}

func TestSummaryReport(t *testing.T) {
	a := newAPI(t)
	key := a.newProjectKey()
	rcv := newReceiver(t)
	rcv.status.Store(503)
	a.setupRoute(key, rcv, 2, "")
	a.startWorkers()

	dead := a.must(a.do("POST", "/v1/events", key, `{"type":"order.created","payload":{}}`), 202).str("event_id")
	eventually(t, "first event failed", func() bool { return a.eventStatus(dead) == "failed" })
	rcv.status.Store(200)
	ok := a.must(a.do("POST", "/v1/events", key, `{"type":"order.created","payload":{}}`), 202).str("event_id")
	eventually(t, "second event delivered", func() bool { return a.eventStatus(ok) == "delivered" })

	s := a.must(a.do("GET", "/v1/reports/summary", key, ""), 200)
	ev := s.body["events"].(map[string]any)
	byStatus := ev["by_status"].(map[string]any)
	if ev["total"] != 2.0 || byStatus["failed"] != 1.0 || byStatus["delivered"] != 1.0 ||
		ev["by_type"].(map[string]any)["order.created"] != 2.0 {
		t.Fatalf("events = %v", ev)
	}
	ds := s.body["deliveries"].(map[string]any)
	if ds["succeeded"] != 1.0 || ds["dead"] != 1.0 || ds["retries"] != 1.0 || ds["success_rate"] != 0.5 {
		t.Fatalf("deliveries = %v", ds)
	}
	top := s.body["top_errors"].([]any)
	if len(top) != 1 || top[0].(map[string]any)["error"] != "HTTP 503 Service Unavailable" || top[0].(map[string]any)["count"] != 2.0 {
		t.Fatalf("top_errors = %v", top)
	}
	if s.body["latency_ms"].(map[string]any)["p50"] == nil {
		t.Fatalf("latency = %v", s.body["latency_ms"])
	}

	// An empty project reports zeros, not nulls, where counts are expected.
	empty := a.must(a.do("GET", "/v1/reports/summary", a.newProjectKey(), ""), 200)
	if empty.body["events"].(map[string]any)["total"] != 0.0 || empty.body["deliveries"].(map[string]any)["success_rate"] != nil {
		t.Fatalf("empty summary = %v", empty.body)
	}
	a.must(a.do("GET", "/v1/reports/summary?from=2026-12-02T00:00:00Z&to=2026-12-01T00:00:00Z", key, ""), 400)
}
