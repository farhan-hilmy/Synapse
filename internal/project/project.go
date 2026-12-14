// Package project owns projects (the isolation boundary) and their API keys,
// and authenticates requests: admin requests by the admin token, everything
// else by a project API key.
package project

import (
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"math/big"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// Project is an isolation boundary: every resource belongs to exactly one.
type Project struct {
	ID        uuid.UUID `json:"id"`
	Slug      string    `json:"slug"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
	// RetentionDays: finished events, logs and exports older than this are deleted.
	RetentionDays int `json:"retention_days"`
}

const (
	MinRetentionDays = 1
	MaxRetentionDays = 365
)

// APIKey is a project credential. The token itself is never stored.
type APIKey struct {
	ID         uuid.UUID  `json:"id"`
	ProjectID  uuid.UUID  `json:"project_id"`
	Name       string     `json:"name"`
	Prefix     string     `json:"prefix"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at"`
	RevokedAt  *time.Time `json:"revoked_at"`
}

var (
	ErrNotFound  = errors.New("not found")
	ErrSlugTaken = errors.New("slug already in use")
)

var slugPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,62}$`)

const maxNameLen = 200

// validateSlug and validateName return the field-level message, or "".
func validateSlug(s string) string {
	if !slugPattern.MatchString(s) {
		return "slug must be 2–63 characters: lowercase letters, digits and dashes, starting with a letter or digit"
	}
	return ""
}

func validateName(field, s string) string {
	s = strings.TrimSpace(s)
	if s == "" || utf8.RuneCountInString(s) > maxNameLen {
		return field + " must be 1–200 characters"
	}
	return ""
}

// Tokens look like syn_<43 base62 chars>: 32 random bytes (256 bits).
const (
	tokenPrefix    = "syn_"
	tokenBodyLen   = 43 // ceil(256 / log2(62))
	displayedChars = 8  // characters after "syn_" kept as the key's prefix
	base62Alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
)

// newToken returns a fresh API key token, its display prefix and its hash.
func newToken() (token, prefix string, hash []byte) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic("project: read random token: " + err.Error()) // crypto/rand never fails on supported platforms
	}
	body := base62(b)
	token = tokenPrefix + body
	return token, token[:len(tokenPrefix)+displayedChars], hashToken(token)
}

func hashToken(token string) []byte {
	h := sha256.Sum256([]byte(token))
	return h[:]
}

// base62 encodes b as a fixed-width (tokenBodyLen) base62 string.
func base62(b []byte) string {
	n := new(big.Int).SetBytes(b)
	base := big.NewInt(62)
	mod := new(big.Int)
	out := make([]byte, tokenBodyLen)
	for i := tokenBodyLen - 1; i >= 0; i-- {
		n.DivMod(n, base, mod)
		out[i] = base62Alphabet[mod.Int64()]
	}
	return string(out)
}

// looksLikeToken rejects obviously malformed bearer values before a database lookup.
func looksLikeToken(s string) bool {
	if len(s) != len(tokenPrefix)+tokenBodyLen || !strings.HasPrefix(s, tokenPrefix) {
		return false
	}
	for _, c := range s[len(tokenPrefix):] {
		if !strings.ContainsRune(base62Alphabet, c) {
			return false
		}
	}
	return true
}
