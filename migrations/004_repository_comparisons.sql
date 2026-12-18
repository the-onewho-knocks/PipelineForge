ALTER TABLE repository_runs ADD COLUMN IF NOT EXISTS revision TEXT NOT NULL DEFAULT '';
ALTER TABLE repository_runs ADD COLUMN IF NOT EXISTS base_revision TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS repository_active_runs_idx ON repository_runs (mode, status)
    WHERE status IN ('queued', 'running');
