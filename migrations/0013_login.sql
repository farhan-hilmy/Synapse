-- Email link sign-in (internal/login). Only SHA-256 hashes of link and
-- session tokens are stored; the tokens themselves exist only in the email
-- and the browser's cookie.

CREATE TABLE core.login_links (
  token_hash bytea PRIMARY KEY,
  user_id    uuid NOT NULL REFERENCES core.users(id) ON DELETE CASCADE,
  created_at timestamptz NOT NULL DEFAULT now(),
  expires_at timestamptz NOT NULL,
  used_at    timestamptz                       -- a link works once
);
CREATE INDEX login_links_user ON core.login_links (user_id);
CREATE INDEX login_links_expires ON core.login_links (expires_at);

-- Every accepted link request, known address or not, for the rate limits.
-- Rows older than a day are deleted.
CREATE TABLE core.login_requests (
  email text NOT NULL,
  ip    text NOT NULL,
  at    timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX login_requests_email ON core.login_requests (email, at);
CREATE INDEX login_requests_ip ON core.login_requests (ip, at);
CREATE INDEX login_requests_at ON core.login_requests (at);

CREATE TABLE core.sessions (
  id_hash        bytea PRIMARY KEY,
  user_id        uuid NOT NULL REFERENCES core.users(id) ON DELETE CASCADE,
  created_at     timestamptz NOT NULL DEFAULT now(),
  last_seen_at   timestamptz NOT NULL DEFAULT now(),
  expires_at     timestamptz NOT NULL,           -- moves forward while the session is used
  max_expires_at timestamptz NOT NULL            -- never moves
);
CREATE INDEX sessions_user ON core.sessions (user_id);
CREATE INDEX sessions_expires ON core.sessions (expires_at);
