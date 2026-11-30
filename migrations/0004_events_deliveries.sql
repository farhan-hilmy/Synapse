-- Events and their deliveries. ARCHITECTURE.md §5, §6.
CREATE TABLE msg.events (
  id                   uuid PRIMARY KEY,
  project_id           uuid NOT NULL REFERENCES core.projects(id) ON DELETE CASCADE,
  source_connection_id uuid REFERENCES core.connections(id) ON DELETE SET NULL, -- NULL = direct API
  type                 text NOT NULL,
  idempotency_key      text NOT NULL,          -- defaults to the event id when the caller sends none
  payload              jsonb NOT NULL,         -- a JSON object, at most 1 MiB
  status               text NOT NULL CHECK (status IN ('no_route','pending','delivered','failed')),
  received_at          timestamptz NOT NULL DEFAULT now(),
  completed_at         timestamptz,            -- when the last delivery reached a terminal state
  UNIQUE (project_id, idempotency_key)
);
CREATE INDEX events_project_time ON msg.events (project_id, received_at DESC, id DESC);
CREATE INDEX events_project_type ON msg.events (project_id, type, received_at DESC);
CREATE INDEX events_project_status ON msg.events (project_id, status, received_at DESC);

-- Deliveries outlive the route and destination that created them, so history
-- survives configuration changes: the references are cleared, and the route's
-- name is kept as it was when the event arrived.
CREATE TABLE msg.deliveries (
  id                        uuid PRIMARY KEY,
  project_id                uuid NOT NULL,
  event_id                  uuid NOT NULL REFERENCES msg.events(id) ON DELETE CASCADE,
  route_id                  uuid REFERENCES core.routes(id) ON DELETE SET NULL,
  route_name                text NOT NULL,
  destination_connection_id uuid REFERENCES core.connections(id) ON DELETE SET NULL,
  status                    text NOT NULL CHECK (status IN ('pending','in_progress','succeeded','dead')),
  attempts                  int NOT NULL DEFAULT 0,
  max_attempts              int NOT NULL,
  next_attempt_at           timestamptz NOT NULL DEFAULT now(),
  locked_until              timestamptz,
  last_error                text,
  created_at                timestamptz NOT NULL DEFAULT now(),
  completed_at              timestamptz,
  UNIQUE (event_id, route_id)
);
CREATE INDEX deliveries_event ON msg.deliveries (event_id);
CREATE INDEX deliveries_due ON msg.deliveries (next_attempt_at) WHERE status = 'pending';
CREATE INDEX deliveries_lease ON msg.deliveries (locked_until) WHERE status = 'in_progress';
