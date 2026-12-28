-- People (SYN-26): user accounts and their roles in projects.
CREATE TABLE core.users (
  id             uuid PRIMARY KEY,
  email          text NOT NULL CHECK (email = lower(email) AND email LIKE '%_@_%'),
  name           text NOT NULL DEFAULT '',
  platform_admin boolean NOT NULL DEFAULT false,  -- sees and manages every project
  created_at     timestamptz NOT NULL DEFAULT now(),
  disabled_at    timestamptz                      -- set: can't log in
);
CREATE UNIQUE INDEX users_email ON core.users (email);

CREATE TABLE core.memberships (
  project_id  uuid NOT NULL REFERENCES core.projects(id) ON DELETE CASCADE,
  user_id     uuid NOT NULL REFERENCES core.users(id) ON DELETE CASCADE,
  role        text NOT NULL CHECK (role IN ('owner','editor','viewer')),
  created_at  timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (project_id, user_id)
);
CREATE INDEX memberships_user ON core.memberships (user_id);
