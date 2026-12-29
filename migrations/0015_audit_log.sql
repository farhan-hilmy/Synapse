-- The audit log (internal/audit): who did what, when, from where. Append-only.

CREATE TABLE core.audit_log (
  id            uuid PRIMARY KEY,                   -- UUIDv7
  at            timestamptz NOT NULL DEFAULT now(),
  actor_kind    text NOT NULL CHECK (actor_kind IN ('user','admin','api_key','anonymous','system')),
  actor_user_id uuid,                               -- users; no foreign key, so the entry outlives anything
  actor_label   text NOT NULL DEFAULT '',           -- a user's email, an API key's prefix, '' otherwise
  ip            text NOT NULL DEFAULT '',
  project_id    uuid,                               -- NULL for actions outside a project (users, logins)
  action        text NOT NULL,                      -- e.g. member.role_changed
  target_type   text NOT NULL DEFAULT '',
  target_id     text NOT NULL DEFAULT '',
  target_label  text NOT NULL DEFAULT '',           -- e.g. the member's email, the key's name
  details       jsonb NOT NULL DEFAULT '{}'         -- never secrets, tokens or email contents
);
CREATE INDEX audit_log_project ON core.audit_log (project_id, at DESC, id DESC);
CREATE INDEX audit_log_at ON core.audit_log (at DESC, id DESC);

-- Entries can't be changed, and only deleted once they are 365 days old
-- (the retention job).
CREATE FUNCTION core.audit_log_append_only() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF TG_OP = 'DELETE' THEN
    IF OLD.at < now() - interval '365 days' THEN
      RETURN OLD;
    END IF;
  END IF;
  RAISE EXCEPTION 'core.audit_log is append-only';
END
$$;
CREATE TRIGGER audit_log_append_only BEFORE UPDATE OR DELETE ON core.audit_log
  FOR EACH ROW EXECUTE FUNCTION core.audit_log_append_only();
CREATE TRIGGER audit_log_no_truncate BEFORE TRUNCATE ON core.audit_log
  FOR EACH STATEMENT EXECUTE FUNCTION core.audit_log_append_only();
