package login

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"time"

	"github.com/google/uuid"

	"synapse/internal/access"
	"synapse/internal/email"
	"synapse/internal/user"
)

var (
	// ErrInvalidInvite: the invitation is unknown, accepted, cancelled or expired, or its user is disabled.
	ErrInvalidInvite = errors.New("this invitation has expired, was cancelled, or was already used")
	ErrAlreadyMember = errors.New("that person is already a member of this project")
	ErrUserDisabled  = errors.New("that person's account is disabled; an admin must turn it back on first")
	ErrTooManyInvite = errors.New("too many invitations from this project in the last hour; try again later")
	ErrBadRole       = errors.New("role must be owner, editor or viewer")
	ErrNoInvite      = errors.New("invitation not found")
)

const (
	inviteTTL             = 7 * 24 * time.Hour
	invitesPerProjectHour = 20
)

// Invitation is a pending invitation to a project.
type Invitation struct {
	ID        uuid.UUID
	Email     string
	Role      access.Role
	InvitedBy string // the inviter's email; "" for the admin token
	CreatedAt time.Time
	ExpiresAt time.Time
}

// InviteRequest is who invites whom to which project.
type InviteRequest struct {
	ProjectID   uuid.UUID
	ProjectName string
	Email       string
	Role        access.Role
	InvitedBy   *uuid.UUID // nil: the admin token
	InviterName string     // for the email, e.g. "Ana Lima" or "An admin"
}

// Invite invites a person to a project by email, creating their account if
// they have none. Any earlier pending invitation of theirs to the project is
// cancelled. The email, with a link that signs them in and accepts, is sent
// in the background through the platform email account.
func (s *Service) Invite(ctx context.Context, req InviteRequest) (Invitation, error) {
	addr, ok := user.NormalizeEmail(req.Email)
	if !ok {
		return Invitation{}, ErrBadEmail
	}
	if !req.Role.Valid() {
		return Invitation{}, ErrBadRole
	}
	u, err := s.users.EnsureUser(ctx, addr)
	if err != nil {
		return Invitation{}, err
	}
	if u.Disabled() {
		return Invitation{}, ErrUserDisabled
	}
	token, hash := newToken()
	inv := Invitation{ID: uuid.Must(uuid.NewV7()), Email: u.Email, Role: req.Role}
	inv.CreatedAt, inv.ExpiresAt, err = s.store.createInvite(ctx, inv.ID, req.ProjectID, u.ID, u.Email, req.Role, req.InvitedBy, hash, inviteTTL, invitesPerProjectHour)
	if err != nil {
		return Invitation{}, err
	}
	sendCtx := context.WithoutCancel(ctx)
	s.sends.Go(func() { s.sendInvite(sendCtx, req, u, token, hash) })
	return inv, nil
}

func (s *Service) sendInvite(ctx context.Context, req InviteRequest, u user.User, token string, hash []byte) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	link := s.opts.PublicURL + "/ui/invite?token=" + token
	who := req.InviterName
	if who == "" {
		who = "An admin"
	}
	subject := fmt.Sprintf("Join %s on Synapse", req.ProjectName)
	text := fmt.Sprintf("%s invited you to the project %q on Synapse, as %s.\n\nJoin it here:\n\n%s\n\n"+
		"The link signs you in. It works once, within 7 days. If you didn't expect this, ignore this email.\n",
		who, req.ProjectName, req.Role, link)
	htmlBody := fmt.Sprintf(`<p>%s invited you to the project <strong>%s</strong> on Synapse, as %s.</p>`+
		`<p><a href="%s">Join %s</a></p><p>The link signs you in. It works once, within 7 days. `+
		`If you didn't expect this, ignore this email.</p>`,
		html.EscapeString(who), html.EscapeString(req.ProjectName), html.EscapeString(string(req.Role)),
		html.EscapeString(link), html.EscapeString(req.ProjectName))
	m := email.Message{From: s.opts.From, To: email.Addresses{u.Email}, Subject: subject, Text: text, HTML: htmlBody}
	res, err := s.sender.Send(ctx, "invite-"+hex.EncodeToString(hash[:16]), "", m)
	switch {
	case err != nil:
		s.opts.Logger.ErrorContext(ctx, "invitation email not sent", "user_id", u.ID, "project_id", req.ProjectID, "error", err)
	case res.Status >= 300:
		s.opts.Logger.ErrorContext(ctx, "invitation email not sent", "user_id", u.ID, "project_id", req.ProjectID, "error", res.Describe())
	default:
		s.opts.Logger.InfoContext(ctx, "invitation email sent", "user_id", u.ID, "project_id", req.ProjectID)
	}
}

// Invitations lists a project's pending invitations, newest first.
func (s *Service) Invitations(ctx context.Context, projectID uuid.UUID) ([]Invitation, error) {
	return s.store.pendingInvites(ctx, projectID)
}

// CancelInvite cancels a pending invitation (ErrNoInvite if there's none).
func (s *Service) CancelInvite(ctx context.Context, projectID, id uuid.UUID) error {
	return s.store.cancelInvite(ctx, projectID, id)
}

// InviteDetails is what an invitation's page shows before it's accepted.
type InviteDetails struct {
	ProjectName string
	Email       string
	Role        access.Role
}

// LookupInvite checks an invitation's token without using it.
func (s *Service) LookupInvite(ctx context.Context, token string) (InviteDetails, error) {
	hash, ok := hashToken(token)
	if !ok {
		return InviteDetails{}, ErrInvalidInvite
	}
	return s.store.lookupInvite(ctx, hash)
}

// AcceptInvite accepts an invitation: the person becomes a member (unless
// they already are, then their role stays) and is signed in. It returns the
// new session's token and the project.
func (s *Service) AcceptInvite(ctx context.Context, token string) (string, uuid.UUID, error) {
	hash, ok := hashToken(token)
	if !ok {
		return "", uuid.Nil, ErrInvalidInvite
	}
	session, sessionHash := newToken()
	projectID, err := s.store.acceptInvite(ctx, hash, sessionHash, s.opts.IdleTTL, s.opts.MaxTTL)
	if err != nil {
		return "", uuid.Nil, err
	}
	return session, projectID, nil
}
