import json
import unittest
from datetime import datetime, timedelta, timezone
from unittest.mock import patch

import httpx

from agents.analytics import health
from agents.app import analysis_graph, query_graph
from agents.knowledge import CHUNK_OVERLAP, CHUNK_SIZE, Knowledge, passages


class RepositoryAgentsTest(unittest.TestCase):
    def test_supervisor_joins_metrics_and_contribution_ranking(self):
        now = datetime(2026, 1, 1, tzinfo=timezone.utc)

        def artifact(kind, number, title, **overrides):
            return {
                "kind": kind, "number": number, "title": title, "labels": [], "body": "",
                "url": f"https://github.com/owner/repo/issues/{number}", "assigned": False,
                "state": "open", "created_at": now - timedelta(days=10), "updated_at": now,
                "merged_at": None, "first_review_at": None, **overrides,
            }

        state = {
            "as_of": now, "coverage": {"truncated_endpoints": []}, "activity": [],
            "hotspots": {"pull_request": [{"path": "README.md", "changes": 1}], "commit": []},
            "rows": [
                artifact("issue", 2, "Update API docs", labels=["good first issue"]),
                artifact("issue", 3, "Update docs", labels=["good first issue"], assigned=True),
                artifact("issue", 4, "Regression", state="closed"),
                artifact("pull_request", 5, "fix(api): repair", state="closed", merged_at=now,
                         first_review_at=now - timedelta(days=1)),
                artifact("pull_request", 6, "Open PR"),
                artifact("commit", None, "fix(api): repair"),
            ],
        }
        graph = analysis_graph(lambda data: {"knowledge": {"embeddings": len(data["rows"])}})
        report = graph.invoke(state)
        self.assertEqual(report["contributions"]["recommendations"][0]["number"], 2)
        self.assertEqual(len(report["contributions"]["recommendations"]), 1)
        self.assertEqual(report["issues"]["open"], 2)
        self.assertEqual(report["health"]["sampled_issue_resolution_rate"], round(1 / 3, 4))
        self.assertEqual(report["health"]["sampled_decided_pr_merge_rate"], 1)
        self.assertEqual(report["pull_requests"]["time_to_merge"]["median_hours"], 240)
        self.assertEqual(report["pull_requests"]["time_to_first_external_review"]["median_hours"], 216)
        self.assertEqual(report["knowledge"]["embeddings"], 6)
        self.assertEqual(report["changes"]["activity_trend"], "rising")

    def test_truncated_empty_commit_range_is_not_scored(self):
        state = {
            "as_of": datetime(2026, 1, 1, tzinfo=timezone.utc), "rows": [],
            "coverage": {"truncated_endpoints": ["/commits"]},
        }
        report = health(state)["health"]
        self.assertFalse(report["commit_window_complete"])
        self.assertIsNone(report["health_score"])

    def test_document_chunks_stop_after_covering_the_end(self):
        url = "https://github.com/owner/repo"
        row = {"kind": "readme", "title": "T", "body": "a" * CHUNK_SIZE, "url": url}
        self.assertEqual(len(list(passages([row]))), 1)
        row["body"] += "!"
        chunks = list(passages([row]))
        self.assertEqual(len(chunks), 2)
        self.assertEqual(chunks[1][1], CHUNK_SIZE - CHUNK_OVERLAP)
        self.assertTrue(chunks[1][2].endswith("!"))

    def test_query_is_scoped_and_returns_deduplicated_source_links(self):
        source = {"kind": "issue", "title": "Authentication", "text": "Moved to tokens",
                  "url": "https://github.com/owner/repo/issues/3", "number": 3}

        def handle(request):
            self.assertEqual(request.url.path.rsplit("/", 1)[-1], "query")
            body = json.loads(request.content)
            self.assertEqual(body["filter"]["must"][0]["match"]["value"], "test-run")
            point = {"payload": source, "score": .7}
            return httpx.Response(200, json={"result": {"points": [point, point]}})

        class Vector:
            def tolist(self):
                return [.1, .2]

        class Encoder:
            def query_embed(self, question):
                self.question = question
                yield Vector()

        with patch.dict("os.environ", {"OPENAI_API_KEY": ""}):
            agent = Knowledge()
        with agent.qdrant, httpx.Client(base_url="http://qdrant", transport=httpx.MockTransport(handle)) as backend:
            agent.qdrant = backend
            agent._encoder = Encoder()
            result = query_graph(agent.answer).invoke({"run_id": "test-run", "question": "What changed?"})["answer"]
        self.assertEqual(result["mode"], "retrieval")
        self.assertEqual(len(result["sources"]), 1)
        self.assertEqual(result["sources"][0]["url"], source["url"])

    def test_index_reuses_point_ids_on_retry(self):
        points = []

        def handle(request):
            if request.method == "GET":
                return httpx.Response(404)
            if request.url.path.endswith("/points"):
                self.assertEqual(request.url.params["wait"], "true")
                points.extend(json.loads(request.content)["points"])
            return httpx.Response(200)

        class Vector:
            def tolist(self):
                return [.1, .2]

        class Encoder:
            def passage_embed(self, texts):
                return (Vector() for _ in texts)

        agent = Knowledge()
        snapshot = {
            "run_id": "fceadbe7-4b56-4ed9-939f-0c99a331f630",
            "rows": [{"kind": "issue", "source_id": "12", "title": "Improve tests", "body": "",
                      "url": "https://github.com/owner/repo/issues/12", "number": 12}],
        }
        with agent.qdrant, httpx.Client(base_url="http://qdrant", transport=httpx.MockTransport(handle)) as backend:
            agent.qdrant = backend
            agent._encoder = Encoder()
            first = agent.index(snapshot)
            retry = agent.index(snapshot)
        self.assertEqual(first, retry)
        self.assertEqual(first["knowledge"]["artifacts_indexed"], {"issue": 1})
        self.assertEqual(len(points), 2)
        self.assertEqual(points[0], points[1])
