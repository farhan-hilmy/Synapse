-- Per-project retention: finished events, logs and exports older than this are deleted. ARCHITECTURE.md §6.
ALTER TABLE core.projects
  ADD COLUMN retention_days int NOT NULL DEFAULT 30 CHECK (retention_days BETWEEN 1 AND 365);

-- The retention job finds old rows by these.
CREATE INDEX events_finished_age ON msg.events (project_id, received_at) WHERE status <> 'pending';
CREATE INDEX poll_runs_age ON ops.poll_runs (project_id, started_at);
