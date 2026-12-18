ALTER TABLE repository_runs ADD COLUMN IF NOT EXISTS mode TEXT NOT NULL DEFAULT 'activity'
    CHECK (mode IN ('activity', 'code'));
ALTER TABLE repository_runs DROP CONSTRAINT IF EXISTS repository_runs_status_check;
ALTER TABLE repository_runs ADD CONSTRAINT repository_runs_status_check
    CHECK (status IN ('queued', 'running', 'completed', 'failed', 'removing'));
CREATE INDEX IF NOT EXISTS repository_code_runs_idx ON repository_runs (repository)
    WHERE mode = 'code';
