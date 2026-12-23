//go:build integration

package apitest

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

const testSvixSecret = "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw"

// svixHeaders signs body like Svix does (Resend's webhooks), at time ts.
func svixHeaders(secret, id string, ts time.Time, body string) http.Header {
	key, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, "whsec_"))
	sec := strconv.FormatInt(ts.Unix(), 10)
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id + "." + sec + "." + body))
	return http.Header{
		"Content-Type":   {"application/json"},
		"Svix-Id":        {id},
		"Svix-Timestamp": {sec},
		"Svix-Signature": {"v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))},
	}
}

// A Resend status webhook, signed with Svix, end to end: accepted, typed,
// deduplicated by svix-id, and routed on to the service that wants bounces.
func TestSvixSignedResendWebhook(t *testing.T) {
	a := newAPI(t)
	key := a.newProjectKey()
	hook := a.must(a.do("POST", "/v1/connections", key, `{"name":"resend-status","kind":"webhook_in","config":{
		"auth":"svix","event_type_path":"type","event_type_prefix":"resend.","idempotency_header":"svix-id"},
		"secret":{"key":"`+testSvixSecret+`"}}`), 201)
	path := "/v1/hooks/" + hook.str("id")

	// Bounces go on to the service that sent the email.
	rcv := newReceiver(t)
	out := a.must(a.do("POST", "/v1/connections", key, `{"name":"app","kind":"http_out","config":{"url":"`+rcv.srv.URL+`"}}`), 201)
	a.must(a.do("POST", "/v1/routes", key, `{"name":"bounces","source_connection_id":"`+hook.str("id")+`",
		"event_type":"resend.email.bounced","destination_connection_id":"`+out.str("id")+`"}`), 201)
	a.startWorkers()

	body := `{"type":"email.bounced","created_at":"2026-12-23T08:00:00.000Z","data":{"email_id":"4ef9a417-02e9-4d39-ad75-9611e0fcc33c",
		"from":"Acme <n@acme.com>","to":["bounced@resend.dev"],"subject":"Your receipt","tags":{"tenant":"acme"}}}`
	first := a.must(a.doHeaders("POST", path, svixHeaders(testSvixSecret, "msg_bounce1", time.Now(), body), body), 202)
	tl := a.must(a.do("GET", "/v1/events/"+first.str("event_id"), key, ""), 200)
	if tl.str("type") != "resend.email.bounced" || tl.str("idempotency_key") != hook.str("id")+":msg_bounce1" {
		t.Fatalf("event = %v", tl.body)
	}
	eventually(t, "the bounce to reach the app", func() bool { return rcv.count() == 1 })
	if !strings.Contains(string(rcv.last().body), `"type":"resend.email.bounced"`) {
		t.Fatalf("app got %s", rcv.last().body)
	}

	// Svix retries with the same svix-id (and a new timestamp and signature): a duplicate.
	again := a.must(a.doHeaders("POST", path, svixHeaders(testSvixSecret, "msg_bounce1", time.Now().Add(30*time.Second), body), body), 200)
	if again.str("event_id") != first.str("event_id") || again.body["duplicate"] != true {
		t.Fatalf("redelivery = %v", again.body)
	}

	// Other statuses are recorded with their own types and not routed to the app.
	delivered := strings.Replace(body, "email.bounced", "email.delivered", 1)
	d := a.must(a.doHeaders("POST", path, svixHeaders(testSvixSecret, "msg_ok1", time.Now(), delivered), delivered), 202)
	if a.must(a.do("GET", "/v1/events/"+d.str("event_id"), key, ""), 200).str("type") != "resend.email.delivered" {
		t.Fatal("delivered event type")
	}

	// Refused: wrong secret, a changed body, an old or future timestamp, missing headers.
	other := "whsec_" + base64.StdEncoding.EncodeToString([]byte("another-secret-0123456789"))
	tampered := svixHeaders(testSvixSecret, "msg_x1", time.Now(), body)
	noSig := svixHeaders(testSvixSecret, "msg_x2", time.Now(), body)
	noSig.Del("Svix-Signature")
	for name, c := range map[string]struct {
		h    http.Header
		body string
	}{
		"wrong secret":    {svixHeaders(other, "msg_x3", time.Now(), body), body},
		"changed body":    {tampered, strings.Replace(body, "acme", "evil", 1)},
		"too old":         {svixHeaders(testSvixSecret, "msg_x4", time.Now().Add(-6*time.Minute), body), body},
		"from the future": {svixHeaders(testSvixSecret, "msg_x5", time.Now().Add(6*time.Minute), body), body},
		"no signature":    {noSig, body},
	} {
		if r := a.doHeaders("POST", path, c.h, c.body); r.status != 401 {
			t.Errorf("%s: %d %v", name, r.status, r.body)
		}
	}
	if n := rcv.count(); n != 1 {
		t.Fatalf("the app got %d deliveries, want only the one bounce", n)
	}
}

// A Svix connection needs a whsec_ secret, also when its auth is changed later.
func TestSvixNeedsSigningSecret(t *testing.T) {
	a := newAPI(t)
	key := a.newProjectKey()
	cfg := `"config":{"auth":"svix","event_type_path":"type","idempotency_header":"svix-id"}`
	r := a.do("POST", "/v1/connections", key, `{"name":"a","kind":"webhook_in",`+cfg+`,"secret":{"key":"0123456789abcdef-plain"}}`)
	if a.must(r, 422).errField() != "secret.key" {
		t.Fatalf("plain key: %v", r.body)
	}
	plain := a.must(a.do("POST", "/v1/connections", key, `{"name":"b","kind":"webhook_in",
		"config":{"auth":"hmac_sha256","event_type":"e"},"secret":{"key":"0123456789abcdef-plain"}}`), 201)
	r = a.do("PATCH", "/v1/connections/"+plain.str("id"), key, `{`+cfg+`}`)
	if a.must(r, 422).errField() != "secret.key" {
		t.Fatalf("switching to svix with a plain key: %v", r.body)
	}
	a.must(a.do("PATCH", "/v1/connections/"+plain.str("id"), key, `{`+cfg+`,"secret":{"key":"`+testSvixSecret+`"}}`), 200)
}
