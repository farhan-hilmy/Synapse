-- Projects (the isolation boundary) and their API keys. ARCHITECTURE.md §5.
CREATE TABLE core.projects (
  id          uuid PRIMARY KEY,
  slug        text NOT NULL UNIQUE CHECK (slug ~ '^[a-z0-9][a-z0-9-]{1,62}$'),
  name        text NOT NULL,
  created_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE core.api_keys (
  id           uuid PRIMARY KEY,
  project_id   uuid NOT NULL REFERENCES core.projects(id) ON DELETE CASCADE,
  name         text NOT NULL,
  prefix       text NOT NULL,                 -- "syn_ab12cd34", shown in lists
  token_hash   bytea NOT NULL UNIQUE,         -- sha256(token); the token is shown once
  created_at   timestamptz NOT NULL DEFAULT now(),
  last_used_at timestamptz,
  revoked_at   timestamptz
);
CREATE INDEX api_keys_project ON core.api_keys (project_id, created_at DESC);
