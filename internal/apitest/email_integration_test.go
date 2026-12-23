//go:build integration

package apitest

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"synapse/internal/connection"
	"synapse/internal/delivery"
	"synapse/internal/platform/dbtest"
	"synapse/internal/platform/outbound"
	"synapse/internal/project"
)

// fakeResend records the emails it is asked to send and answers with the
// responses the test queues (200 {"id": ...} when the queue is empty).
type fakeResend struct {
	srv     *httptest.Server
	mu      sync.Mutex
	reqs    []resendReq
	answers []resendAnswer
}

type resendReq struct {
	auth, idempotencyKey string
	body                 map[string]any
}

type resendAnswer struct {
	status int
	body   string
}

func newFakeResend(t *testing.T) *fakeResend {
	f := &fakeResend{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		f.mu.Lock()
		f.reqs = append(f.reqs, resendReq{r.Header.Get("Authorization"), r.Header.Get("Idempotency-Key"), body})
		a := resendAnswer{200, `{"id":"email_` + r.Header.Get("Idempotency-Key")[:8] + `"}`}
		if len(f.answers) > 0 {
			a, f.answers = f.answers[0], f.answers[1:]
		}
		f.mu.Unlock()
		if r.URL.Path != "/emails" || r.Method != http.MethodPost {
			a = resendAnswer{404, `{"name":"not_found","message":"wrong path"}`}
		}
		w.WriteHeader(a.status)
		_, _ = w.Write([]byte(a.body))
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeResend) queue(as ...resendAnswer) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answers = append(f.answers, as...)
}

func (f *fakeResend) requests() []resendReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]resendReq(nil), f.reqs...)
}

// startEmailWorkers runs a delivery pool that sends email to the fake Resend.
// platformKey is the platform email account's key ("" = none).
func (a *api) startEmailWorkers(resendURL, platformKey string) {
	pool := dbtest.Pool(a.t)
	dp := delivery.NewPool(delivery.NewRepo(pool), connection.NewStore(pool), project.NewStore(pool), a.sealer, outbound.NewClient(false),
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		delivery.Options{Workers: 2, PollInterval: 20 * time.Millisecond, BaseDelay: 20 * time.Millisecond,
			MaxDelay: 100 * time.Millisecond, ReapInterval: 50 * time.Millisecond, Lease: 5 * time.Second,
			ResendURL: resendURL, PlatformEmailKey: platformKey})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { dp.Run(ctx); close(done) }()
	a.t.Cleanup(func() { cancel(); <-done })
}

const testResendKey = "re_integration_test_key_0123456789"

// setupEmail creates an email_out connection and a route of email.send events to it.
func (a *api) setupEmail(key, extraConfig string, maxAttempts int) (connID string) {
	c := a.must(a.do("POST", "/v1/connections", key, `{"name":"email","kind":"email_out",
		"config":{"provider":"resend","from":"Acme <n@acme.com>"`+extraConfig+`},
		"secret":{"api_key":"`+testResendKey+`"}}`), 201)
	a.must(a.do("POST", "/v1/routes", key, `{"name":"email","event_type":"email.send","max_attempts":`+itoa(maxAttempts)+`,
		"destination_connection_id":"`+c.str("id")+`"}`), 201)
	return c.str("id")
}

func (a *api) sendEmail(key, payload string) string {
	a.t.Helper()
	return a.must(a.do("POST", "/v1/events", key, `{"type":"email.send","payload":`+payload+`}`), 202).str("event_id")
}

func TestEmailIsSentThroughResend(t *testing.T) {
	a := newAPI(t)
	f := newFakeResend(t)
	a.startEmailWorkers(f.srv.URL, "")
	key := a.newProjectKey()
	slug := a.must(a.do("GET", "/v1/project", key, ""), 200).str("slug")
	connID := a.setupEmail(key, `,"reply_to":["support@acme.com"]`, 3)

	// The secret is never shown.
	c := a.must(a.do("GET", "/v1/connections/"+connID, key, ""), 200)
	if c.body["has_secret"] != true || strings.Contains(c.str("config"), "re_") {
		t.Fatalf("connection: %v", c.body)
	}
	raw, _ := json.Marshal(c.body)
	if strings.Contains(string(raw), testResendKey) {
		t.Fatalf("API key in the response: %s", raw)
	}

	eventID := a.sendEmail(key, `{"to":"customer@example.com","subject":"Your receipt","html":"<p>Thanks</p>","tags":{"kind":"receipt"}}`)
	eventually(t, "the email to be delivered", func() bool { return a.eventStatus(eventID) == "delivered" })

	reqs := f.requests()
	if len(reqs) != 1 {
		t.Fatalf("%d requests to Resend", len(reqs))
	}
	r := reqs[0]
	d := a.deliveryOf(eventID)
	if r.auth != "Bearer "+testResendKey || r.idempotencyKey != d.id {
		t.Fatalf("auth %q, idempotency key %q (delivery %s)", r.auth, r.idempotencyKey, d.id)
	}
	b, _ := json.Marshal(r.body)
	for _, want := range []string{`"from":"Acme \u003cn@acme.com\u003e"`, `"to":["customer@example.com"]`, `"reply_to":["support@acme.com"]`,
		`"subject":"Your receipt"`, `{"name":"kind","value":"receipt"}`, `{"name":"tenant","value":"` + slug + `"}`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("Resend body %s\n lacks %s", b, want)
		}
	}

	// The timeline shows Resend's answer, including the email's ID.
	tl := a.must(a.do("GET", "/v1/events/"+eventID, key, ""), 200)
	att := tl.body["deliveries"].([]any)[0].(map[string]any)["attempt_history"].([]any)[0].(map[string]any)
	if att["outcome"] != "success" || !strings.Contains(att["response_excerpt"].(string), `"id":"email_`) {
		t.Fatalf("attempt: %v", att)
	}

	// The connection's health counts the delivery.
	h := a.must(a.do("GET", "/v1/connections/"+connID+"/health", key, ""), 200)
	if h.str("status") != "healthy" || h.body["deliveries"].(map[string]any)["succeeded"] != float64(1) {
		t.Fatalf("health: %v", h.body)
	}
}

func TestEmailRetryUsesSameIdempotencyKey(t *testing.T) {
	a := newAPI(t)
	f := newFakeResend(t)
	f.queue(resendAnswer{500, `{"name":"application_error","message":"An unexpected error occurred."}`},
		resendAnswer{429, `{"name":"rate_limit_exceeded","message":"Too many requests."}`})
	a.startEmailWorkers(f.srv.URL, "")
	key := a.newProjectKey()
	a.setupEmail(key, "", 5)

	eventID := a.sendEmail(key, `{"to":["a@example.com"],"subject":"s","text":"t"}`)
	eventually(t, "the email to be delivered", func() bool { return a.eventStatus(eventID) == "delivered" })

	reqs := f.requests()
	if len(reqs) != 3 {
		t.Fatalf("%d requests, want 3", len(reqs))
	}
	for _, r := range reqs {
		if r.idempotencyKey != reqs[0].idempotencyKey {
			t.Fatalf("idempotency keys differ: %q, %q", reqs[0].idempotencyKey, r.idempotencyKey)
		}
	}
	atts := a.attempts(a.deliveryOf(eventID).id)
	if len(atts) != 3 || atts[0].outcome != "retryable_error" || !strings.Contains(*atts[1].err, "rate_limit_exceeded") {
		t.Fatalf("attempts %+v", atts)
	}
}

func TestEmailPermanentErrors(t *testing.T) {
	a := newAPI(t)
	f := newFakeResend(t)
	a.startEmailWorkers(f.srv.URL, "")
	key := a.newProjectKey()
	a.setupEmail(key, `,"allowed_recipient_domains":["example.com"]`, 5)

	// Resend refuses: not retried, and its message is in the timeline.
	f.queue(resendAnswer{403, `{"name":"validation_error","message":"The acme.com domain is not verified."}`})
	refused := a.sendEmail(key, `{"to":["a@example.com"],"subject":"s","text":"t"}`)
	eventually(t, "the refused email to fail", func() bool { return a.eventStatus(refused) == "failed" })
	d := a.deliveryOf(refused)
	if d.attempts != 1 || !strings.Contains(*d.lastError, "domain is not verified") {
		t.Fatalf("refused: %+v %s", d, *d.lastError)
	}

	// Bad emails fail at once without reaching Resend.
	before := len(f.requests())
	for payload, want := range map[string]string{
		`{"to":["a@example.com"],"text":"t"}`:                     "payload.subject",
		`{"to":["a@other.com"],"subject":"s","text":"t"}`:         "the domain other.com isn't allowed",
		`{"to":["a@example.com"],"subject":"s","text":"t","x":1}`: "unknown field",
	} {
		id := a.sendEmail(key, payload)
		eventually(t, "a bad email to fail", func() bool { return a.eventStatus(id) == "failed" })
		if d := a.deliveryOf(id); d.attempts != 1 || !strings.Contains(*d.lastError, want) {
			t.Errorf("%s: %d attempts, error %q, want %q", payload, d.attempts, *d.lastError, want)
		}
	}
	if n := len(f.requests()); n != before {
		t.Fatalf("bad emails reached Resend: %d requests", n-before)
	}
}

func TestEmailOutValidation(t *testing.T) {
	a := newAPI(t)
	key := a.newProjectKey()

	// The API key is required and must look like a Resend key.
	for _, body := range []string{
		`{"name":"e1","kind":"email_out","config":{"provider":"resend"}}`,
		`{"name":"e2","kind":"email_out","config":{"provider":"resend"},"secret":{"api_key":"sk_live_0123456789abcdef"}}`,
		`{"name":"e3","kind":"email_out","config":{"provider":"mailgun"},"secret":{"api_key":"` + testResendKey + `"}}`,
	} {
		if r := a.do("POST", "/v1/connections", key, body); r.status != 422 {
			t.Errorf("%s: %d %v", body, r.status, r.body)
		}
	}

	connID := a.setupEmail(key, "", 3)
	// Its secret can't be removed.
	if r := a.do("PATCH", "/v1/connections/"+connID, key, `{"secret":null}`); r.status != 422 {
		t.Errorf("removing the secret: %d %v", r.status, r.body)
	}
	// Routes to it must carry email.send events only.
	for i, et := range []string{``, `,"event_type":"app.order.created"`} {
		r := a.do("POST", "/v1/routes", key, `{"name":"r`+itoa(i)+`","destination_connection_id":"`+connID+`"`+et+`}`)
		if r.status != 422 || r.errField() != "event_type" {
			t.Errorf("route %q: %d %v", et, r.status, r.body)
		}
	}
	// An email_out connection can't be a source.
	if r := a.do("POST", "/v1/routes", key, `{"name":"src","source_connection_id":"`+connID+`","event_type":"email.send",
		"destination_connection_id":"`+connID+`"}`); r.status != 422 || r.errField() != "source_connection_id" {
		t.Errorf("as source: %d %v", r.status, r.body)
	}
}
