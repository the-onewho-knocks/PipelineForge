"""Measure whether PipelineForge retrieves known code locations for a pinned snapshot."""

import argparse
import json
import time
from pathlib import Path
from urllib.parse import quote
from urllib.request import Request, urlopen


def call(url, payload=None):
    body = None if payload is None else json.dumps(payload).encode()
    request = Request(url, data=body, headers={"Content-Type": "application/json"})
    started = time.monotonic()
    with urlopen(request, timeout=100) as response:
        return json.load(response), round((time.monotonic() - started) * 1000, 1)


def first_relevant(sources, expected, k):
    return next((rank for rank, source in enumerate(sources[:k], 1) if any(
        source.get("path") == location["path"]
        and source["start_line"] <= location["line"] <= source["end_line"]
        for location in expected
    )), None)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--api", default="http://127.0.0.1:8080")
    parser.add_argument("--run", required=True)
    parser.add_argument("--cases", type=Path, required=True)
    parser.add_argument("--k", type=int, choices=range(1, 7), default=5)
    parser.add_argument("--output", type=Path)
    args = parser.parse_args()

    fixture = json.loads(args.cases.read_text(encoding="utf-8"))
    url = f"{args.api.rstrip('/')}/v1/runs/{quote(args.run, safe='')}"
    run, _ = call(url)
    report = run.get("report", {})
    if run.get("mode") != "code" or run.get("status") != "completed":
        parser.error("the run must be a completed code snapshot")
    if run["repository"] != fixture["repository"] or report["commit"] != fixture["commit"]:
        parser.error("the run repository and commit must match the source locations in the fixture")
    if not fixture["questions"]:
        parser.error("the fixture must contain at least one question")

    rows = []
    for case in fixture["questions"]:
        response, elapsed = call(f"{url}/query", {"question": case["question"]})
        sources = response["sources"]
        rank = first_relevant(sources, case["expected"], args.k)
        rows.append({
            "question": case["question"], "expected": case["expected"], "first_relevant_rank": rank,
            "matched_url": sources[rank - 1]["url"] if rank else None,
            "query_round_trip_ms": elapsed,
        })
    matches = [row["first_relevant_rank"] for row in rows if row["first_relevant_rank"]]
    summary = {
        "repository": run["repository"], "commit": report["commit"], "run_id": run["id"],
        "model": report.get("embedding_model"), "backend": report.get("vector_backend"), "k": args.k,
        "hit_rate": round(len(matches) / len(rows), 4),
        "mean_reciprocal_rank": round(sum(1 / rank for rank in matches) / len(rows), 4),
        "questions": rows,
    }
    payload = json.dumps(summary, indent=2) + "\n"
    if args.output:
        args.output.write_text(payload, encoding="utf-8")
    print(payload, end="")


if __name__ == "__main__":
    main()
