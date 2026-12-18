CREATE TABLE IF NOT EXISTS repository_runs (
    id UUID PRIMARY KEY,
    repository TEXT NOT NULL,
    max_pages INTEGER NOT NULL CHECK (max_pages BETWEEN 1 AND 5),
    status TEXT NOT NULL DEFAULT 'queued' CHECK (status IN ('queued', 'running', 'completed', 'failed')),
    attempts INTEGER NOT NULL DEFAULT 0,
    available_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    published_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    started_at TIMESTAMPTZ,
    loaded_at TIMESTAMPTZ,
    finished_at TIMESTAMPTZ,
    metadata JSONB,
    coverage JSONB,
    report JSONB,
    error TEXT
);

CREATE INDEX IF NOT EXISTS repository_dispatch_idx ON repository_runs (available_at)
    WHERE status = 'queued' AND published_at IS NULL;
CREATE INDEX IF NOT EXISTS repository_history_idx ON repository_runs (repository, created_at DESC);

CREATE TABLE IF NOT EXISTS repository_raw_pages (
    run_id UUID NOT NULL REFERENCES repository_runs(id) ON DELETE CASCADE,
    endpoint TEXT NOT NULL,
    fetched_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    payload JSONB NOT NULL,
    PRIMARY KEY (run_id, endpoint)
);

CREATE TABLE IF NOT EXISTS repository_artifacts (
    run_id UUID NOT NULL REFERENCES repository_runs(id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK (kind IN ('readme','issue','pull_request','comment','review_comment','review','commit','release','label')),
    source_id TEXT NOT NULL CHECK (source_id <> ''),
    number BIGINT,
    title TEXT NOT NULL,
    body TEXT NOT NULL,
    url TEXT NOT NULL,
    state TEXT NOT NULL,
    author TEXT NOT NULL,
    assigned BOOLEAN NOT NULL,
    labels TEXT[] NOT NULL,
    created_at TIMESTAMPTZ,
    updated_at TIMESTAMPTZ,
    closed_at TIMESTAMPTZ,
    merged_at TIMESTAMPTZ,
    first_review_at TIMESTAMPTZ,
    source_endpoint TEXT NOT NULL,
    detail_endpoint TEXT,
    PRIMARY KEY (run_id, kind, source_id),
    FOREIGN KEY (run_id, source_endpoint) REFERENCES repository_raw_pages(run_id, endpoint),
    FOREIGN KEY (run_id, detail_endpoint) REFERENCES repository_raw_pages(run_id, endpoint)
);

CREATE TABLE IF NOT EXISTS repository_changed_files (
    run_id UUID NOT NULL,
    kind TEXT NOT NULL CHECK (kind IN ('pull_request', 'commit')),
    source_id TEXT NOT NULL,
    path TEXT NOT NULL CHECK (path <> ''),
    additions INTEGER NOT NULL CHECK (additions >= 0),
    deletions INTEGER NOT NULL CHECK (deletions >= 0),
    source_endpoint TEXT NOT NULL,
    PRIMARY KEY (run_id, kind, source_id, path),
    FOREIGN KEY (run_id, kind, source_id) REFERENCES repository_artifacts(run_id, kind, source_id) ON DELETE CASCADE,
    FOREIGN KEY (run_id, source_endpoint) REFERENCES repository_raw_pages(run_id, endpoint)
);

CREATE OR REPLACE VIEW repository_activity_daily AS
SELECT a.run_id, r.repository, (a.created_at AT TIME ZONE 'UTC')::date AS activity_date,
       a.kind, count(*) AS records
FROM repository_artifacts a JOIN repository_runs r ON r.id = a.run_id
WHERE a.created_at IS NOT NULL AND a.kind IN ('issue', 'pull_request', 'commit', 'release')
GROUP BY a.run_id, r.repository, activity_date, a.kind;

CREATE OR REPLACE VIEW repository_file_hotspots AS
SELECT f.run_id, r.repository, f.kind, f.path, count(*) AS changes,
       sum(f.additions) AS additions, sum(f.deletions) AS deletions
FROM repository_changed_files f JOIN repository_runs r ON r.id = f.run_id
GROUP BY f.run_id, r.repository, f.kind, f.path;
