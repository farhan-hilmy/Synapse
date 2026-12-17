package ingest

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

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
