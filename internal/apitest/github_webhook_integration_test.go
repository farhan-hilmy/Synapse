//go:build integration

package apitest

import (
	"net/http"
	"testing"
)

// GitHub signs the raw body in X-Hub-Signature-256 ("sha256=<hex>") and puts
// the event type and delivery id in headers. This checks that shape without
// needing GitHub itself; examples/github does the real thing.
func TestGitHubStyleWebhook(t *testing.T) {
	a := newAPI(t)
	key := a.newProjectKey()
	const secret = "github-webhook-secret-0123"
	hook := a.must(a.do("POST", "/v1/connections", key, `{"name":"github","kind":"webhook_in","config":{
		"auth":"hmac_sha256","signature_header":"X-Hub-Signature-256",
		"event_type_header":"X-GitHub-Event","event_type_prefix":"github.",
		"idempotency_header":"X-GitHub-Delivery"},"secret":{"key":"`+secret+`"}}`), 201)
	path := "/v1/hooks/" + hook.str("id")

	body := `{"ref":"refs/heads/main","after":"abc123","repository":{"full_name":"o/r"}}`
	headers := func(event, delivery, sig string) http.Header {
		h := http.Header{"X-Hub-Signature-256": {sig}, "Content-Type": {"application/json"}}
		if event != "" {
			h.Set("X-GitHub-Event", event)
		}
		if delivery != "" {
			h.Set("X-GitHub-Delivery", delivery)
		}
		return h
	}
	sig := "sha256=" + hmacHex(secret, body)

	first := a.must(a.doHeaders("POST", path, headers("push", "d-1", sig), body), 202)
	tl := a.must(a.do("GET", "/v1/events/"+first.str("event_id"), key, ""), 200)
	if tl.str("type") != "github.push" || tl.str("idempotency_key") != hook.str("id")+":d-1" {
		t.Fatalf("event = %v", tl.body)
	}

	// GitHub's redelivery reuses the delivery id: a duplicate.
	again := a.must(a.doHeaders("POST", path, headers("push", "d-1", sig), body), 200)
	if again.str("event_id") != first.str("event_id") || again.body["duplicate"] != true {
		t.Fatalf("redelivery = %v", again.body)
	}
	// A new delivery of the same body is a new event.
	a.must(a.doHeaders("POST", path, headers("push", "d-2", sig), body), 202)

	// Wrong secret; no event header.
	a.must(a.doHeaders("POST", path, headers("push", "d-3", "sha256="+hmacHex("not-the-secret-000000", body)), body), 401)
	r := a.doHeaders("POST", path, headers("", "d-4", sig), body)
	if a.must(r, 422).errField() != "header.X-GitHub-Event" {
		t.Fatalf("missing event header: %v", r.body)
	}
}
