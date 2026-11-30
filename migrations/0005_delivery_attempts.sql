-- One row per delivery attempt: the operational log behind the event timeline. ARCHITECTURE.md §5.
CREATE TABLE ops.delivery_attempts (
  id               bigserial PRIMARY KEY,
  project_id       uuid NOT NULL,
  delivery_id      uuid NOT NULL REFERENCES msg.deliveries(id) ON DELETE CASCADE,
  attempt          int NOT NULL,
  started_at       timestamptz NOT NULL,
  duration_ms      int NOT NULL,
  http_status      int,
  outcome          text NOT NULL CHECK (outcome IN ('success','retryable_error','permanent_error')),
  error            text,                      -- e.g. "HTTP 503 Service Unavailable", "timeout after 10s"
  response_excerpt text                       -- first 2 KiB of the response body
);
CREATE INDEX delivery_attempts_delivery ON ops.delivery_attempts (delivery_id, attempt);
CREATE INDEX delivery_attempts_project_time ON ops.delivery_attempts (project_id, started_at DESC);
