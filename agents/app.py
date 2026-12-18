import logging
import os
from datetime import datetime
from typing import Annotated, TypedDict
from uuid import UUID

import psycopg
from fastapi import FastAPI, HTTPException, Response
from langgraph.graph import END, START, StateGraph
from prometheus_client import CONTENT_TYPE_LATEST, Counter, Histogram, generate_latest
from prometheus_client.core import GaugeMetricFamily, REGISTRY
from psycopg.rows import dict_row
from pydantic import BaseModel, StringConstraints
from redis import Redis, RedisError
from redis.backoff import NoBackoff
from redis.retry import Retry

from .analytics import change_patterns, health, issue_intelligence, merge_intelligence, recommendations
from .code_index import CodeIndex
from .git_source import RevisionError, repository_key, revision_ref
from .knowledge import MODEL, Knowledge

EXECUTIONS = Counter("pipelineforge_repository_agent_executions", "Agent executions by outcome.", ["agent", "status"])
LATENCY = Histogram("pipelineforge_repository_agent_seconds", "Agent execution duration.", ["agent"],
                    buckets=(.01, .1, .5, 1, 5, 15, 30, 60, 120, 300, 900))
logger = logging.getLogger(__name__)
app = FastAPI(title="PipelineForge Repository Agents", docs_url=None, redoc_url=None, openapi_url=None)
knowledge = Knowledge()
code_index = CodeIndex(knowledge.encoder, MODEL)


class AnalysisState(TypedDict, total=False):
    run_id: str
    repository: str
    as_of: datetime
    coverage: dict
    rows: list[dict]
    hotspots: dict
    activity: list[dict]
    issues: dict
    pull_requests: dict
    health: dict
    changes: dict
    knowledge: dict
    contributions: dict


class QueryState(TypedDict, total=False):
    run_id: str
    question: str
    answer: dict
    repository: str
    commit: str


class AnalysisRequest(BaseModel):
    run_id: UUID


class QueryRequest(AnalysisRequest):
    question: Annotated[str, StringConstraints(strip_whitespace=True, min_length=1, max_length=2000)]


class CodeRequest(BaseModel):
    repository: Annotated[str, StringConstraints(min_length=3, max_length=140)]


class CodeIndexRequest(CodeRequest):
    revision: Annotated[str, StringConstraints(max_length=100)] = ""
    base_revision: Annotated[str, StringConstraints(max_length=100)] = ""


def measured(name, node):
    def invoke(state):
        with LATENCY.labels(name).time():
            try:
                value = node(state)
            except Exception:
                EXECUTIONS.labels(name, "error").inc()
                raise
            EXECUTIONS.labels(name, "ok").inc()
            return value
    return invoke


def analysis_graph(index):
    graph = StateGraph(AnalysisState)
    parallel = {
        "issue_agent": issue_intelligence, "pr_agent": merge_intelligence,
        "health_agent": health, "change_pattern_agent": change_patterns, "knowledge_index_agent": index,
    }
    for name, node in parallel.items():
        graph.add_node(name, measured(name, node))
        graph.add_edge(START, name)
    graph.add_node("contribution_agent", measured("contribution_agent", recommendations))
    graph.add_edge(list(parallel), "contribution_agent")
    graph.add_edge("contribution_agent", END)
    return graph.compile()


def query_graph(answer):
    graph = StateGraph(QueryState)
    graph.add_node("knowledge_query_agent", measured("knowledge_query_agent", answer))
    graph.add_edge(START, "knowledge_query_agent")
    graph.add_edge("knowledge_query_agent", END)
    return graph.compile()


analyze = analysis_graph(knowledge.index)
query = query_graph(knowledge.answer)


def answer_code(state):
    sources = code_index.search(state["repository"], state["commit"], state["question"])
    return knowledge.answer_sources(state["question"], sources)


code_query = query_graph(answer_code)


def connect():
    dsn = os.environ.get("POSTGRES_DSN", "postgres://postgres:root@localhost:5432/pipelineforge?sslmode=disable")
    return psycopg.connect(dsn, row_factory=dict_row, connect_timeout=5)


def load_analysis(run_id):
    with connect() as conn:
        state = conn.execute(
            "SELECT repository, loaded_at AS as_of, coverage FROM repository_runs WHERE id=%s AND loaded_at IS NOT NULL",
            (run_id,),
        ).fetchone()
        if state is None:
            raise HTTPException(404, "run has no loaded snapshot")
        state["run_id"] = str(run_id)
        state["rows"] = conn.execute(
            """SELECT kind, source_id, number, title, body, url, state, author, assigned, labels,
                      created_at, updated_at, closed_at, merged_at, first_review_at
               FROM repository_artifacts WHERE run_id=%s ORDER BY kind, source_id""",
            (run_id,),
        ).fetchall()
        files = conn.execute(
            """SELECT kind, path, changes, additions, deletions
               FROM (SELECT kind, path, changes, additions, deletions,
                            row_number() OVER (PARTITION BY kind ORDER BY changes DESC, path) AS rank
                     FROM repository_file_hotspots WHERE run_id=%s) AS ranked
               WHERE rank <= 15 ORDER BY kind, rank""",
            (run_id,),
        ).fetchall()
        state["hotspots"] = {
            kind: [{key: value for key, value in file.items() if key != "kind"} for file in files if file["kind"] == kind]
            for kind in ("commit", "pull_request")
        }
        state["activity"] = conn.execute(
            """SELECT activity_date, kind, records FROM repository_activity_daily WHERE run_id=%s
                 AND activity_date >= (%s AT TIME ZONE 'UTC')::date - 83
                 AND activity_date <= (%s AT TIME ZONE 'UTC')::date
                 ORDER BY activity_date, kind""",
            (run_id, state["as_of"], state["as_of"]),
        ).fetchall()
        return state


@app.post("/analyze")
def analyze_run(request: AnalysisRequest):
    state = load_analysis(request.run_id)
    try:
        result = analyze.invoke(state, config={"max_concurrency": 5})
    except Exception:
        logger.exception("Analysis failed for %s", request.run_id)
        raise HTTPException(502, "analysis failed") from None
    return {
        "version": 1, "repository": state["repository"], "as_of": state["as_of"],
        **{key: result[key] for key in ("issues", "pull_requests", "health", "changes", "knowledge", "contributions")},
    }


@app.post("/query")
def query_run(request: QueryRequest):
    with connect() as conn:
        if conn.execute("SELECT 1 FROM repository_runs WHERE id=%s AND status='completed'", (request.run_id,)).fetchone() is None:
            raise HTTPException(404, "run has no completed analysis")
    try:
        return query.invoke({"run_id": str(request.run_id), "question": request.question})["answer"]
    except Exception:
        logger.exception("Query failed for %s", request.run_id)
        raise HTTPException(502, "query failed") from None


def checked_repository(request):
    try:
        repository_key(request.repository)
    except ValueError as exc:
        raise HTTPException(400, str(exc)) from exc
    return request.repository


@app.post("/code/index")
def index_code(request: CodeIndexRequest):
    repository = checked_repository(request)
    try:
        for ref in (request.revision, request.base_revision):
            if ref:
                revision_ref(ref)
        return code_index.index(repository, request.revision, request.base_revision)
    except RevisionError as exc:
        raise HTTPException(422, str(exc)) from exc
    except Exception:
        logger.exception("Code indexing failed for %s", repository)
        raise HTTPException(502, "code indexing failed") from None


@app.post("/code/query")
def query_code(request: QueryRequest):
    with connect() as conn:
        run = conn.execute(
            "SELECT repository, report FROM repository_runs WHERE id=%s AND mode='code' AND status='completed'",
            (request.run_id,),
        ).fetchone()
    if run is None:
        raise HTTPException(404, "run has no completed code snapshot")
    if run["report"]["embedding_model"] != code_index.model:
        raise HTTPException(409, "reindex the repository with the current embedding model")
    try:
        return code_query.invoke({
            "repository": run["repository"], "commit": run["report"]["commit"], "question": request.question,
        })["answer"]
    except Exception:
        logger.exception("Code query failed for %s", request.run_id)
        raise HTTPException(502, "code query failed") from None


@app.post("/code/remove")
def remove_code(request: CodeRequest):
    repository = checked_repository(request)
    try:
        code_index.remove(repository)
    except Exception:
        logger.exception("Code removal failed for %s", repository)
        raise HTTPException(502, "code removal failed") from None
    return {"status": "removed"}


@app.get("/healthz")
def healthz():
    return {"status": "ok"}


@app.get("/metrics")
def metrics():
    return Response(generate_latest(), headers={"Content-Type": CONTENT_TYPE_LATEST})


class RedisMemoryCollector:
    def __init__(self):
        # A separate short-timeout pool keeps an unavailable Redis from delaying scrapes.
        self.redis = Redis.from_url(os.environ.get("REDIS_URL", "redis://localhost:6379/0"),
                                    socket_connect_timeout=1, socket_timeout=1, retry=Retry(NoBackoff(), 0))

    def describe(self):
        return []

    def collect(self):
        try:
            memory = self.redis.info("memory")
        except RedisError:
            yield GaugeMetricFamily("pipelineforge_redis_up", "Redis responds to metrics collection.", value=0)
            return
        yield GaugeMetricFamily("pipelineforge_redis_up", "Redis responds to metrics collection.", value=1)
        yield GaugeMetricFamily("pipelineforge_redis_used_memory_bytes", "Memory used by the Redis server.",
                                value=memory["used_memory"])


REGISTRY.register(RedisMemoryCollector())
