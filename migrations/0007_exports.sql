-- Export jobs and the files they produce. ARCHITECTURE.md §5, §8.5.
CREATE TABLE report.exports (
  id           uuid PRIMARY KEY,
  project_id   uuid NOT NULL REFERENCES core.projects(id) ON DELETE CASCADE,
  format       text NOT NULL CHECK (format IN ('csv','json')),
  query        jsonb NOT NULL,                -- {type?, status?, source_connection_id?, from?, to?}
  fields       jsonb NOT NULL DEFAULT '[]',   -- CSV columns from event paths, e.g. ["payload.verdict"]
  status       text NOT NULL CHECK (status IN ('queued','running','succeeded','failed')),
  error        text,                          -- readable reason when status = failed
  row_count    int,
  attempts     int NOT NULL DEFAULT 0,
  locked_until timestamptz,                   -- running: lease; queued: not before (retry delay)
  requested_at timestamptz NOT NULL DEFAULT now(),
  started_at   timestamptz,
  finished_at  timestamptz
);
CREATE INDEX exports_project ON report.exports (project_id, requested_at DESC, id DESC);
CREATE INDEX exports_todo ON report.exports (locked_until NULLS FIRST) WHERE status IN ('queued','running');

CREATE TABLE report.artifacts (
  id           uuid PRIMARY KEY,
  project_id   uuid NOT NULL REFERENCES core.projects(id) ON DELETE CASCADE,
  export_id    uuid NOT NULL UNIQUE REFERENCES report.exports(id) ON DELETE CASCADE,
  object_key   text NOT NULL,                 -- projects/{project_id}/exports/{export_id}.{ext}
  content_type text NOT NULL,
  size_bytes   bigint NOT NULL,
  sha256       text NOT NULL,
  created_at   timestamptz NOT NULL DEFAULT now()
);
