# PipelineForge – GitHub Repository Intelligence ETL

PipelineForge turns a public GitHub repository URL into a versioned analytics snapshot, a contribution report, and a searchable knowledge index. The original GitHub Trending pipeline is also available below.

| Stage | Implementation |
| --- | --- |
| Extract | Go collects GitHub metadata, README, issues, PRs, comments, reviews, default-branch commits, releases, and labels. Every successful API page is recorded in PostgreSQL. |
| Transform and load | A RabbitMQ worker normalizes GitHub records into PostgreSQL tables for artifacts and changed files. SQL views expose daily activity and file hotspots. |
| Analyze and index | LangGraph coordinates issue, PR, health, change-pattern, knowledge, and contribution workflows. Local BGE embeddings are loaded into Qdrant. |
| Serve | The Go API returns status, coverage, the insight report, and relevant GitHub sources for natural-language questions. An optional OpenAI model writes cited answers from those sources. |

## Run the repository ETL

Use Docker with Compose v2. Set `GITHUB_TOKEN` in your shell or `.env` to increase your GitHub API allowance. Set `OPENAI_API_KEY` for generated answers. The first analysis downloads the local embedding model and caches it in a Compose volume.

```sh
docker compose up --build -d
```

Open the [PipelineForge workspace](http://127.0.0.1:8080/), enter a public GitHub repository URL, and select **Start analysis**. **Code search** clones the default branch with Git and indexes text files in Redis. Its search results cite a file and line range at the indexed commit. **GitHub activity** collects the issue and pull request data behind the contribution reports.

### Code search without GitHub API requests

Keep **Code search** selected, submit a URL such as `https://github.com/the-onewho-knocks/grid-wars`, and use **Ask repository** once the run completes. The first run creates a shallow local clone. Later runs fetch the latest commit and reuse the existing snapshot or unchanged chunk embeddings. **Remove repo** removes the local clone, Redis data, and code analysis history for that repository. The activity ETL has its own runs and storage.

For API callers, use `"mode": "code"` in the run request. The API defaults to activity mode for existing clients.

### Portfolio demo

Use **Compare commits or tags** to index two Git revisions and open **Changes & release**. The report shows file and line changes, detected declarations, related tests, review flags, and how many embeddings were reused. **Ask repository** stays scoped to the target commit.

The [portfolio walkthrough](documents/repository-etl.md#portfolio-walkthrough) includes a reproducible Grid Wars comparison, a citation-quality check, and the Grafana panels to show alongside it.

In PowerShell, submit a repository and check the returned run ID.

```powershell
$api = 'http://127.0.0.1:8080'
$run = Invoke-RestMethod -Method Post -Uri "$api/v1/runs" -ContentType 'application/json' `
  -Body (@{ repository_url = 'https://github.com/pallets/click'; max_pages = 1 } | ConvertTo-Json)
$run.id
Invoke-RestMethod "$api/v1/runs/$($run.id)" | ConvertTo-Json -Depth 12
```

Once the status is `completed`, ask a question about that snapshot.

```powershell
Invoke-RestMethod -Method Post -Uri "$api/v1/runs/$($run.id)/query" -ContentType 'application/json' `
  -Body (@{ question = 'What discussions mention shell completion and how does it work?' } | ConvertTo-Json) |
  ConvertTo-Json -Depth 8
```

Open the [Grafana ETL dashboard](http://127.0.0.1:3000/d/pipelineforge-repository) with Grafana’s initial `admin` / `admin` login. The [ETL walkthrough](documents/repository-etl.md) covers the API contract, SQL examples, retries, sampling, metrics, and a reproducible smoke test.

## Original GitHub Trending pipeline

This repository hosts PipelineForge, a production-grade data ingestion and observability backend built using Go.
The system continuously scrapes GitHub Trending repositories, processes them asynchronously using RabbitMQ, persists structured data into PostgreSQL, and exposes real-time metrics, logs, and alerts via Prometheus and Grafana.

The project demonstrates how real-world data pipelines are built, monitored, and operated in production environments.

## The Project Demonstrates
1) Clean modular Go architecture
2) Decoupled producer–consumer pipeline using RabbitMQ
3) Asynchronous job processing with backpressure handling
4) PostgreSQL persistence for processed records
5) First-class observability with metrics, logs, and alerts
6) Custom Prometheus metrics instrumentation
7) Grafana dashboards for real-time visibility
8) Alerting rules for abnormal system behavior
9) Context-aware concurrency using goroutines
10) Production-focused backend and SRE practices

# Table of Contents
- [Architecture Diagram](#Architecture-Diagram)
- [Core Design Principles](#core-design-principles)
- [Technology Stack](#technology-stack)
- [System Components](#system-components)
- [Observability](#Observability--routes)
- [Getting Started](#getting-started)
- [Author](#author)
- [License](#license)

# Architecture Diagram:-
Below is a high-level overview of the system architecture:

<img width="1425" height="434" alt="pipelineforge arch" src="https://github.com/user-attachments/assets/d4587570-be1b-4ddd-a740-c56176df2f28" />

# Core Design Principles:-
1) Separation of Concerns – Scraping, processing, and storage are isolated
2) Loose Coupling – Services communicate only via the message queue
3) Backpressure Safety – Queue absorbs traffic spikes
4) Observability First – Metrics and alerts are built-in
5) Fail-Safe Design – Graceful shutdown and error isolation
6) Scalable by Default – Components can scale independently

# Technology Stack
1) Go
2) RabbitMQ
3) PostgreSQL
4) Prometheus
5) Grafana

# System Components:-
### Scraper Service (Producer)
1) Scrapes GitHub Trending repositories
2) Extracts repository metadata (name, author, stars, language, URL)
3) Publishes raw data to RabbitMQ
4) Exposes Prometheus metrics

### Message Queue (RabbitMQ)
1) Buffers scraped repository data
2) Decouples ingestion from processing
3) Enables asynchronous and scalable workflows

### Worker Service (Consumer)
1) Consumes messages from RabbitMQ
2) Validates and processes repository data
3) Inserts structured records into PostgreSQL
4) Exposes detailed processing metrics

### Database (PostgreSQL)
1) Stores processed repository data
2) Optimized for write-heavy workloads
3) Ensures durability and consistency

### Data Flow
1) Scraper fetches GitHub Trending repositories
2) Data is published to RabbitMQ
3) Worker consumes messages asynchronously
4) Processed data is stored in PostgreSQL
5) Metrics are scraped by Prometheus
6) Grafana visualizes system health

## Observability

### Dashboards
<img width="1919" height="962" alt="Screenshot 2026-01-13 170046" src="https://github.com/user-attachments/assets/6d9982db-477e-4f3b-9f8d-c86f113cb3f4" />
<br/><br/>
<img width="1919" height="957" alt="Screenshot 2026-01-13 170108" src="https://github.com/user-attachments/assets/0e0be778-542e-451c-a426-2240f148845c" />

#### Metrics
1) Total repositories scraped
2) Messages published to RabbitMQ
3) Messages consumed by workers
4) Database insert count
5) Processing latency
6) Error and failure counts

### Alerts

<img width="1919" height="965" alt="Screenshot 2026-01-12 221054" src="https://github.com/user-attachments/assets/223d40fb-54b3-4f1f-8eae-873b78e6632f" />

#### Alerts type
1) High database insert rate
2) PipelineForge worker is down
3) No message processed
4) Database errors detected
5) High message processing latency

## Getting Started
### Prerequisites
1) Go 1.25.1+
2) RabbitMQ
3) PostgreSQL
4) Prometheus
5) Grafana
6) Git

### Clone the Repository
```
git clone https://github.com/yourusername/PipelineForge.git
cd PipelineForge
```

### Run the Services
```
go mod tidy
go run cmd/scraper/main.go
go run cmd/worker/main.go
```
Ensure RabbitMQ, PostgreSQL, Prometheus, and Grafana are running locally.

## Author
**Hardik Borse** | [LinkedIn](https://www.linkedin.com/in/hardik-borse-aa7729324/) | [Email](mailto:borsehardik@gmail.com)

## License
This project is licensed under the **Apache License 2.0**.
