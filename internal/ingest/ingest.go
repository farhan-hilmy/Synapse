// Package ingest accepts events (POST /v1/events, webhooks, and later the
// poller) and stores each one with its deliveries in a single transaction
// (ARCHITECTURE.md §6, "Ingest transaction").
package ingest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"synapse/internal/connection"
	"synapse/internal/delivery"
	"synapse/internal/routing"
)

const (
	MaxPayloadBytes   = 1 << 20 // 1 MiB
	MaxIdempotencyKey = 255
)

const (
	StatusNoRoute = "no_route"
	StatusPending = "pending"
)

// Input is one event to ingest. The project always comes from authentication
// (an API key or the webhook's connection), never from the payload.
type Input struct {
	ProjectID          uuid.UUID
	SourceConnectionID *uuid.UUID // nil for POST /v1/events
	Type               string
	IdempotencyKey     string          // "" = the event id (no deduplication)
	Payload            json.RawMessage // a JSON object
}

// Result is what the caller gets back.
type Result struct {
	EventID   uuid.UUID `json:"event_id"`
	Status    string    `json:"status"`
	Duplicate bool      `json:"duplicate"`
}

// InvalidError is an input problem the caller can fix.
type InvalidError struct {
	Field   string
	Message string
}

func (e *InvalidError) Error() string { return e.Field + ": " + e.Message }

// ErrTooLarge means the payload is over MaxPayloadBytes.
var ErrTooLarge = errors.New("payload too large")

// Validate checks an input and returns its payload decoded, for route filters.
func Validate(in Input) (map[string]any, error) {
	if !connection.ValidEventType(in.Type) {
		return nil, &InvalidError{Field: "type", Message: connection.EventTypeRule}
	}
	if len(in.IdempotencyKey) > MaxIdempotencyKey {
		return nil, &InvalidError{Field: "idempotency_key", Message: fmt.Sprintf("must be at most %d bytes", MaxIdempotencyKey)}
	}
	if len(in.Payload) > MaxPayloadBytes {
		return nil, ErrTooLarge
	}
	// Postgres jsonb can't store the NUL character; reject it up front
	// instead of failing inside the transaction.
	if bytes.Contains(in.Payload, []byte(`\u0000`)) {
		return nil, &InvalidError{Field: "payload", Message: `must not contain the \u0000 character`}
	}
	var doc map[string]any
	if err := json.Unmarshal(in.Payload, &doc); err != nil || doc == nil {
		return nil, &InvalidError{Field: "payload", Message: "must be a JSON object"}
	}
	return doc, nil
}

// Ingester stores events.
type Ingester struct{ pool *pgxpool.Pool }

func New(pool *pgxpool.Pool) *Ingester { return &Ingester{pool: pool} }

// Ingest validates and stores the event with one pending delivery per
// matching enabled route. A repeated idempotency key returns the existing
// event with Duplicate set; concurrent repeats still produce one event,
// because the unique index makes the second insert wait for the first.
func (i *Ingester) Ingest(ctx context.Context, in Input) (Result, error) {
	payload, err := Validate(in)
	if err != nil {
		return Result{}, err
	}
	var res Result
	err = pgx.BeginFunc(ctx, i.pool, func(tx pgx.Tx) error {
		routes, err := routing.Enabled(ctx, tx, in.ProjectID)
		if err != nil {
			return err
		}
		eventID := uuid.Must(uuid.NewV7())
		doc := map[string]any{"type": in.Type, "payload": payload}
		var deliveries []delivery.Delivery
		for _, rt := range routes {
			if !rt.Matches(in.SourceConnectionID, in.Type, doc) {
				continue
			}
			deliveries = append(deliveries, delivery.Delivery{
				ID: uuid.Must(uuid.NewV7()), ProjectID: in.ProjectID, EventID: eventID,
				RouteID: &rt.ID, RouteName: rt.Name, DestinationConnectionID: &rt.DestinationConnectionID,
				MaxAttempts: rt.MaxAttempts,
			})
		}
		status := StatusPending
		if len(deliveries) == 0 {
			status = StatusNoRoute // terminal at once
		}
		key := in.IdempotencyKey
		if key == "" {
			key = eventID.String()
		}

		err = tx.QueryRow(ctx,
			`INSERT INTO msg.events (id, project_id, source_connection_id, type, idempotency_key, payload, status, completed_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, CASE WHEN $7 = 'no_route' THEN now() END)
			 ON CONFLICT (project_id, idempotency_key) DO NOTHING
			 RETURNING id`,
			eventID, in.ProjectID, in.SourceConnectionID, in.Type, key, in.Payload, status).Scan(&res.EventID)
		if errors.Is(err, pgx.ErrNoRows) {
			res.Duplicate = true
			return tx.QueryRow(ctx,
				`SELECT id, status FROM msg.events WHERE project_id = $1 AND idempotency_key = $2`,
				in.ProjectID, key).Scan(&res.EventID, &res.Status)
		}
		if err != nil {
			return err
		}
		res.Status = status
		return delivery.InsertPending(ctx, tx, deliveries)
	})
	if err != nil {
		return Result{}, err
	}
	return res, nil
}
