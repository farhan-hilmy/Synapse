package connection

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"golang.org/x/net/http/httpguts"

	"synapse/internal/filter"
)

// FieldError is a validation problem in config or secret. Field is the full
// path, e.g. "config.list_url", so the API can point at it.
type FieldError struct {
	Field   string
	Message string
}

func (e *FieldError) Error() string { return e.Field + ": " + e.Message }

func fieldErr(field, format string, a ...any) *FieldError {
	return &FieldError{Field: field, Message: fmt.Sprintf(format, a...)}
}

// ── per-kind settings ───────────────────────────────────────────────────────

// WebhookInConfig: §7.1.
type WebhookInConfig struct {
	Auth            string `json:"auth"`                       // "hmac_sha256" or "token"
	SignatureHeader string `json:"signature_header,omitempty"` // hmac only; default X-Signature
	EventType       string `json:"event_type,omitempty"`       // fixed type, or…
	EventTypePath   string `json:"event_type_path,omitempty"`  // …read it from the body
	IdempotencyPath string `json:"idempotency_path,omitempty"` // optional
}

type WebhookInSecret struct {
	Key string `json:"key"` // HMAC key, or the bearer token when auth = "token"
}

// PollHTTPConfig: §7.2.
type PollHTTPConfig struct {
	ListURL     string        `json:"list_url"`
	ItemsPath   string        `json:"items_path"` // "" = the response itself is the array
	IDPath      string        `json:"id_path"`
	Ready       filter.Filter `json:"ready"`
	DetailURL   string        `json:"detail_url,omitempty"` // may contain {id}
	EventType   string        `json:"event_type"`
	IntervalSec int           `json:"interval_sec"`
	TimeoutSec  int           `json:"timeout_sec"`
}

type PollHTTPSecret struct {
	Headers map[string]string `json:"headers,omitempty"`
}

// HTTPOutConfig: §7.3.
type HTTPOutConfig struct {
	URL        string `json:"url"`
	TimeoutSec int    `json:"timeout_sec"`
}

type HTTPOutSecret struct {
	SigningKey string            `json:"signing_key,omitempty"`
	Headers    map[string]string `json:"headers,omitempty"`
}

const (
	AuthHMAC  = "hmac_sha256"
	AuthToken = "token"

	defaultSignatureHeader = "X-Signature"
	defaultIntervalSec     = 30
	defaultTimeoutSec      = 10
	minSecretKeyLen        = 16
)

// ── validation ──────────────────────────────────────────────────────────────

// NormalizeConfig validates raw config for the kind and returns it with
// defaults filled in, ready to store.
func NormalizeConfig(kind Kind, raw json.RawMessage) (json.RawMessage, error) {
	var (
		v   any
		err *FieldError
	)
	switch kind {
	case KindWebhookIn:
		var c WebhookInConfig
		if err = decodeStrict(raw, &c, "config"); err == nil {
			err = c.normalize()
		}
		v = c
	case KindPollHTTP:
		var c PollHTTPConfig
		if err = decodeStrict(raw, &c, "config"); err == nil {
			err = c.normalize()
		}
		v = c
	case KindHTTPOut:
		var c HTTPOutConfig
		if err = decodeStrict(raw, &c, "config"); err == nil {
			err = c.normalize()
		}
		v = c
	default:
		return nil, fieldErr("kind", "must be one of webhook_in, poll_http, http_out")
	}
	if err != nil {
		return nil, err
	}
	out, mErr := json.Marshal(v)
	if mErr != nil {
		return nil, mErr
	}
	return out, nil
}

// ValidateSecret checks a secret for the kind and returns its canonical JSON.
func ValidateSecret(kind Kind, raw json.RawMessage) ([]byte, error) {
	var (
		v   any
		err *FieldError
	)
	switch kind {
	case KindWebhookIn:
		var s WebhookInSecret
		if err = decodeStrict(raw, &s, "secret"); err == nil && len(s.Key) < minSecretKeyLen {
			err = fieldErr("secret.key", "must be at least %d characters", minSecretKeyLen)
		}
		v = s
	case KindPollHTTP:
		var s PollHTTPSecret
		if err = decodeStrict(raw, &s, "secret"); err == nil {
			err = validateHeaders("secret.headers", s.Headers)
		}
		v = s
	case KindHTTPOut:
		var s HTTPOutSecret
		if err = decodeStrict(raw, &s, "secret"); err == nil {
			err = validateHeaders("secret.headers", s.Headers)
		}
		if err == nil && s.SigningKey != "" && len(s.SigningKey) < minSecretKeyLen {
			err = fieldErr("secret.signing_key", "must be at least %d characters", minSecretKeyLen)
		}
		v = s
	default:
		return nil, fieldErr("kind", "must be one of webhook_in, poll_http, http_out")
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(v)
}

// SecretRequired reports whether a connection of this kind must have a secret.
func SecretRequired(kind Kind) bool { return kind == KindWebhookIn }

func decodeStrict(raw json.RawMessage, dst any, field string) *FieldError {
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return fieldErr(field, "is required")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fieldErr(field, "%s", strings.TrimPrefix(err.Error(), "json: "))
	}
	return nil
}

func (c *WebhookInConfig) normalize() *FieldError {
	switch c.Auth {
	case AuthHMAC:
		if c.SignatureHeader == "" {
			c.SignatureHeader = defaultSignatureHeader
		}
		if !httpguts.ValidHeaderFieldName(c.SignatureHeader) {
			return fieldErr("config.signature_header", "is not a valid header name")
		}
	case AuthToken:
		if c.SignatureHeader != "" {
			return fieldErr("config.signature_header", "only applies when auth is hmac_sha256")
		}
	default:
		return fieldErr("config.auth", "must be hmac_sha256 or token")
	}
	switch {
	case c.EventType != "" && c.EventTypePath != "":
		return fieldErr("config.event_type", "set event_type or event_type_path, not both")
	case c.EventType == "" && c.EventTypePath == "":
		return fieldErr("config.event_type", "set event_type or event_type_path")
	case c.EventType != "" && !ValidEventType(c.EventType):
		return fieldErr("config.event_type", "%s", EventTypeRule)
	}
	if c.EventTypePath != "" && !validPath(c.EventTypePath) {
		return fieldErr("config.event_type_path", "must be a dotted path such as type")
	}
	if c.IdempotencyPath != "" && !validPath(c.IdempotencyPath) {
		return fieldErr("config.idempotency_path", "must be a dotted path such as id")
	}
	return nil
}

func (c *PollHTTPConfig) normalize() *FieldError {
	if err := validateURL("config.list_url", c.ListURL); err != nil {
		return err
	}
	if c.DetailURL != "" {
		// {id} is substituted per item; check the URL with a placeholder value.
		if err := validateURL("config.detail_url", strings.ReplaceAll(c.DetailURL, "{id}", "x")); err != nil {
			return err
		}
		if !strings.Contains(c.DetailURL, "{id}") {
			return fieldErr("config.detail_url", "must contain {id}")
		}
	}
	if c.ItemsPath != "" && !validPath(c.ItemsPath) {
		return fieldErr("config.items_path", "must be empty or a dotted path such as data.items")
	}
	if !validPath(c.IDPath) {
		return fieldErr("config.id_path", "is required: a dotted path such as id")
	}
	if c.Ready == nil {
		c.Ready = filter.Filter{}
	}
	if err := c.Ready.Validate(); err != nil {
		return fieldErr("config.ready", "%s", err.Error())
	}
	if !ValidEventType(c.EventType) {
		return fieldErr("config.event_type", "%s", EventTypeRule)
	}
	if c.IntervalSec == 0 {
		c.IntervalSec = defaultIntervalSec
	}
	if c.IntervalSec < 5 || c.IntervalSec > 3600 {
		return fieldErr("config.interval_sec", "must be between 5 and 3600")
	}
	return normalizeTimeout(&c.TimeoutSec)
}

func (c *HTTPOutConfig) normalize() *FieldError {
	if err := validateURL("config.url", c.URL); err != nil {
		return err
	}
	return normalizeTimeout(&c.TimeoutSec)
}

func normalizeTimeout(sec *int) *FieldError {
	if *sec == 0 {
		*sec = defaultTimeoutSec
	}
	if *sec < 1 || *sec > 60 {
		return fieldErr("config.timeout_sec", "must be between 1 and 60")
	}
	return nil
}

func validateURL(field, s string) *FieldError {
	u, err := url.Parse(s)
	if s == "" || err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fieldErr(field, "must be an absolute http or https URL")
	}
	if u.User != nil {
		return fieldErr(field, "must not contain credentials; put them in the secret's headers")
	}
	return nil
}

func validPath(p string) bool {
	return p != "" && len(p) <= 200 && !strings.HasPrefix(p, ".") && !strings.HasSuffix(p, ".") && !strings.Contains(p, "..")
}

// hopByHop headers are set by Synapse itself and can't be overridden.
var reservedHeaders = map[string]bool{
	"Host": true, "Content-Length": true, "Content-Type": true, "Transfer-Encoding": true, "Connection": true,
}

func validateHeaders(field string, h map[string]string) *FieldError {
	for name, value := range h {
		if !httpguts.ValidHeaderFieldName(name) {
			return fieldErr(field, "%q is not a valid header name", name)
		}
		if reservedHeaders[http.CanonicalHeaderKey(name)] || strings.HasPrefix(http.CanonicalHeaderKey(name), "Synapse-") {
			return fieldErr(field, "%q is set by Synapse and can't be overridden", name)
		}
		if !httpguts.ValidHeaderFieldValue(value) {
			return fieldErr(field, "value of %q is not a valid header value", name)
		}
	}
	return nil
}
