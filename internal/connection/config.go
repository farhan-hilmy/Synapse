package connection

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"golang.org/x/net/http/httpguts"

	"synapse/internal/email"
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
	Auth              string `json:"auth"`                         // "hmac_sha256", "token" or "svix"
	SignatureHeader   string `json:"signature_header,omitempty"`   // hmac only; default X-Signature
	EventType         string `json:"event_type,omitempty"`         // fixed type, or…
	EventTypePath     string `json:"event_type_path,omitempty"`    // …read it from the body, or…
	EventTypeHeader   string `json:"event_type_header,omitempty"`  // …from a header (e.g. X-GitHub-Event)
	EventTypePrefix   string `json:"event_type_prefix,omitempty"`  // put before a type read from body or header, e.g. "github."
	IdempotencyPath   string `json:"idempotency_path,omitempty"`   // optional: a body path, or…
	IdempotencyHeader string `json:"idempotency_header,omitempty"` // …a header (e.g. X-GitHub-Delivery)
}

type WebhookInSecret struct {
	Key string `json:"key"` // HMAC key, the bearer token (auth "token"), or the whsec_ signing secret (auth "svix")
}

// SvixSecretPrefix starts a Svix signing secret; the rest is the base64 key.
const SvixSecretPrefix = "whsec_"

// checkSvixSecret reports whether key is a usable Svix signing secret.
func checkSvixSecret(key string) *FieldError {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(key, SvixSecretPrefix))
	if !strings.HasPrefix(key, SvixSecretPrefix) || err != nil || len(raw) < 16 {
		return fieldErr("secret.key", "must be a Svix signing secret (whsec_..., as shown in the sender's webhook settings)")
	}
	return nil
}

// CheckSecretFits checks that a webhook_in secret suits the connection's
// auth: a Svix connection needs a whsec_ secret. Other kinds always fit.
func CheckSecretFits(kind Kind, config json.RawMessage, secret []byte) error {
	if kind != KindWebhookIn || secret == nil {
		return nil
	}
	var cfg WebhookInConfig
	var sec WebhookInSecret
	if json.Unmarshal(config, &cfg) != nil || json.Unmarshal(secret, &sec) != nil {
		return nil // both were validated when stored
	}
	if cfg.Auth == AuthSvix {
		if err := checkSvixSecret(sec.Key); err != nil {
			return err
		}
	}
	return nil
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
	Pagination  *Pagination   `json:"pagination,omitempty"` // nil = read only the first response
}

// Pagination makes a poll follow list_url beyond its first response.
//
//	cursor: read the next cursor from the response at CursorPath and send it as Param
//	page:   send Param = Start, Start+1, … until a page has no items
//
// Either way the poll stops at the first page with no new ready items (lists
// are expected newest first), or after MaxPages.
type Pagination struct {
	Type       string `json:"type"`                  // "cursor" or "page"
	Param      string `json:"param"`                 // query parameter; default "cursor" or "page"
	CursorPath string `json:"cursor_path,omitempty"` // cursor only: where the next cursor is
	Start      int    `json:"start,omitempty"`       // page only: the first page number (default 1)
	MaxPages   int    `json:"max_pages"`             // default 10, at most 100
}

const (
	PaginationCursor = "cursor"
	PaginationPage   = "page"

	defaultMaxPages = 10
	maxMaxPages     = 100
)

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

// EmailOutConfig sends email.send events as email through a provider.
type EmailOutConfig struct {
	Provider                string   `json:"provider"`                  // "resend"
	From                    string   `json:"from,omitempty"`            // default sender
	ReplyTo                 []string `json:"reply_to,omitempty"`        // default reply-to
	AllowedRecipientDomains []string `json:"allowed_recipient_domains"` // empty = any
	TimeoutSec              int      `json:"timeout_sec"`
}

type EmailOutSecret struct {
	APIKey string `json:"api_key"`
}

const ProviderResend = "resend"

const (
	AuthHMAC  = "hmac_sha256"
	AuthToken = "token"
	AuthSvix  = "svix" // Svix-signed webhooks (Resend and others)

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
	case KindEmailOut:
		var c EmailOutConfig
		if err = decodeStrict(raw, &c, "config"); err == nil {
			err = c.normalize()
		}
		v = c
	default:
		return nil, fieldErr("kind", "must be one of %s", KindsList)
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
	case KindEmailOut:
		var s EmailOutSecret
		if err = decodeStrict(raw, &s, "secret"); err == nil {
			// Resend keys start with re_; catching a pasted wrong value here
			// beats a 401 on every delivery.
			if !strings.HasPrefix(s.APIKey, "re_") || len(s.APIKey) < minSecretKeyLen || strings.ContainsAny(s.APIKey, " \t\r\n") {
				err = fieldErr("secret.api_key", "must be a Resend API key (re_...)")
			}
		}
		v = s
	default:
		return nil, fieldErr("kind", "must be one of %s", KindsList)
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(v)
}

// SecretRequired reports whether a connection of this kind must have a secret.
// An email_out connection without one uses the platform email account, if
// its project may (see Handler.WithPlatformEmail).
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
	case AuthToken, AuthSvix:
		if c.SignatureHeader != "" {
			return fieldErr("config.signature_header", "only applies when auth is hmac_sha256")
		}
	default:
		return fieldErr("config.auth", "must be hmac_sha256, token or svix")
	}
	sources := 0
	for _, v := range []string{c.EventType, c.EventTypePath, c.EventTypeHeader} {
		if v != "" {
			sources++
		}
	}
	if sources != 1 {
		return fieldErr("config.event_type", "set exactly one of event_type, event_type_path or event_type_header")
	}
	if c.EventType != "" && !ValidEventType(c.EventType) {
		return fieldErr("config.event_type", "%s", EventTypeRule)
	}
	if c.EventTypePath != "" && !validPath(c.EventTypePath) {
		return fieldErr("config.event_type_path", "must be a dotted path such as type")
	}
	if c.EventTypeHeader != "" && !httpguts.ValidHeaderFieldName(c.EventTypeHeader) {
		return fieldErr("config.event_type_header", "is not a valid header name")
	}
	if c.EventTypePrefix != "" {
		if c.EventType != "" {
			return fieldErr("config.event_type_prefix", "only applies to a type read from the body or a header")
		}
		if !eventTypePrefix.MatchString(c.EventTypePrefix) {
			return fieldErr("config.event_type_prefix", "must be 1–64 characters: lowercase letters, digits, dots, dashes and underscores, starting with a letter or digit")
		}
	}
	if c.IdempotencyPath != "" && c.IdempotencyHeader != "" {
		return fieldErr("config.idempotency_path", "set idempotency_path or idempotency_header, not both")
	}
	if c.IdempotencyPath != "" && !validPath(c.IdempotencyPath) {
		return fieldErr("config.idempotency_path", "must be a dotted path such as id")
	}
	if c.IdempotencyHeader != "" && !httpguts.ValidHeaderFieldName(c.IdempotencyHeader) {
		return fieldErr("config.idempotency_header", "is not a valid header name")
	}
	return nil
}

var eventTypePrefix = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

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
	if c.Pagination != nil {
		if err := c.Pagination.normalize(); err != nil {
			return err
		}
	}
	return normalizeTimeout(&c.TimeoutSec)
}

func (p *Pagination) normalize() *FieldError {
	switch p.Type {
	case PaginationCursor:
		if p.Param == "" {
			p.Param = "cursor"
		}
		if !validPath(p.CursorPath) {
			return fieldErr("config.pagination.cursor_path", "is required for cursor pagination: a dotted path such as next_cursor")
		}
		if p.Start != 0 {
			return fieldErr("config.pagination.start", "only applies to page pagination")
		}
	case PaginationPage:
		if p.Param == "" {
			p.Param = "page"
		}
		if p.CursorPath != "" {
			return fieldErr("config.pagination.cursor_path", "only applies to cursor pagination")
		}
		if p.Start == 0 {
			p.Start = 1
		}
		if p.Start < 0 {
			return fieldErr("config.pagination.start", "must be 0 or more")
		}
	default:
		return fieldErr("config.pagination.type", "must be cursor or page")
	}
	if !queryParam.MatchString(p.Param) {
		return fieldErr("config.pagination.param", "must be a query parameter name: letters, digits, _ . - [ ]")
	}
	if p.MaxPages == 0 {
		p.MaxPages = defaultMaxPages
	}
	if p.MaxPages < 1 || p.MaxPages > maxMaxPages {
		return fieldErr("config.pagination.max_pages", "must be between 1 and %d", maxMaxPages)
	}
	return nil
}

var queryParam = regexp.MustCompile(`^[A-Za-z0-9_.\-\[\]]{1,64}$`)

func (c *HTTPOutConfig) normalize() *FieldError {
	if err := validateURL("config.url", c.URL); err != nil {
		return err
	}
	return normalizeTimeout(&c.TimeoutSec)
}

func (c *EmailOutConfig) normalize() *FieldError {
	if c.Provider != ProviderResend {
		return fieldErr("config.provider", "must be resend")
	}
	if c.From != "" {
		if _, err := email.Address(c.From); err != nil {
			return fieldErr("config.from", "%s", err)
		}
	}
	for i, a := range c.ReplyTo {
		if _, err := email.Address(a); err != nil {
			return fieldErr(fmt.Sprintf("config.reply_to[%d]", i), "%s", err)
		}
	}
	if c.AllowedRecipientDomains == nil {
		c.AllowedRecipientDomains = []string{}
	}
	for i, d := range c.AllowedRecipientDomains {
		d = strings.ToLower(strings.TrimSpace(d))
		if !email.ValidDomain(d) {
			return fieldErr(fmt.Sprintf("config.allowed_recipient_domains[%d]", i), "%q is not a domain name such as example.com", d)
		}
		c.AllowedRecipientDomains[i] = d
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
