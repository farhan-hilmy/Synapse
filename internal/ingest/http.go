package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"synapse/internal/connection"
	"synapse/internal/platform/httpx"
	"synapse/internal/platform/secrets"
	"synapse/internal/project"
)

type ingester interface {
	Ingest(ctx context.Context, in Input) (Result, error)
}

type connections interface {
	GetUnscoped(ctx context.Context, id uuid.UUID) (connection.Connection, error)
}

// Handler serves POST /v1/events and POST /v1/hooks/{connection_id}.
type Handler struct {
	ingester    ingester
	connections connections
	sealer      *secrets.Sealer
	auth        func(http.Handler) http.Handler
}

func NewHandler(i ingester, conns connections, sealer *secrets.Sealer, auth func(http.Handler) http.Handler) *Handler {
	return &Handler{ingester: i, connections: conns, sealer: sealer, auth: auth}
}

// envelopeSlack leaves room for the {"type": ..., "payload": ...} wrapper
// around a maximum-size payload.
const envelopeSlack = 16 << 10

func (h *Handler) Register(mux httpx.Router) {
	mux.Handle("POST /v1/events", h.auth(httpx.Handle(h.postEvent)))
	// Authenticated by the connection's own secret, not a project key.
	mux.Handle("POST /v1/hooks/{connection_id}", httpx.Handle(h.postHook))
}

func apiError(err error) error {
	if ie, ok := errors.AsType[*InvalidError](err); ok {
		return httpx.ValidationFailed(ie.Field, "%s", ie.Error())
	}
	if errors.Is(err, ErrTooLarge) {
		return httpx.PayloadTooLarge(MaxPayloadBytes)
	}
	return err
}

func writeResult(w http.ResponseWriter, res Result) {
	status := http.StatusAccepted
	if res.Duplicate {
		status = http.StatusOK
	}
	httpx.WriteJSON(w, status, res)
}

func (h *Handler) postEvent(w http.ResponseWriter, r *http.Request) error {
	projectID, ok := project.ID(r.Context())
	if !ok {
		panic("ingest: POST /v1/events reached without project authentication")
	}
	var req struct {
		Type    string          `json:"type"`
		Payload json.RawMessage `json:"payload"`
	}
	if err := httpx.DecodeJSON(w, r, &req, MaxPayloadBytes+envelopeSlack); err != nil {
		return err
	}
	res, err := h.ingester.Ingest(r.Context(), Input{
		ProjectID: projectID, Type: req.Type, Payload: req.Payload,
		IdempotencyKey: strings.TrimSpace(r.Header.Get("Idempotency-Key")),
	})
	if err != nil {
		return apiError(err)
	}
	writeResult(w, res)
	return nil
}

func (h *Handler) postHook(w http.ResponseWriter, r *http.Request) error {
	// Unknown, disabled and non-webhook connections all look the same: 404.
	id, err := httpx.PathUUID(r, "connection_id", "webhook")
	if err != nil {
		return err
	}
	c, err := h.connections.GetUnscoped(r.Context(), id)
	if errors.Is(err, connection.ErrNotFound) || (err == nil && (c.Kind != connection.KindWebhookIn || !c.Enabled)) {
		return httpx.NotFound("webhook")
	}
	if err != nil {
		return err
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxPayloadBytes))
	if err != nil {
		if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
			return httpx.PayloadTooLarge(MaxPayloadBytes)
		}
		return httpx.InvalidRequest("could not read the request body")
	}

	var cfg connection.WebhookInConfig
	if err := json.Unmarshal(c.Config, &cfg); err != nil {
		return err
	}
	var sec connection.WebhookInSecret
	if has, err := connection.OpenSecret(h.sealer, c, &sec); err != nil || !has {
		slog.ErrorContext(r.Context(), "webhook secret unavailable", "connection_id", c.ID, "error", err)
		return httpx.Unauthorized()
	}
	if !verifyWebhook(cfg, sec.Key, r, body) {
		return httpx.Unauthorized()
	}

	doc, err := decodeObject(body)
	if err != nil {
		return apiError(err)
	}
	eventType, err := webhookEventType(cfg, r, doc)
	if err != nil {
		return apiError(err)
	}
	res, err := h.ingester.Ingest(r.Context(), Input{
		ProjectID: c.ProjectID, SourceConnectionID: &c.ID, Type: eventType, Payload: body,
		IdempotencyKey: webhookIdempotencyKey(c, cfg, r, doc, body),
	})
	if err != nil {
		return apiError(err)
	}
	writeResult(w, res)
	return nil
}
