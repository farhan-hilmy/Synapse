// Package login signs users in with a one-time link sent by email, and keeps
// their sessions. Only SHA-256 hashes of link and session tokens are stored.
package login

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"synapse/internal/email"
	"synapse/internal/user"
)

var (
	// ErrInvalidLink: the link is unknown, already used, expired, or its user is disabled.
	ErrInvalidLink = errors.New("this sign-in link has expired or was already used")
	// ErrNoSession: the session doesn't exist, has expired, or its user is disabled.
	ErrNoSession = errors.New("no session")
	// ErrBadEmail: what was entered isn't an email address.
	ErrBadEmail = errors.New("enter an email address, such as ana@example.com")
)

// Session is a signed-in user.
type Session struct {
	UserID        uuid.UUID
	Email         string
	Name          string
	PlatformAdmin bool
}

// Sender sends the sign-in email; email.Resend is one.
type Sender interface {
	Send(ctx context.Context, idempotencyKey, tenant string, m email.Message) (email.Result, error)
}

// Users finds the account an address belongs to, or creates one (invitations).
type Users interface {
	UserByEmail(ctx context.Context, email string) (user.User, error)
	EnsureUser(ctx context.Context, email string) (user.User, error)
}

// Options configure the service; zero values take the defaults.
type Options struct {
	PublicURL string // where the dashboard is reached, e.g. https://synapse.example.com
	From      string // the sign-in email's sender, e.g. "Synapse <login@example.com>"

	LinkTTL  time.Duration // a link works for this long; 15 minutes
	IdleTTL  time.Duration // a session ends after this long unused; 12 hours
	MaxTTL   time.Duration // and after this long in any case; 7 days
	PerEmail int           // link requests per address per hour; 5
	PerIP    int           // link requests per IP address per hour; 20

	Logger *slog.Logger
}

// Service is email link sign-in.
type Service struct {
	store  *Store
	users  Users
	sender Sender
	opts   Options
	sends  sync.WaitGroup
}

func New(store *Store, users Users, sender Sender, o Options) *Service {
	def := func(d *time.Duration, v time.Duration) {
		if *d == 0 {
			*d = v
		}
	}
	def(&o.LinkTTL, 15*time.Minute)
	def(&o.IdleTTL, 12*time.Hour)
	def(&o.MaxTTL, 7*24*time.Hour)
	if o.PerEmail == 0 {
		o.PerEmail = 5
	}
	if o.PerIP == 0 {
		o.PerIP = 20
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	o.PublicURL = strings.TrimRight(o.PublicURL, "/")
	return &Service{store: store, users: users, sender: sender, opts: o}
}

// MaxTTL is the longest a session can last, for the cookie's lifetime.
func (s *Service) MaxTTL() time.Duration { return s.opts.MaxTTL }

const rateWindow = time.Hour

// RequestLink emails a sign-in link if the address belongs to an active user
// and the rate limits allow it. The answer is the same whether or not the
// address has an account, and the email is sent in the background, so
// neither the answer nor its timing tells who has one. Only an address that
// isn't one at all is an error (ErrBadEmail).
func (s *Service) RequestLink(ctx context.Context, rawEmail, ip string) error {
	addr, ok := user.NormalizeEmail(rawEmail)
	if !ok {
		return ErrBadEmail
	}
	if err := s.store.cleanup(ctx); err != nil {
		return err
	}
	allowed, err := s.store.allow(ctx, addr, ip, s.opts.PerEmail, s.opts.PerIP, rateWindow)
	if err != nil || !allowed {
		return err
	}
	u, err := s.users.UserByEmail(ctx, addr)
	if errors.Is(err, user.ErrNotFound) || (err == nil && u.Disabled()) {
		return nil
	}
	if err != nil {
		return err
	}
	token, hash := newToken()
	if err := s.store.createLink(ctx, hash, u.ID, s.opts.LinkTTL); err != nil {
		return err
	}
	sendCtx := context.WithoutCancel(ctx)
	s.sends.Go(func() { s.send(sendCtx, u, token, hash) })
	return nil
}

func (s *Service) send(ctx context.Context, u user.User, token string, hash []byte) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	link := s.opts.PublicURL + "/ui/login/link?token=" + token
	minutes := int(s.opts.LinkTTL.Minutes())
	text := fmt.Sprintf("Sign in to Synapse:\n\n%s\n\nThe link works once, within %d minutes. "+
		"If you didn't ask to sign in, ignore this email.\n", link, minutes)
	htmlBody := fmt.Sprintf(`<p>Sign in to Synapse:</p><p><a href="%s">Sign in</a></p>`+
		`<p>The link works once, within %d minutes. If you didn't ask to sign in, ignore this email.</p>`,
		html.EscapeString(link), minutes)
	m := email.Message{From: s.opts.From, To: email.Addresses{u.Email}, Subject: "Sign in to Synapse", Text: text, HTML: htmlBody}
	res, err := s.sender.Send(ctx, "login-"+hex.EncodeToString(hash[:16]), "", m)
	switch {
	case err != nil:
		s.opts.Logger.ErrorContext(ctx, "sign-in email not sent", "user_id", u.ID, "error", err)
	case res.Status >= 300:
		s.opts.Logger.ErrorContext(ctx, "sign-in email not sent", "user_id", u.ID, "error", res.Describe())
	default:
		s.opts.Logger.InfoContext(ctx, "sign-in email sent", "user_id", u.ID)
	}
}

// Wait waits for sign-in emails being sent; for tests and shutdown.
func (s *Service) Wait() { s.sends.Wait() }

// UseLink signs in with a link's token and returns the new session's token,
// for the cookie. A link works once.
func (s *Service) UseLink(ctx context.Context, linkToken string) (string, error) {
	linkHash, ok := hashToken(linkToken)
	if !ok {
		return "", s.failed(ctx, nil)
	}
	token, hash := newToken()
	err := s.store.useLink(ctx, linkHash, hash, s.opts.IdleTTL, s.opts.MaxTTL)
	if errors.Is(err, ErrInvalidLink) {
		return "", s.failed(ctx, linkHash)
	}
	if err != nil {
		return "", err
	}
	return token, nil
}

// failed records a failed sign-in-link use and returns ErrInvalidLink.
func (s *Service) failed(ctx context.Context, linkHash []byte) error {
	if err := s.store.linkFailed(ctx, linkHash); err != nil {
		return err
	}
	return ErrInvalidLink
}

// Session returns the session's user and keeps the session alive.
func (s *Service) Session(ctx context.Context, sessionToken string) (Session, error) {
	hash, ok := hashToken(sessionToken)
	if !ok {
		return Session{}, ErrNoSession
	}
	return s.store.touch(ctx, hash, s.opts.IdleTTL)
}

// Logout ends the session.
func (s *Service) Logout(ctx context.Context, sessionToken string) error {
	hash, ok := hashToken(sessionToken)
	if !ok {
		return nil
	}
	return s.store.deleteSession(ctx, hash)
}

const tokenBytes = 32

// newToken returns 32 random bytes in base64url, and their SHA-256.
func newToken() (string, []byte) {
	b := make([]byte, tokenBytes)
	_, _ = rand.Read(b) // never fails (crypto/rand)
	token := base64.RawURLEncoding.EncodeToString(b)
	h := sha256.Sum256([]byte(token))
	return token, h[:]
}

// hashToken hashes a token that has the right shape; anything else can't be one.
func hashToken(token string) ([]byte, bool) {
	b, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(b) != tokenBytes {
		return nil, false
	}
	h := sha256.Sum256([]byte(token))
	return h[:], true
}
