-- Project owners invite people (internal/login) and create API keys from the dashboard.

-- Who created a key from the dashboard; NULL for keys made with the admin token.
ALTER TABLE core.api_keys ADD COLUMN created_by uuid REFERENCES core.users(id) ON DELETE SET NULL;

CREATE TABLE core.invitations (
  id           uuid PRIMARY KEY,
  project_id   uuid NOT NULL REFERENCES core.projects(id) ON DELETE CASCADE,
  user_id      uuid NOT NULL REFERENCES core.users(id) ON DELETE CASCADE,  -- created at invite time if needed
  role         text NOT NULL CHECK (role IN ('owner','editor','viewer')),
  invited_by   uuid REFERENCES core.users(id) ON DELETE SET NULL,          -- NULL: the admin token
  token_hash   bytea NOT NULL UNIQUE,                                      -- SHA-256 of the emailed token
  created_at   timestamptz NOT NULL DEFAULT now(),
  expires_at   timestamptz NOT NULL,
  accepted_at  timestamptz,
  cancelled_at timestamptz
);
CREATE INDEX invitations_project ON core.invitations (project_id, created_at);
CREATE INDEX invitations_user ON core.invitations (user_id);
