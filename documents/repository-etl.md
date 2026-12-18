# Repository intelligence ETL walkthrough

```mermaid
flowchart LR
    U[Repository URL] --> A[Go API]
    A --> O[(PostgreSQL run and outbox)]
    O --> R[RabbitMQ]
    R --> W[Go ETL worker]
    G[GitHub REST API] --> W
    W --> P[(PostgreSQL raw pages and curated tables)]
    P --> L[LangGraph analytics and indexing]
    L --> Q[(Qdrant)]
    L --> F[(PostgreSQL insight report)]
    Q --> K[Repository Q&A]
    F --> A
    A --> K
```

## Run and verify

Start the stack with `docker compose up --build -d` from the repository root. For a full smoke test from submission through retrieval, run the following with Python 3.12 or newer. A GitHub token is recommended. The first analysis downloads the FastEmbed model and subsequent runs reuse the Compose model cache.

```sh
python scripts/repository_smoke.py
```

The [browser workspace](http://127.0.0.1:8080/) uses the same API. A run’s address includes its ID so you can reopen its report. After a run completes, use **View JSON** to inspect the full report or **Ask repository** to search its indexed sources.

The Compose API and dashboards bind to loopback. The API has no authentication and the bundled credentials are for local development. For troubleshooting, use `docker compose ps -a` and `docker compose logs migrate api worker agents`.

With PostgreSQL, RabbitMQ, Qdrant, Redis Search, and Git available separately, apply the SQL migrations in order. Configure `POSTGRES_DSN`, `RABBITMQ_URL`, `AGENT_URL`, `QDRANT_URL`, `REDIS_URL`, and `REPOSITORY_CLONE_DIR` as needed. Install Python dependencies with `python -m pip install -r agents/requirements.txt` and start the agent with `python -m uvicorn agents.app:app`. Start `go run ./cmd/repository` in two processes with `REPOSITORY_ROLE=api` and `REPOSITORY_ROLE=worker`.

| Endpoint | Contract |
| --- | --- |
| `POST /v1/runs` | Accepts `repository_url`, `mode` (`activity` by default or `code`), and optional activity `max_pages` (1–5, default 1). Code runs accept `revision` and `base_revision` as full SHAs or tags. Returns HTTP 202 with the run ID and a status URL in the Location header. |
| `GET /v1/runs/{id}` | Returns queue state, attempts, timestamps, metadata, sampling coverage, and the report or error when finished. |
| `POST /v1/runs/{id}/query` | Accepts `question`. Requires a completed run. Returns matching GitHub links and excerpts, and a cited answer when generation is configured and the evidence supports one. |
| `DELETE /v1/runs/{id}/repository` | Accepts a code run ID. Removes the repository's local clone, Redis index and embeddings, and all code runs for that repository. The GitHub remote and activity runs are unaffected. |
| `GET /healthz` | Checks the Go API's PostgreSQL connection. |

The index uses local FastEmbed embeddings. Without an OpenAI key, queries return ranked excerpts with `mode: retrieval`. With a configured key, the question and up to six excerpts are sent to the OpenAI Responses API for synthesis. Queries with insufficient evidence can return `mode: insufficient_evidence`. [OpenAI Responses API](https://platform.openai.com/docs/api-reference/responses/create)

## Code search

Code runs use Git transport to fetch the remote default branch into a bare clone. The worker reads committed Git blobs and links each returned excerpt to an immutable GitHub URL with its commit and line range. Code search uses Redis vector similarity and lexical matching within the selected snapshot. Repeated runs reuse a snapshot for the same commit and reuse existing embeddings for unchanged chunks across commits. GitHub activity, reviews, and GitHub-hosted release notes come from the activity pipeline. [Git clone](https://git-scm.com/docs/git-clone) · [Redis vector search](https://redis.io/docs/latest/develop/ai/search-and-query/vectors/)

Redis Search is the default. Hosts with Redis 8 Vector Sets can set `REDIS_CODE_BACKEND=vector-set` to use native vector similarity when the query engine is unavailable. [Redis Vector Sets](https://redis.io/docs/latest/commands/vsim/)

Each snapshot can index up to 1,500 UTF-8 text files and 20,000 chunks. Files larger than 256 KiB, symbolic links, submodules, common dependency directories, and binary data are skipped. Very long lines are shortened while keeping their source line numbers. The report records these limits and the observed coverage. Existing commit snapshots remain searchable until the local repo is removed.

## Portfolio walkthrough

1. Submit [Grid Wars](https://github.com/the-onewho-knocks/grid-wars) in **Code search** with target commit `c570818fe060fe71d4872f8ff32cc39f2f48d10c`. Let this run finish so Redis has its embeddings.
2. Submit it again with base `c570818fe060fe71d4872f8ff32cc39f2f48d10c` and target `cf1e224e8abf8ad67e683421288e5bffd2ebaa6f`. The comparison tab links changed files to their source lines and lists detected declarations, changes to test files, related tests by filename, and release review flags. The overview reports new and reused embeddings. Leave the base blank to compare against the latest completed code run for the repository.
3. Ask “Where does GridWars.jsx call handleRegister when Enter is pressed?” from the target run. Citations are scoped to that commit. Deleted files can appear in the change report through base-commit links, while searches against the target use only the target snapshot.
4. Run the retrieval evaluation against the target run. It reports Hit@K and mean reciprocal rank against four hand-checked source locations for the pinned commit. The JSON includes misses and the model used, so results can be compared across retrieval settings.

```sh
python scripts/evaluate_retrieval.py --run YOUR_TARGET_RUN_ID --cases tests/fixtures/grid_wars_retrieval.json --k 5
```

Use [Grafana](http://127.0.0.1:3000/d/pipelineforge-repository) to show active jobs in the PostgreSQL run ledger, scheduled retries, submission-to-searchable latency, generated and reused code embeddings, and Redis memory. The Redis integration test simulates a failure after a batch write and checks that retrying the index doesn't duplicate stored chunks.

For release comparisons, enter Git tags in the same controls. Release flags are based on changed files and are review cues. The report uses Git transport and doesn't execute repository code or tests.

## Explore the warehouse

Connect with `docker compose exec postgres psql -U pipelineforge -d pipelineforge`. In psql, assign a completed run ID before executing the examples.

```sql
\set run_id 'PASTE-RUN-UUID-HERE'

-- Audit the row counts and GitHub sampling coverage for the run.
SELECT id, repository, loaded_at, coverage
FROM repository_runs WHERE id = :'run_id';

-- Trace normalized issues to the exact GitHub REST response that supplied them.
SELECT a.number, a.title, a.labels, a.assigned, p.endpoint, p.fetched_at
FROM repository_artifacts a
JOIN repository_raw_pages p ON (a.run_id, a.source_endpoint) = (p.run_id, p.endpoint)
WHERE a.run_id = :'run_id' AND a.kind = 'issue'
ORDER BY a.updated_at DESC NULLS LAST;

-- Plot activity by day and compare ETL runs without mixing snapshots.
SELECT activity_date, kind, records FROM repository_activity_daily
WHERE run_id = :'run_id'
ORDER BY activity_date, kind;

-- Find paths changed most frequently in merged PRs.
SELECT path, changes, additions, deletions FROM repository_file_hotspots
WHERE run_id = :'run_id' AND kind = 'pull_request'
ORDER BY changes DESC, path
LIMIT 10;

-- Compare coverage, issue resolution and merge outcomes between repeated snapshots.
SELECT created_at, loaded_at, coverage->'truncated_endpoints' AS truncated,
       report #>> '{health,sampled_issue_resolution_rate}' AS issue_resolution,
       report #>> '{health,sampled_decided_pr_merge_rate}' AS pr_merge
FROM repository_runs
WHERE repository = 'pallets/click' AND status = 'completed'
ORDER BY created_at DESC;
```

`repository_runs` is the snapshot manifest and dispatch outbox. `repository_raw_pages` stores one JSON payload per successful endpoint and page. `repository_artifacts` stores normalized records using GitHub IDs and links to their list and detail responses. `repository_changed_files` stores a row per file per sampled commit or merged PR and links to the response that listed the file. Run IDs scope the SQL joins and Qdrant queries.

## Interpret a report

- **Sampling.** Each run collects up to 30 issues or comments per page and up to 10 PRs, commits, releases, or labels per page. Nested review and file pages request up to 100 records each. GitHub's issues endpoint also returns PRs, which the transform filters out. The report uses a bounded snapshot of public repository activity and can miss historical records or older open issues. Inspect `coverage.truncated_endpoints`, `coverage.optional_missing`, and `coverage.artifact_counts` alongside the report. [GitHub REST pagination](https://docs.github.com/en/rest/using-the-rest-api/using-pagination-in-the-rest-api)
- **Issue and contribution intelligence.** Issue labels and title signals drive categories, difficulty, and inferred skills. Open issues with 90 days of inactivity are stale. Recommendations rank sampled unassigned issues and omit common blocked or rejected labels. Treat effort estimates as starting points for triage.
- **Pull requests.** Merge and review latencies are medians for sampled merged PRs with usable timestamps. First review refers to a submitted review from someone other than the PR author, before or at merge. Labels, title prefixes, and changed paths summarize accepted changes. [GitHub pull request reviews](https://docs.github.com/en/rest/pulls/reviews?apiVersion=2022-11-28)
- **Health and trends.** Issue resolution is closed issues divided by sampled issues. PR merge rate is merged PRs divided by sampled PRs that reached a decision. Commit velocity is sampled commits over the last 30 days. The health score averages available components, with up to 12 commits per 30 days used as the activity scale. The change agent compares adjacent 28-day commit windows when the sample reaches both windows. SQL daily activity uses UTC calendar days.
- **Knowledge.** README, issues, PRs, comments, reviews, commit messages, and releases become overlapping document chunks. Up to 64,000 body characters per record are indexed. Every retrieved excerpt links to its GitHub source. [Qdrant query API](https://api.qdrant.tech/api-reference/search/query-points)

## Operate the ETL

The dispatcher confirms persistent RabbitMQ messages before marking their outbox rows published. Workers serialize deliveries for the same run and acknowledge only after committing a successful report, a scheduled retry, or a permanent failure. Temporary failures get up to three scheduled attempts. GitHub rate-limit responses can delay the next attempt. The raw stage is recollected after an incomplete extract, while a committed structured load is reused for analysis retries. The Qdrant point IDs are deterministic within a run, so repeating indexing overwrites the same chunks. Submitting the same URL again creates a new snapshot for comparison. [Qdrant upsert API](https://api.qdrant.tech/api-reference/points/upsert-points)

Prometheus and Grafana expose terminal run counts, indexes written by artifact kind, embedding counts, stage and agent latency, agent outcomes, and retrieval latency. Counters reflect work performed across attempts. Use PostgreSQL to obtain durable run and record totals across service restarts. The two SQL marts give you direct inputs for an ETL portfolio demonstration alongside the report API.
