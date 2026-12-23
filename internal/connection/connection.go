// Package connection owns connections: the configured endpoints of outside
// applications (ARCHITECTURE.md §3, §7). There are four kinds:
//
//	webhook_in  the application POSTs events to Synapse
//	poll_http   Synapse polls the application's REST API
//	http_out    a destination Synapse delivers events to over HTTP
//	email_out   a destination that sends email.send events as email
package connection

import (
	"encoding/json"
	"errors"
	"regexp"
	"time"

	"github.com/google/uuid"
)

type Kind string

const (
	KindWebhookIn Kind = "webhook_in"
	KindPollHTTP  Kind = "poll_http"
	KindHTTPOut   Kind = "http_out"
	KindEmailOut  Kind = "email_out"
)

// KindsList is the valid kinds, for error messages.
const KindsList = "webhook_in, poll_http, http_out, email_out"

func (k Kind) Valid() bool { return k.Inbound() || k.Outbound() }

// Inbound reports whether events can come from this kind of connection.
func (k Kind) Inbound() bool { return k == KindWebhookIn || k == KindPollHTTP }

// Outbound reports whether this kind of connection is a destination.
func (k Kind) Outbound() bool { return k == KindHTTPOut || k == KindEmailOut }

// Connection is a configured endpoint. Config is the validated, normalised
// JSON for its kind (defaults filled in). The secret is sealed and never
// leaves Synapse; the API only shows whether one is set.
type Connection struct {
	ID           uuid.UUID       `json:"id"`
	ProjectID    uuid.UUID       `json:"-"`
	Name         string          `json:"name"`
	Kind         Kind            `json:"kind"`
	Config       json.RawMessage `json:"config"`
	SealedSecret []byte          `json:"-"`
	HasSecret    bool            `json:"has_secret"`
	Enabled      bool            `json:"enabled"`
	CreatedAt    time.Time       `json:"created_at"`
	UpdatedAt    time.Time       `json:"updated_at"`
}

var (
	ErrNotFound  = errors.New("connection not found")
	ErrNameTaken = errors.New("connection name already in use")
	ErrInUse     = errors.New("connection is the destination of a route")
)

var eventTypePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,127}$`)

// ValidEventType reports whether s is a valid event type, e.g. "entropy.run.finished".
func ValidEventType(s string) bool { return eventTypePattern.MatchString(s) }

// EventTypeRule describes the event type format for error messages.
const EventTypeRule = "must be 1–128 characters: lowercase letters, digits, dots, dashes and underscores, starting with a letter or digit"
