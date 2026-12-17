package ingest

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"synapse/internal/connection"
)

func TestValidate(t *testing.T) {
	ok := Input{Type: "app.order.created", Payload: json.RawMessage(`{"id":1}`)}
	if _, err := Validate(ok); err != nil {
		t.Fatalf("valid input rejected: %v", err)
	}
	cases := []struct {
		name  string
		in    Input
		field string // "" = ErrTooLarge
	}{
		{"bad type", Input{Type: "Bad Type", Payload: json.RawMessage(`{}`)}, "type"},
		{"array payload", Input{Type: "a", Payload: json.RawMessage(`[1]`)}, "payload"},
		{"null payload", Input{Type: "a", Payload: json.RawMessage(`null`)}, "payload"},
		{"missing payload", Input{Type: "a"}, "payload"},
		{"NUL char", Input{Type: "a", Payload: json.RawMessage(`{"s":"a\u0000b"}`)}, "payload"},
		{"long key", Input{Type: "a", Payload: json.RawMessage(`{}`), IdempotencyKey: strings.Repeat("k", 256)}, "idempotency_key"},
		{"too large", Input{Type: "a", Payload: json.RawMessage(`{"s":"` + strings.Repeat("x", MaxPayloadBytes) + `"}`)}, ""},
	}
	for _, tc := range cases {
		_, err := Validate(tc.in)
		if tc.field == "" {
			if !errors.Is(err, ErrTooLarge) {
				t.Errorf("%s: err = %v, want ErrTooLarge", tc.name, err)
			}
			continue
		}
		ie, ok := errors.AsType[*InvalidError](err)
		if !ok || ie.Field != tc.field {
			t.Errorf("%s: err = %v, want field %q", tc.name, err, tc.field)
		}
	}
}

func sign(key, body string) string {
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(body))
	return hex.EncodeToString(mac.Sum(nil))
}

func TestVerifyWebhookHMAC(t *testing.T) {
	cfg := connection.WebhookInConfig{Auth: connection.AuthHMAC, SignatureHeader: "X-Signature"}
	key, body := "0123456789abcdef", `{"id":1}`
	cases := map[string]bool{
		sign(key, body):                 true,
		"sha256=" + sign(key, body):     true,
		sign("wrong-key-0123456", body): false,
		sign(key, body+" "):             false,
		"not-hex":                       false,
		"":                              false,
	}
	for header, want := range cases {
		r := httptest.NewRequest("POST", "/", nil)
		r.Header.Set("X-Signature", header)
		if got := verifyWebhook(cfg, key, r, []byte(body)); got != want {
			t.Errorf("signature %q: got %v, want %v", header, got, want)
		}
	}
}

func TestVerifyWebhookToken(t *testing.T) {
	cfg := connection.WebhookInConfig{Auth: connection.AuthToken}
	key := "0123456789abcdef"
	cases := map[string]bool{
		"Bearer " + key: true,
		"bearer " + key: true,
		"Bearer wrong":  false,
		key:             false,
		"Basic " + key:  false,
		"":              false,
	}
	for header, want := range cases {
		r := httptest.NewRequest("POST", "/", nil)
		r.Header.Set("Authorization", header)
		if got := verifyWebhook(cfg, key, r, nil); got != want {
			t.Errorf("Authorization %q: got %v, want %v", header, got, want)
		}
	}
}

func TestWebhookEventType(t *testing.T) {
	doc := map[string]any{"type": "order.created", "n": 1.0}
	r := httptest.NewRequest("POST", "/", nil)
	r.Header.Set("X-GitHub-Event", "pull_request")
	r.Header.Set("X-Bad", "Not Valid")

	cases := []struct {
		name string
		cfg  connection.WebhookInConfig
		want string
	}{
		{"fixed", connection.WebhookInConfig{EventType: "fixed.type"}, "fixed.type"},
		{"from body", connection.WebhookInConfig{EventTypePath: "type"}, "order.created"},
		{"from body with prefix", connection.WebhookInConfig{EventTypePath: "type", EventTypePrefix: "shop."}, "shop.order.created"},
		{"from header", connection.WebhookInConfig{EventTypeHeader: "X-GitHub-Event"}, "pull_request"},
		{"from header with prefix", connection.WebhookInConfig{EventTypeHeader: "X-GitHub-Event", EventTypePrefix: "github."}, "github.pull_request"},
	}
	for _, tc := range cases {
		if got, err := webhookEventType(tc.cfg, r, doc); got != tc.want || err != nil {
			t.Errorf("%s: got %q, %v; want %q", tc.name, got, err, tc.want)
		}
	}

	bad := []struct {
		cfg   connection.WebhookInConfig
		field string
	}{
		{connection.WebhookInConfig{EventTypePath: "missing"}, "body.missing"},
		{connection.WebhookInConfig{EventTypePath: "n"}, "body.n"},
		{connection.WebhookInConfig{EventTypeHeader: "X-Missing"}, "header.X-Missing"},
		{connection.WebhookInConfig{EventTypeHeader: "X-Bad"}, "header.X-Bad"},
	}
	for _, tc := range bad {
		_, err := webhookEventType(tc.cfg, r, doc)
		if ie, ok := errors.AsType[*InvalidError](err); !ok || ie.Field != tc.field {
			t.Errorf("%+v: err = %v, want field %s", tc.cfg, err, tc.field)
		}
	}
}

func TestWebhookIdempotencyKey(t *testing.T) {
	c := connection.Connection{ID: uuid.MustParse("01a22bfb-0000-7000-8000-000000000001")}
	prefix := c.ID.String() + ":"
	body := []byte(`{"id":"evt_1","n":42}`)
	doc := map[string]any{"id": "evt_1", "n": 42.0}
	sum := sha256.Sum256(body)

	cases := []struct {
		name, path, configured, header, want string
	}{
		{"from body", "id", "", "hdr", prefix + "evt_1"},
		{"number from body", "n", "", "", prefix + "42"},
		{"path missing → header", "missing", "", "hdr", prefix + "hdr"},
		{"Idempotency-Key header", "", "", "hdr", prefix + "hdr"},
		{"configured header beats Idempotency-Key", "", "X-GitHub-Delivery", "hdr", prefix + "gh-delivery-1"},
		{"configured header missing → Idempotency-Key", "", "X-Missing", "hdr", prefix + "hdr"},
		{"body hash", "", "", "", prefix + "sha256:" + hex.EncodeToString(sum[:])},
	}
	for _, tc := range cases {
		r := httptest.NewRequest("POST", "/", nil)
		r.Header.Set("X-GitHub-Delivery", "gh-delivery-1")
		if tc.header != "" {
			r.Header.Set("Idempotency-Key", tc.header)
		}
		cfg := connection.WebhookInConfig{IdempotencyPath: tc.path, IdempotencyHeader: tc.configured}
		if got := webhookIdempotencyKey(c, cfg, r, doc, body); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}
