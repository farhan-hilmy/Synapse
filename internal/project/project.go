// Package project owns projects (the isolation boundary) and their API keys,
// and authenticates requests: admin requests by the admin token, everything
// else by a project API key.
package project

import (
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"synapse/internal/email"
)

// Project is an isolation boundary: every resource belongs to exactly one.
type Project struct {
	ID        uuid.UUID `json:"id"`
	Slug      string    `json:"slug"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
	// RetentionDays: finished events, logs and exports older than this are deleted.
	RetentionDays int `json:"retention_days"`
	// PlatformEmail: the project may send through Synapse's shared email
	// account (email_out connections without a key of their own).
	PlatformEmail bool `json:"platform_email"`
	// AllowedSenders: when set, every email of the project, whichever account
	// sends it, must come from one of these addresses or domains.
	AllowedSenders []string `json:"allowed_senders"`
}

const (
	MinRetentionDays = 1
	MaxRetentionDays = 365
	MaxSenders       = 100
)

// PlatformEmailProblem says why the project can't send through the platform
// email account, or returns "" if it can. configured: Synapse has one.
func (p Project) PlatformEmailProblem(configured bool) string {
	switch {
	case !configured:
		return "Synapse has no platform email account (SYNAPSE_PLATFORM_EMAIL_API_KEY); give the connection its own API key"
	case !p.PlatformEmail:
		return "this project isn't allowed to use the platform email account (an admin sets platform_email); give the connection its own API key"
	case len(p.AllowedSenders) == 0:
		return "this project has no allowed_senders, which the platform email account requires (an admin sets them)"
	}
	return ""
}

// normalizeSenders validates allowed_senders entries, lowercases them and
// drops duplicates. It returns the field-level message, or "".
func normalizeSenders(in []string) ([]string, string) {
	if len(in) > MaxSenders {
		return nil, fmt.Sprintf("allowed_senders can have at most %d entries", MaxSenders)
	}
	out := []string{}
	for _, s := range in {
		e, err := email.SenderEntry(s)
		if err != nil {
			return nil, "allowed_senders: " + err.Error()
		}
		if !slices.Contains(out, e) {
			out = append(out, e)
		}
	}
	return out, ""
}

// APIKey is a project credential. The token itself is never stored.
type APIKey struct {
	ID         uuid.UUID  `json:"id"`
	ProjectID  uuid.UUID  `json:"project_id"`
	Name       string     `json:"name"`
	Prefix     string     `json:"prefix"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at"`
	RevokedAt  *time.Time `json:"revoked_at"`
	CreatedBy  *uuid.UUID `json:"created_by"` // the user who created it in the dashboard; nil: the admin token
}

// NewAPIKey makes a key for the project: the key to store, the token to show
// once, and the token's hash. The name must be 1–200 characters.
func NewAPIKey(projectID uuid.UUID, name string, createdBy *uuid.UUID) (k APIKey, token string, hash []byte, err error) {
	if msg := validateName("name", name); msg != "" {
		return APIKey{}, "", nil, errors.New(msg)
	}
	token, prefix, hash := newToken()
	return APIKey{ID: uuid.Must(uuid.NewV7()), ProjectID: projectID, Name: strings.TrimSpace(name), Prefix: prefix,
		CreatedBy: createdBy}, token, hash, nil
}

var (
	ErrNotFound  = errors.New("not found")
	ErrSlugTaken = errors.New("slug already in use")
	// ErrOwnerNotFound: the first owner named for a new project isn't an active user.
	ErrOwnerNotFound = errors.New("owner not found")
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
