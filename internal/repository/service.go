package repository

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"pipelineforge/internal/queue"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	runsFinished = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "pipelineforge_repository_runs_total", Help: "Repository analysis runs reaching a terminal state.",
	}, []string{"status"})
	stageSeconds = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name: "pipelineforge_repository_stage_seconds", Help: "Repository ETL stage duration.",
		Buckets: []float64{.1, .5, 1, 5, 15, 30, 60, 120, 300, 900},
	}, []string{"stage"})
)

const maxAttempts = 3

type AgentClient struct {
	URL    string
	Client *http.Client
}

type rejectedRevision struct{ message string }

func (e *rejectedRevision) Error() string { return e.message }

func (a AgentClient) Call(ctx context.Context, path string, payload any) (json.RawMessage, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(a.URL, "/")+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnprocessableEntity && path == "/code/index" {
		var response struct{ Detail string }
		if json.NewDecoder(io.LimitReader(resp.Body, 1024)).Decode(&response) == nil && response.Detail != "" {
			return nil, &rejectedRevision{response.Detail}
		}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("agent service returned HTTP %d", resp.StatusCode)
	}
	const maxResponse = 4 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxResponse || !json.Valid(data) {
		return nil, errors.New("invalid response from agent service")
	}
	return data, nil
}

type Worker struct {
	Store  Store
	GitHub *GitHub
	Agent  AgentClient
}

func (w Worker) Run(ctx context.Context, brokerURL, queueName string) {
	for ctx.Err() == nil {
		if err := w.consume(ctx, brokerURL, queueName); err != nil && ctx.Err() == nil {
			log.Printf("repository consumer: %v", err)
		}
		wait(ctx, 2*time.Second)
	}
}

func (w Worker) consume(ctx context.Context, brokerURL, queueName string) error {
	broker, err := queue.NewRabbitMQ(brokerURL, queueName)
	if err != nil {
		return err
	}
	defer broker.Close()
	if err := broker.Channel.Qos(1, 0, false); err != nil {
		return err
	}
	deliveries, err := broker.Channel.ConsumeWithContext(ctx, broker.Queue.Name, "", false, false, false, false, nil)
	if err != nil {
		return err
	}
	for delivery := range deliveries {
		var msg job
		if json.Unmarshal(delivery.Body, &msg) != nil || !runPattern.MatchString(msg.ID) ||
			msg.Attempt < 1 || msg.Attempt > maxAttempts {
			if err := delivery.Reject(false); err != nil {
				return err
			}
			continue
		}
		if err := w.process(ctx, msg); err != nil {
			// Closing the channel requeues the unacknowledged delivery.
			return err
		}
		if err := delivery.Ack(false); err != nil {
			return err
		}
	}
	return errors.New("RabbitMQ deliveries closed")
}

func (w Worker) process(ctx context.Context, msg job) error {
	setup, stopSetup := context.WithTimeout(ctx, 30*time.Second)
	defer stopSetup()
	pending, err := w.Store.Get(setup, msg.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	lockKey := msg.ID
	if pending.Mode == "code" {
		lockKey = codeLock(pending.Repository)
	}
	conn, err := w.Store.lock(setup, lockKey)
	if err != nil {
		return err
	}
	defer unlock(conn, lockKey)
	run, err := claim(setup, conn, msg)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	stopSetup()

	execution, stopExecution := context.WithTimeout(ctx, 25*time.Minute)
	defer stopExecution()
	report, stage, runErr := w.execute(execution, conn, run)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	update, stopUpdate := context.WithTimeout(ctx, 10*time.Second)
	defer stopUpdate()
	if runErr == nil {
		if err := finishRun(update, conn, run.ID, "completed", report, nil); err != nil {
			return err
		}
		runsFinished.WithLabelValues("completed").Inc()
		timeToReady.WithLabelValues(run.Mode).Observe(time.Since(run.CreatedAt).Seconds())
		return nil
	}
	log.Printf("repository run %s attempt %d %s: %v", run.ID, run.Attempts, stage, runErr)
	message := stage + " failed"
	delay := time.Duration(run.Attempts) * 15 * time.Second
	retryable := true
	var revisionErr *rejectedRevision
	if errors.As(runErr, &revisionErr) {
		message, retryable = revisionErr.Error(), false
	}
	var githubErr *GitHubError
	if errors.As(runErr, &githubErr) {
		message += ". " + githubErr.Error()
		if githubErr.RateLimited {
			message = githubErr.Error()
		}
		delay = max(delay, githubErr.RetryAfter)
		retryable = githubErr.Retryable
	}
	if retryable && run.Attempts < maxAttempts {
		if err := retryRun(update, conn, run.ID, message, delay); err != nil {
			return err
		}
		retriesScheduled.WithLabelValues(run.Mode, stage).Inc()
		return nil
	}
	if err := finishRun(update, conn, run.ID, "failed", nil, &message); err != nil {
		return err
	}
	runsFinished.WithLabelValues("failed").Inc()
	return nil
}

func (w Worker) execute(ctx context.Context, conn *pgxpool.Conn, run Run) (json.RawMessage, string, error) {
	if run.Mode == "code" {
		start := time.Now()
		base := run.BaseRevision
		if base == "" {
			var err error
			base, err = previousCodeCommit(ctx, conn, run)
			if err != nil {
				return nil, "code baseline lookup", err
			}
		}
		request := map[string]string{
			"repository": run.Repository, "revision": run.Revision, "base_revision": base,
		}
		report, err := w.Agent.Call(ctx, "/code/index", request)
		stageSeconds.WithLabelValues("code_index").Observe(time.Since(start).Seconds())
		return report, "code indexing", err
	}
	if run.LoadedAt == nil {
		if err := resetRaw(ctx, conn, run.ID); err != nil {
			return nil, "extract", err
		}
		start := time.Now()
		data, err := w.GitHub.Collect(ctx, run, func(ctx context.Context, endpoint string, body []byte) error {
			return saveRaw(ctx, conn, run.ID, endpoint, body)
		})
		stageSeconds.WithLabelValues("extract").Observe(time.Since(start).Seconds())
		if err != nil {
			return nil, "extract", err
		}
		start = time.Now()
		err = load(ctx, conn, run.ID, data)
		stageSeconds.WithLabelValues("load").Observe(time.Since(start).Seconds())
		if err != nil {
			return nil, "load", err
		}
	}
	start := time.Now()
	report, err := w.Agent.Call(ctx, "/analyze", map[string]string{"run_id": run.ID})
	stageSeconds.WithLabelValues("analyze").Observe(time.Since(start).Seconds())
	return report, "analyze", err
}

func (s Store) API(agent AgentClient) *http.ServeMux {
	mux := http.NewServeMux()
	mountWorkspace(mux)
	mux.HandleFunc("POST /v1/runs", func(w http.ResponseWriter, r *http.Request) {
		input := struct {
			RepositoryURL string `json:"repository_url"`
			MaxPages      *int   `json:"max_pages"`
			Mode          string `json:"mode"`
			Revision      string `json:"revision"`
			BaseRevision  string `json:"base_revision"`
		}{}
		if err := readJSON(w, r, &input); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		repo, err := ParseURL(input.RepositoryURL)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		pages := 1
		if input.MaxPages != nil {
			pages = *input.MaxPages
		}
		if pages < 1 || pages > 5 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "max_pages must be between 1 and 5"})
			return
		}
		var run Run
		switch input.Mode {
		case "code":
			if !validRevision(input.Revision) || !validRevision(input.BaseRevision) {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Use a full commit SHA or a Git tag for each revision."})
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
			defer cancel()
			run, err = s.SubmitCode(ctx, repo, input.Revision, input.BaseRevision)
		case "", "activity":
			if input.Revision != "" || input.BaseRevision != "" {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Revision comparisons require code search."})
				return
			}
			run, err = s.Submit(r.Context(), repo, pages)
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "mode must be code or activity"})
			return
		}
		if errors.Is(err, errRemoving) || errors.Is(err, context.DeadlineExceeded) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "This repository is busy. Try again when its current operation finishes."})
			return
		}
		if err != nil {
			log.Printf("submit repository run: %v", err)
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "could not queue run"})
			return
		}
		w.Header().Set("Location", "/v1/runs/"+run.ID)
		writeJSON(w, http.StatusAccepted, run)
	})
	mux.HandleFunc("GET /v1/runs/{id}", func(w http.ResponseWriter, r *http.Request) {
		if run, ok := s.findRun(w, r); ok {
			writeJSON(w, http.StatusOK, run)
		}
	})
	mux.HandleFunc("DELETE /v1/runs/{id}/repository", func(w http.ResponseWriter, r *http.Request) {
		s.removeCodeRepository(w, r, agent)
	})
	mux.HandleFunc("POST /v1/runs/{id}/query", func(w http.ResponseWriter, r *http.Request) {
		run, ok := s.findRun(w, r)
		if !ok {
			return
		}
		if run.Status != "completed" {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "query requires a completed run"})
			return
		}
		var input struct {
			Question string `json:"question"`
		}
		err := readJSON(w, r, &input)
		question := strings.TrimSpace(input.Question)
		if err != nil || question == "" || len(question) > 2000 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "provide a question of 1 to 2000 bytes"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
		defer cancel()
		path := "/query"
		if run.Mode == "code" {
			path = "/code/query"
		}
		answer, err := agent.Call(ctx, path, map[string]string{"run_id": run.ID, "question": question})
		if err != nil {
			log.Printf("query repository run %s: %v", run.ID, err)
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": "repository query failed"})
			return
		}
		writeJSON(w, http.StatusOK, answer)
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := s.DB.Ping(ctx); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "database_unavailable"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	return mux
}

func (s Store) findRun(w http.ResponseWriter, r *http.Request) (Run, bool) {
	id := r.PathValue("id")
	if !runPattern.MatchString(id) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "run not found"})
		return Run{}, false
	}
	run, err := s.Get(r.Context(), id)
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "run not found"})
		return Run{}, false
	}
	if err != nil {
		log.Printf("get repository run: %v", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "could not read run"})
		return Run{}, false
	}
	return run, true
}

func readJSON(w http.ResponseWriter, r *http.Request, target any) error {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return errors.New("invalid JSON request")
	}
	if decoder.Decode(new(any)) != io.EOF {
		return errors.New("request must contain one JSON object")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		log.Printf("write repository response: %v", err)
	}
}
