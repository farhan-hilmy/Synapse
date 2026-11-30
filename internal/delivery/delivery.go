// Package delivery owns deliveries: one event going to one destination, with
// its retries (ARCHITECTURE.md §3, §6). Ingest creates them; workers send them.
package delivery

import (
	"context"
	"time"

	"github.com/google/uuid"

	"synapse/internal/platform/db"
)

type Status string

const (
	StatusPending    Status = "pending"
	StatusInProgress Status = "in_progress"
	StatusSucceeded  Status = "succeeded"
	StatusDead       Status = "dead"
)

// Delivery is one event going to one destination.
type Delivery struct {
	ID                      uuid.UUID
	ProjectID               uuid.UUID
	EventID                 uuid.UUID
	RouteID                 *uuid.UUID // nil once the route is deleted
	RouteName               string     // as it was when the event arrived
	DestinationConnectionID *uuid.UUID // nil once the connection is deleted
	Status                  Status
	Attempts                int
	MaxAttempts             int
	NextAttemptAt           time.Time
	LastError               *string
	CreatedAt               time.Time
	CompletedAt             *time.Time
}

// InsertPending creates pending deliveries, due now. q is normally the ingest
// transaction, so an event is never stored without its deliveries.
func InsertPending(ctx context.Context, q db.Querier, ds []Delivery) error {
	for _, d := range ds {
		if _, err := q.Exec(ctx,
			`INSERT INTO msg.deliveries (id, project_id, event_id, route_id, route_name, destination_connection_id, status, max_attempts)
			 VALUES ($1, $2, $3, $4, $5, $6, 'pending', $7)`,
			d.ID, d.ProjectID, d.EventID, d.RouteID, d.RouteName, d.DestinationConnectionID, d.MaxAttempts); err != nil {
			return err
		}
	}
	return nil
}
