// Package user owns people: user accounts and their memberships (a role in
// a project). What each role may do is decided by package access.
package user

import (
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"synapse/internal/access"
	"synapse/internal/email"
)

// User is a person who can log in. Email is unique and lowercase.
type User struct {
	ID            uuid.UUID  `json:"id"`
	Email         string     `json:"email"`
	Name          string     `json:"name"`
	PlatformAdmin bool       `json:"platform_admin"`
	CreatedAt     time.Time  `json:"created_at"`
	DisabledAt    *time.Time `json:"disabled_at"`
}

// Disabled reports whether the user may not log in.
func (u User) Disabled() bool { return u.DisabledAt != nil }

// Member is a user's membership in one project.
type Member struct {
	UserID    uuid.UUID   `json:"user_id"`
	Email     string      `json:"email"`
	Name      string      `json:"name"`
	Role      access.Role `json:"role"`
	Disabled  bool        `json:"disabled"`
	CreatedAt time.Time   `json:"created_at"`
}

// ProjectRole is one project a user belongs to.
type ProjectRole struct {
	ProjectID uuid.UUID   `json:"project_id"`
	Slug      string      `json:"slug"`
	Name      string      `json:"name"`
	Role      access.Role `json:"role"`
}

var (
	ErrNotFound        = errors.New("not found")
	ErrProjectNotFound = errors.New("project not found")
	ErrEmailTaken      = errors.New("email already in use")
	// ErrLastOwner: the change would leave a project without an owner.
	ErrLastOwner = errors.New("a project must keep at least one owner")
)

const maxNameLen = 200

// NormalizeEmail checks a bare address ("ana@example.com", not
// "Ana <ana@example.com>") and returns it in lowercase.
func NormalizeEmail(s string) (string, bool) {
	s = strings.TrimSpace(s)
	addr, err := email.Address(s)
	if err != nil || !strings.EqualFold(addr, s) {
		return "", false
	}
	return strings.ToLower(addr), true
}

// validName returns the trimmed name and whether it's acceptable (it may be empty).
func validName(s string) (string, bool) {
	s = strings.TrimSpace(s)
	return s, utf8.RuneCountInString(s) <= maxNameLen && !strings.ContainsAny(s, "\r\n")
}
