package repository

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Store struct{ DB *pgxpool.Pool }

const runFields = `id::text, repository, mode, revision, base_revision, max_pages, status, attempts, created_at, started_at,
    CASE WHEN status = 'queued' AND attempts > 0 THEN available_at END,
    loaded_at, finished_at, metadata, coverage, report, error`

func scanRun(row pgx.Row) (Run, error) {
	var run Run
	err := row.Scan(&run.ID, &run.Repository, &run.Mode, &run.Revision, &run.BaseRevision, &run.MaxPages, &run.Status, &run.Attempts,
		&run.CreatedAt, &run.StartedAt, &run.RetryAt, &run.LoadedAt, &run.FinishedAt, &run.Metadata,
		&run.Coverage, &run.Report, &run.Error)
	return run, err
}

func (s Store) Submit(ctx context.Context, repo string, pages int) (Run, error) {
	return scanRun(s.DB.QueryRow(ctx, `INSERT INTO repository_runs (id, repository, max_pages)
		VALUES ($1, $2, $3) RETURNING `+runFields, NewID(), repo, pages))
}

var errRemoving = errors.New("repo removal is still in progress")

func codeLock(repo string) string { return "code:" + repo }

func (s Store) SubmitCode(ctx context.Context, repo, revision, base string) (Run, error) {
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return Run{}, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, codeLock(repo)); err != nil {
		return Run{}, err
	}
	var removing bool
	err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM repository_runs
		WHERE repository=$1 AND mode='code' AND status='removing')`, repo).Scan(&removing)
	if err != nil {
		return Run{}, err
	}
	if removing {
		return Run{}, errRemoving
	}
	run, err := scanRun(tx.QueryRow(ctx, `INSERT INTO repository_runs (id, repository, max_pages, mode, revision, base_revision)
		VALUES ($1, $2, 1, 'code', $3, $4) RETURNING `+runFields, NewID(), repo, revision, base))
	if err != nil {
		return Run{}, err
	}
	return run, tx.Commit(ctx)
}

func previousCodeCommit(ctx context.Context, conn *pgxpool.Conn, run Run) (string, error) {
	var commit string
	err := conn.QueryRow(ctx, `SELECT report->>'commit' FROM repository_runs
		WHERE repository=$1 AND id<>$2 AND mode='code' AND status='completed' AND report->>'commit' IS NOT NULL
		ORDER BY finished_at DESC, id DESC LIMIT 1`, run.Repository, run.ID).Scan(&commit)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return commit, err
}

func (s Store) Get(ctx context.Context, id string) (Run, error) {
	return scanRun(s.DB.QueryRow(ctx, `SELECT `+runFields+` FROM repository_runs WHERE id=$1`, id))
}

type job struct {
	ID      string `json:"id"`
	Attempt int    `json:"attempt"`
}

// Dispatch publishes the queued row under a lock. A confirm followed by a lost
// database commit can publish twice, so consumers also validate the attempt.
func (s Store) Dispatch(ctx context.Context, publish func(context.Context, job) error) (bool, error) {
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	var msg job
	err = tx.QueryRow(ctx, `SELECT id::text, attempts + 1 FROM repository_runs
		WHERE status='queued' AND published_at IS NULL AND available_at <= now()
		ORDER BY available_at, id FOR UPDATE SKIP LOCKED LIMIT 1`).Scan(&msg.ID, &msg.Attempt)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := publish(ctx, msg); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE repository_runs SET published_at=now() WHERE id=$1`, msg.ID); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}

func (s Store) lock(ctx context.Context, id string) (*pgxpool.Conn, error) {
	conn, err := s.DB.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	_, err = conn.Exec(ctx, `SELECT pg_advisory_lock(hashtextextended($1, 0))`, id)
	if err != nil {
		closeConnection(conn)
		return nil, err
	}
	return conn, nil
}

func closeConnection(conn *pgxpool.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = conn.Hijack().Close(ctx)
}

func unlock(conn *pgxpool.Conn, id string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var released bool
	err := conn.QueryRow(ctx, `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, id).Scan(&released)
	if err != nil || !released {
		closeConnection(conn)
		return
	}
	conn.Release()
}

func claim(ctx context.Context, conn *pgxpool.Conn, msg job) (Run, error) {
	return scanRun(conn.QueryRow(ctx, `UPDATE repository_runs
		SET status='running', attempts=$2, started_at=coalesce(started_at, now()), error=NULL
		WHERE id=$1 AND ((status='queued' AND attempts=$2-1) OR (status='running' AND attempts=$2))
		RETURNING `+runFields, msg.ID, msg.Attempt))
}

func resetRaw(ctx context.Context, conn *pgxpool.Conn, id string) error {
	_, err := conn.Exec(ctx, `DELETE FROM repository_raw_pages WHERE run_id=$1`, id)
	return err
}

func saveRaw(ctx context.Context, conn *pgxpool.Conn, id, endpoint string, body []byte) error {
	_, err := conn.Exec(ctx, `INSERT INTO repository_raw_pages (run_id, endpoint, payload)
		VALUES ($1,$2,$3) ON CONFLICT (run_id, endpoint)
		DO UPDATE SET payload=excluded.payload, fetched_at=now()`, id, endpoint, body)
	return err
}

func load(ctx context.Context, conn *pgxpool.Conn, id string, data extracted) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var batch pgx.Batch
	for _, a := range data.Artifacts {
		batch.Queue(`INSERT INTO repository_artifacts
			(run_id, kind, source_id, number, title, body, url, state, author, assigned, labels, created_at,
			 updated_at, closed_at, merged_at, first_review_at, source_endpoint, detail_endpoint)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18)`,
			id, a.Kind, a.ID, a.Number, a.Title, a.Body, a.URL, a.State, a.Author, a.Assigned,
			a.Labels, a.CreatedAt, a.UpdatedAt, a.ClosedAt, a.MergedAt, a.ReviewAt, a.Endpoint, a.DetailEndpoint)
		for _, file := range a.Files {
			batch.Queue(`INSERT INTO repository_changed_files
				(run_id,kind,source_id,path,additions,deletions,source_endpoint) VALUES ($1,$2,$3,$4,$5,$6,$7)
				ON CONFLICT (run_id,kind,source_id,path) DO NOTHING`,
				id, a.Kind, a.ID, file.Path, file.Additions, file.Deletions, file.Endpoint)
		}
	}
	if err := tx.SendBatch(ctx, &batch).Close(); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE repository_runs SET metadata=$2, coverage=$3, loaded_at=now()
		WHERE id=$1`, id, data.Metadata, data.Coverage); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func retryRun(ctx context.Context, conn *pgxpool.Conn, id, description string, delay time.Duration) error {
	_, err := conn.Exec(ctx, `UPDATE repository_runs SET status='queued', error=$2, published_at=NULL,
		available_at=now()+make_interval(secs => $3) WHERE id=$1`, id, description, delay.Seconds())
	return err
}

func finishRun(ctx context.Context, conn *pgxpool.Conn, id, status string, report []byte, description *string) error {
	_, err := conn.Exec(ctx, `UPDATE repository_runs SET status=$2, report=$3, error=$4, finished_at=now(),
		loaded_at=CASE WHEN mode='code' AND $2='completed' THEN now() ELSE loaded_at END
		WHERE id=$1`, id, status, report, description)
	return err
}
