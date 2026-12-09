// Package export turns a project's events into a downloadable file: a CSV or
// JSON Lines report, built in the background and stored in S3-compatible
// object storage (ARCHITECTURE.md §8.5).
package export

import (
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"synapse/internal/connection"
)

type Format string

const (
	FormatCSV  Format = "csv"
	FormatJSON Format = "json"
)

// ext and contentType of the produced file.
func (f Format) ext() string {
	if f == FormatJSON {
		return "jsonl"
	}
	return "csv"
}

func (f Format) contentType() string {
	if f == FormatJSON {
		return "application/x-ndjson"
	}
	return "text/csv; charset=utf-8"
}

// Query selects the events to export; empty fields don't filter.
type Query struct {
	Type               string     `json:"type,omitempty"`
	Status             string     `json:"status,omitempty"`
	SourceConnectionID *uuid.UUID `json:"source_connection_id,omitempty"`
	From               *time.Time `json:"from,omitempty"`
	To                 *time.Time `json:"to,omitempty"`
}

// Export is a report job.
type Export struct {
	ID          uuid.UUID  `json:"id"`
	ProjectID   uuid.UUID  `json:"-"`
	Format      Format     `json:"format"`
	Query       Query      `json:"query"`
	Fields      []string   `json:"fields"`
	Status      string     `json:"status"` // queued, running, succeeded, failed
	Error       *string    `json:"error"`
	RowCount    *int       `json:"row_count"`
	Attempts    int        `json:"-"`
	RequestedAt time.Time  `json:"requested_at"`
	StartedAt   *time.Time `json:"started_at"`
	FinishedAt  *time.Time `json:"finished_at"`
	Artifact    *Artifact  `json:"artifact"`
}

// Artifact is the produced file.
type Artifact struct {
	ID          uuid.UUID `json:"id"`
	ObjectKey   string    `json:"-"`
	ContentType string    `json:"content_type"`
	SizeBytes   int64     `json:"size_bytes"`
	SHA256      string    `json:"sha256"`
}

const (
	StatusQueued    = "queued"
	StatusRunning   = "running"
	StatusSucceeded = "succeeded"
	StatusFailed    = "failed"
)

const (
	DefaultMaxRows = 100_000
	maxFields      = 50
)

var eventStatuses = map[string]bool{"no_route": true, "pending": true, "delivered": true, "failed": true}

// FieldError points at an invalid part of an export request.
type FieldError struct{ Field, Message string }

func (e *FieldError) Error() string { return e.Field + ": " + e.Message }

// validate checks a request's format, query and fields.
func validate(format Format, q Query, fields []string) error {
	if format != FormatCSV && format != FormatJSON {
		return &FieldError{"format", "must be csv or json"}
	}
	if q.Type != "" && !connection.ValidEventType(q.Type) {
		return &FieldError{"query.type", connection.EventTypeRule}
	}
	if q.Status != "" && !eventStatuses[q.Status] {
		return &FieldError{"query.status", "must be one of no_route, pending, delivered, failed"}
	}
	if q.From != nil && q.To != nil && !q.From.Before(*q.To) {
		return &FieldError{"query.from", "must be before query.to"}
	}
	if format == FormatJSON && len(fields) > 0 {
		return &FieldError{"fields", "only apply to csv; json exports whole events"}
	}
	if len(fields) > maxFields {
		return &FieldError{"fields", "at most 50"}
	}
	for i, f := range fields {
		if f == "" || len(f) > 200 || strings.HasPrefix(f, ".") || strings.HasSuffix(f, ".") || strings.Contains(f, "..") {
			return &FieldError{"fields", "item " + strconv.Itoa(i) + " must be a dotted path such as payload.verdict"}
		}
	}
	return nil
}
