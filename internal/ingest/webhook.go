package ingest

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"synapse/internal/connection"
	"synapse/internal/filter"
)

// verifyWebhook checks the request against the connection's auth settings.
func verifyWebhook(cfg connection.WebhookInConfig, key string, r *http.Request, body []byte) bool {
	switch cfg.Auth {
	case connection.AuthHMAC:
		got := strings.TrimSpace(r.Header.Get(cfg.SignatureHeader))
		got = strings.TrimPrefix(got, "sha256=")
		sig, err := hex.DecodeString(got)
		if err != nil || len(sig) != sha256.Size {
			return false
		}
		mac := hmac.New(sha256.New, []byte(key))
		mac.Write(body)
		return hmac.Equal(sig, mac.Sum(nil))
	case connection.AuthToken:
		scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
		if !ok || !strings.EqualFold(scheme, "Bearer") {
			return false
		}
		a, b := sha256.Sum256([]byte(strings.TrimSpace(token))), sha256.Sum256([]byte(key))
		return subtle.ConstantTimeCompare(a[:], b[:]) == 1
	case connection.AuthSvix:
		return verifySvix(key, r.Header, body, time.Now())
	}
	return false
}

// SvixTolerance is how far a Svix timestamp may be from now, either way, so
// a captured request can't be replayed later.
const SvixTolerance = 5 * time.Minute

// verifySvix checks a Svix-signed webhook (used by Resend and others): an
// HMAC-SHA256 of "<svix-id>.<svix-timestamp>.<body>" keyed with the secret's
// base64 part after "whsec_". svix-signature holds space-separated
// "v1,<base64>" entries; during a secret rotation there are several, and one
// match is enough.
func verifySvix(secret string, h http.Header, body []byte, now time.Time) bool {
	id, ts, sigs := h.Get("svix-id"), h.Get("svix-timestamp"), h.Get("svix-signature")
	if id == "" || ts == "" || sigs == "" {
		return false
	}
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return false
	}
	if d := now.Sub(time.Unix(sec, 0)); d > SvixTolerance || d < -SvixTolerance {
		return false
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, connection.SvixSecretPrefix))
	if err != nil || len(key) == 0 {
		return false
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id + "." + ts + "."))
	mac.Write(body)
	want := mac.Sum(nil)
	for entry := range strings.FieldsSeq(sigs) {
		version, sig, ok := strings.Cut(entry, ",")
		if !ok || version != "v1" {
			continue
		}
		got, err := base64.StdEncoding.DecodeString(sig)
		if err == nil && hmac.Equal(got, want) {
			return true
		}
	}
	return false
}

// webhookEventType reads the type from config, the body at event_type_path, or
// the event_type_header header; a type read from the body or a header gets
// event_type_prefix in front.
func webhookEventType(cfg connection.WebhookInConfig, r *http.Request, doc map[string]any) (string, error) {
	if cfg.EventType != "" {
		return cfg.EventType, nil
	}
	var s, field string
	if cfg.EventTypeHeader != "" {
		s, field = strings.TrimSpace(r.Header.Get(cfg.EventTypeHeader)), "header."+cfg.EventTypeHeader
	} else {
		v, _ := filter.Lookup(doc, cfg.EventTypePath)
		s, _ = v.(string)
		field = "body." + cfg.EventTypePath
	}
	t := cfg.EventTypePrefix + s
	if s == "" || !connection.ValidEventType(t) {
		return "", &InvalidError{Field: field,
			Message: fmt.Sprintf("must give the event type: with the prefix %q it must be a string that %s", cfg.EventTypePrefix, connection.EventTypeRule)}
	}
	return t, nil
}

// webhookIdempotencyKey picks the key from the body (idempotency_path), the
// configured idempotency_header, the Idempotency-Key header, or the body's
// SHA-256, in that order. It is prefixed with the connection id so keys from
// different sources can't collide.
func webhookIdempotencyKey(c connection.Connection, cfg connection.WebhookInConfig, r *http.Request, doc map[string]any, body []byte) string {
	if cfg.IdempotencyPath != "" {
		if v, ok := filter.Lookup(doc, cfg.IdempotencyPath); ok {
			switch v := v.(type) {
			case string:
				if v != "" {
					return c.ID.String() + ":" + v
				}
			case float64:
				return c.ID.String() + ":" + strconv.FormatFloat(v, 'f', -1, 64)
			}
		}
	}
	if cfg.IdempotencyHeader != "" {
		if h := strings.TrimSpace(r.Header.Get(cfg.IdempotencyHeader)); h != "" {
			return c.ID.String() + ":" + h
		}
	}
	if h := strings.TrimSpace(r.Header.Get("Idempotency-Key")); h != "" {
		return c.ID.String() + ":" + h
	}
	sum := sha256.Sum256(body)
	return c.ID.String() + ":sha256:" + hex.EncodeToString(sum[:])
}

// decodeObject parses a webhook body that must be a JSON object.
func decodeObject(body []byte) (map[string]any, error) {
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil || doc == nil {
		return nil, &InvalidError{Field: "body", Message: "must be a JSON object"}
	}
	return doc, nil
}
