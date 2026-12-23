-- email_out connections: a destination that sends email.send events as email (SYN-22).
ALTER TABLE core.connections DROP CONSTRAINT connections_kind_check;
ALTER TABLE core.connections ADD CONSTRAINT connections_kind_check
  CHECK (kind IN ('webhook_in','poll_http','http_out','email_out'));
