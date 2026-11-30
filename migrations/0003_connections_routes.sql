-- Connections (where events come from and go to) and routes. ARCHITECTURE.md §5, §7.
CREATE TABLE core.connections (
  id          uuid PRIMARY KEY,
  project_id  uuid NOT NULL REFERENCES core.projects(id) ON DELETE CASCADE,
  name        text NOT NULL,
  kind        text NOT NULL CHECK (kind IN ('webhook_in','poll_http','http_out')),
  config      jsonb NOT NULL,           -- non-secret settings, validated per kind
  secret      bytea,                    -- AES-256-GCM sealed JSON, bound to the connection id
  enabled     boolean NOT NULL DEFAULT true,
  created_at  timestamptz NOT NULL DEFAULT now(),
  updated_at  timestamptz NOT NULL DEFAULT now(),
  UNIQUE (project_id, name),
  UNIQUE (project_id, id)               -- target of the project-scoped foreign keys below
);
CREATE INDEX connections_project ON core.connections (project_id, created_at DESC);

CREATE TABLE core.routes (
  id                        uuid PRIMARY KEY,
  project_id                uuid NOT NULL REFERENCES core.projects(id) ON DELETE CASCADE,
  name                      text NOT NULL,
  source_connection_id      uuid,                    -- NULL = any source
  event_type                text,                    -- NULL = any type
  filter                    jsonb NOT NULL DEFAULT '[]',
  destination_connection_id uuid NOT NULL,           -- an http_out connection
  max_attempts              int NOT NULL DEFAULT 5 CHECK (max_attempts BETWEEN 1 AND 20),
  enabled                   boolean NOT NULL DEFAULT true,
  created_at                timestamptz NOT NULL DEFAULT now(),
  updated_at                timestamptz NOT NULL DEFAULT now(),
  UNIQUE (project_id, name),
  -- Composite keys make it impossible for a route to point at another project's connection.
  FOREIGN KEY (project_id, source_connection_id)
    REFERENCES core.connections (project_id, id) ON DELETE CASCADE,
  FOREIGN KEY (project_id, destination_connection_id)
    REFERENCES core.connections (project_id, id) ON DELETE RESTRICT
);
CREATE INDEX routes_project ON core.routes (project_id, created_at DESC);
CREATE INDEX routes_destination ON core.routes (destination_connection_id);
