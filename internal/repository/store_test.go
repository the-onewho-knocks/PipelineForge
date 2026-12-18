package repository

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestRepositoryWarehouse(t *testing.T) {
	dsn := os.Getenv("PIPELINEFORGE_TEST_DSN")
	if dsn == "" {
		t.Skip("set PIPELINEFORGE_TEST_DSN to test against PostgreSQL")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(context.Background())
	schema := pgx.Identifier{"test_" + NewID()}.Sanitize()
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	defer admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, name := range []string{"002_repository_etl.sql", "003_repository_code.sql", "004_repository_comparisons.sql"} {
		migration, err := os.ReadFile("../../migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(ctx, string(migration)); err != nil {
			t.Fatal(err)
		}
	}
	store := Store{DB: db}
	run, err := store.Submit(ctx, "owner/repository", 1)
	if err != nil {
		t.Fatal(err)
	}
	tentative := errors.New("broker publish failed")
	if _, err := store.Dispatch(ctx, func(context.Context, job) error { return tentative }); !errors.Is(err, tentative) {
		t.Fatalf("failed publish: %v", err)
	}
	first := dispatchTestJob(t, ctx, store)
	if first.ID != run.ID || first.Attempt != 1 {
		t.Fatalf("unexpected first dispatch: %+v", first)
	}
	conn, err := store.lock(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock(conn, run.ID)
	if _, err := claim(ctx, conn, first); err != nil {
		t.Fatal(err)
	}
	endpoint := "/repos/owner/repository/commits?page=1"
	if err := saveRaw(ctx, conn, run.ID, endpoint, []byte(`[{"sha":"a1"}]`)); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	snapshot := extracted{
		Metadata: []byte(`{"id":1}`),
		Coverage: Coverage{Counts: map[string]int{"commit": 1}},
		Artifacts: []Artifact{{
			Kind: "commit", ID: "a1", Endpoint: endpoint, Title: "Add file", Labels: []string{},
			CreatedAt: &now, Files: []ChangedFile{{Path: "a.go", Additions: 3, Endpoint: endpoint}},
		}},
	}
	if err := load(ctx, conn, run.ID, snapshot); err != nil {
		t.Fatal(err)
	}
	if err := retryRun(ctx, conn, run.ID, "analysis failed", 0); err != nil {
		t.Fatal(err)
	}
	queued, err := store.Get(ctx, run.ID)
	if err != nil || queued.RetryAt == nil {
		t.Fatalf("scheduled retry time missing: %+v, %v", queued, err)
	}
	second := dispatchTestJob(t, ctx, store)
	if second.ID != run.ID || second.Attempt != 2 {
		t.Fatalf("unexpected retry dispatch: %+v", second)
	}
	if _, err := claim(ctx, conn, first); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("stale delivery claimed: %v", err)
	}
	retry, err := claim(ctx, conn, second)
	if err != nil || retry.LoadedAt == nil {
		t.Fatalf("retry did not retain the loaded snapshot: %+v, %v", retry, err)
	}
	if err := finishRun(ctx, conn, run.ID, "completed", []byte(`{"version":1}`), nil); err != nil {
		t.Fatal(err)
	}
	result, err := store.Get(ctx, run.ID)
	if err != nil || result.Status != "completed" || result.Report == nil || result.Attempts != 2 || result.RetryAt != nil {
		t.Fatalf("unexpected completed run: %+v, %v", result, err)
	}
	var activity, additions int
	err = db.QueryRow(ctx, `SELECT d.records, f.additions FROM repository_activity_daily d
		JOIN repository_file_hotspots f USING (run_id, kind) WHERE d.run_id=$1`, run.ID).Scan(&activity, &additions)
	if err != nil || activity != 1 || additions != 3 {
		t.Fatalf("unexpected marts: activity=%d additions=%d err=%v", activity, additions, err)
	}
}

func dispatchTestJob(t *testing.T, ctx context.Context, store Store) job {
	t.Helper()
	var received job
	sent, err := store.Dispatch(ctx, func(_ context.Context, msg job) error { received = msg; return nil })
	if err != nil || !sent {
		t.Fatalf("dispatch: sent=%v err=%v", sent, err)
	}
	return received
}
