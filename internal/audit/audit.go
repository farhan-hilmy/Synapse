// Package audit records who did what: an append-only log in core.audit_log
// (ARCHITECTURE.md §10).
//
// Who acts travels in the request's context (WithActor), set where a request
// is authenticated: the admin token and project keys (package project), and
// dashboard sessions (package dashboard). Each module writes its entries with
// Record inside the transaction of the change itself, so a change can't
// happen without its entry. Entries never hold secrets, tokens or email
// contents.
package audit

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"

	"synapse/internal/platform/db"
)

// Kind is who acted.
type Kind string

const (
	KindUser      Kind = "user"      // signed in to the dashboard
	KindAdmin     Kind = "admin"     // the admin token, in the API or the dashboard
	KindAPIKey    Kind = "api_key"   // a project API key, by its prefix
	KindAnonymous Kind = "anonymous" // not signed in, e.g. a failed sign-in
	KindSystem    Kind = "system"    // Synapse itself, outside any request
)

// Actor is who acted, and from which IP address.
type Actor struct {
	Kind   Kind       `json:"kind"`
	UserID *uuid.UUID `json:"user_id"`
	Label  string     `json:"label"` // a user's email, a key's prefix; "" otherwise
	IP     string     `json:"-"`
}

func Admin(ip string) Actor          { return Actor{Kind: KindAdmin, IP: ip} }
func APIKey(prefix, ip string) Actor { return Actor{Kind: KindAPIKey, Label: prefix, IP: ip} }
func Anonymous(ip string) Actor      { return Actor{Kind: KindAnonymous, IP: ip} }
func User(id uuid.UUID, email, ip string) Actor {
	return Actor{Kind: KindUser, UserID: &id, Label: email, IP: ip}
}

type ctxKey struct{}

// WithActor returns ctx carrying who acts.
func WithActor(ctx context.Context, a Actor) context.Context {
	return context.WithValue(ctx, ctxKey{}, a)
}

// ActorFrom is who acts in ctx: Synapse itself when nobody was set.
func ActorFrom(ctx context.Context) Actor {
	if a, ok := ctx.Value(ctxKey{}).(Actor); ok {
		return a
	}
	return Actor{Kind: KindSystem}
}

// AsUser returns ctx with the user as the actor, keeping the IP address of
// whoever acted before (an anonymous visitor who has just signed in).
func AsUser(ctx context.Context, id uuid.UUID, email string) context.Context {
	return WithActor(ctx, User(id, email, ActorFrom(ctx).IP))
}

// Actions recorded.
const (
	LoginSucceeded = "login.succeeded"
	LoginFailed    = "login.failed"
	Logout         = "logout"

	InvitationSent      = "invitation.sent"
	InvitationCancelled = "invitation.cancelled"
	InvitationAccepted  = "invitation.accepted"
	MemberAdded         = "member.added"
	MemberRoleChanged   = "member.role_changed"
	MemberRemoved       = "member.removed"
	MemberLeft          = "member.left"

	APIKeyCreated = "api_key.created"
	APIKeyRevoked = "api_key.revoked"

	ProjectCreated = "project.created"
	ProjectUpdated = "project.updated"

	UserCreated              = "user.created"
	UserUpdated              = "user.updated" // name
	UserDisabled             = "user.disabled"
	UserEnabled              = "user.enabled"
	UserPlatformAdminGranted = "user.platform_admin_granted"
	UserPlatformAdminRevoked = "user.platform_admin_revoked"

	ConnectionCreated = "connection.created"
	ConnectionUpdated = "connection.updated"
	ConnectionDeleted = "connection.deleted"
	RouteCreated      = "route.created"
	RouteUpdated      = "route.updated"
	RouteDeleted      = "route.deleted"

	DeliveryRetried = "delivery.retried"
	ExportRequested = "export.requested"
)

// Actions lists every action, for filters.
var Actions = []string{
	LoginSucceeded, LoginFailed, Logout,
	InvitationSent, InvitationCancelled, InvitationAccepted,
	MemberAdded, MemberRoleChanged, MemberRemoved, MemberLeft,
	APIKeyCreated, APIKeyRevoked,
	ProjectCreated, ProjectUpdated,
	UserCreated, UserUpdated, UserDisabled, UserEnabled, UserPlatformAdminGranted, UserPlatformAdminRevoked,
	ConnectionCreated, ConnectionUpdated, ConnectionDeleted, RouteCreated, RouteUpdated, RouteDeleted,
	DeliveryRetried, ExportRequested,
}

// Target is what an action was done to.
type Target struct {
	Type  string `json:"type"`  // user, api_key, connection, route, delivery, export, project, invitation
	ID    string `json:"id"`    // its id
	Label string `json:"label"` // a readable name: an email, a key's name, a connection's name
}

// Entry is one thing done.
type Entry struct {
	ProjectID *uuid.UUID     // nil for actions outside a project
	Action    string         // one of the constants above
	Target    Target         //
	Details   map[string]any // what changed; never secrets, tokens or email contents
}

// Record writes the entry, done by ctx's actor. q should be the transaction
// of the change itself.
func Record(ctx context.Context, q db.Querier, e Entry) error {
	a := ActorFrom(ctx)
	if e.Details == nil {
		e.Details = map[string]any{}
	}
	details, err := json.Marshal(e.Details)
	if err != nil {
		return fmt.Errorf("audit details: %w", err)
	}
	_, err = q.Exec(ctx, `
		INSERT INTO core.audit_log (id, actor_kind, actor_user_id, actor_label, ip, project_id, action,
		  target_type, target_id, target_label, details)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
		uuid.Must(uuid.NewV7()), a.Kind, a.UserID, a.Label, a.IP, e.ProjectID, e.Action,
		e.Target.Type, e.Target.ID, e.Target.Label, details)
	if err != nil {
		return fmt.Errorf("audit %s: %w", e.Action, err)
	}
	return nil
}

// Change is a setting's value before and after.
type Change struct {
	From any `json:"from"`
	To   any `json:"to"`
}
