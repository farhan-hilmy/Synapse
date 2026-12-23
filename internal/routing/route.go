// Package routing owns routes: rules that send matching events from a source
// to an http_out or email_out destination (ARCHITECTURE.md §3, §7.4).
package routing

import (
	"errors"
	"time"

	"github.com/google/uuid"

	"synapse/internal/filter"
)

// Route matches events by source, type and filter, and names the destination.
type Route struct {
	ID                      uuid.UUID     `json:"id"`
	ProjectID               uuid.UUID     `json:"-"`
	Name                    string        `json:"name"`
	SourceConnectionID      *uuid.UUID    `json:"source_connection_id"` // nil = any source
	EventType               *string       `json:"event_type"`           // nil = any type
	Filter                  filter.Filter `json:"filter"`
	DestinationConnectionID uuid.UUID     `json:"destination_connection_id"`
	MaxAttempts             int           `json:"max_attempts"`
	Enabled                 bool          `json:"enabled"`
	CreatedAt               time.Time     `json:"created_at"`
	UpdatedAt               time.Time     `json:"updated_at"`
}

const (
	defaultMaxAttempts = 5
	minMaxAttempts     = 1
	maxMaxAttempts     = 20
)

var (
	ErrNotFound  = errors.New("route not found")
	ErrNameTaken = errors.New("route name already in use")
)

// Matches reports whether an event from source (nil for the direct API) with
// this type and decoded body is selected by the route. doc is the object the
// filter sees: {"type": ..., "payload": ...}.
func (r Route) Matches(source *uuid.UUID, eventType string, doc any) bool {
	if !r.Enabled {
		return false
	}
	if r.SourceConnectionID != nil && (source == nil || *source != *r.SourceConnectionID) {
		return false
	}
	if r.EventType != nil && *r.EventType != eventType {
		return false
	}
	return r.Filter.Match(doc)
}
