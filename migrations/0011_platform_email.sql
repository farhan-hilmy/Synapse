-- Platform email (SYN-23): whether a project may send through Synapse's shared
-- email account, and the senders any of its emails may use.
ALTER TABLE core.projects
  ADD COLUMN platform_email  boolean NOT NULL DEFAULT false,
  ADD COLUMN allowed_senders text[]  NOT NULL DEFAULT '{}';
