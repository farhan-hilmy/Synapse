-- Polling: scheduling state on poll_http connections, and one row per poll. ARCHITECTURE.md §5, §6.
ALTER TABLE core.connections
  ADD COLUMN next_poll_at      timestamptz,   -- poll_http only; NULL = due now
  ADD COLUMN poll_locked_until timestamptz;   -- poll_http only; lease held by the poll in progress

CREATE INDEX connections_poll_due ON core.connections (next_poll_at NULLS FIRST)
  WHERE kind = 'poll_http' AND enabled;

CREATE TABLE ops.poll_runs (
  id            bigserial PRIMARY KEY,
  project_id    uuid NOT NULL,
  connection_id uuid NOT NULL REFERENCES core.connections(id) ON DELETE CASCADE,
  trigger       text NOT NULL CHECK (trigger IN ('schedule','manual')),
  started_at    timestamptz NOT NULL,
  duration_ms   int NOT NULL,
  items_seen    int NOT NULL DEFAULT 0,       -- items in the list response
  items_ready   int NOT NULL DEFAULT 0,       -- items that passed the ready filter
  items_new     int NOT NULL DEFAULT 0,       -- items that became new events
  error         text                          -- why the poll, or some of its items, failed
);
CREATE INDEX poll_runs_connection ON ops.poll_runs (connection_id, started_at DESC);
