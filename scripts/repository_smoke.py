"""Submit a real public repository, wait for the ETL, and verify report and retrieval."""

import argparse
import json
import time
from urllib.error import URLError
from urllib.request import Request, urlopen


def request(base, path, payload=None):
    body = json.dumps(payload).encode() if payload is not None else None
    req = Request(base.rstrip("/") + path, data=body, headers={"Content-Type": "application/json"})
    with urlopen(req, timeout=100 if path.endswith("/query") else 10) as response:
        return json.load(response)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--api", default="http://127.0.0.1:8080")
    parser.add_argument("--repository", default="https://github.com/pallets/click")
    parser.add_argument("--question", default="How do I build command line applications with Click?")
    parser.add_argument("--timeout", type=int, default=900)
    args = parser.parse_args()

    ready_by = time.monotonic() + 30
    while True:
        try:
            if request(args.api, "/healthz").get("status") == "ok":
                break
        except URLError:
            pass
        if time.monotonic() >= ready_by:
            raise SystemExit(f"PipelineForge API did not become ready at {args.api}")
        time.sleep(1)

    run = request(args.api, "/v1/runs", {"repository_url": args.repository, "max_pages": 1})
    path = f"/v1/runs/{run['id']}"
    print(f"Run ID {run['id']}", flush=True)
    deadline = time.monotonic() + args.timeout
    while time.monotonic() < deadline:
        run = request(args.api, path)
        if run["status"] in {"completed", "failed"}:
            break
        time.sleep(3)
    if run["status"] != "completed":
        raise SystemExit(f"ETL status {run['status']}: {run.get('error') or 'wait expired'}")
    report = run["report"]
    expected = {"issues", "pull_requests", "health", "changes", "knowledge", "contributions"}
    if not expected.issubset(report) or not report["knowledge"]["embeddings"]:
        raise SystemExit("The completed run did not contain a populated report and knowledge index")
    answer = request(args.api, path + "/query", {"question": args.question})
    if not answer["sources"]:
        raise SystemExit("No repository sources matched the smoke test question")
    print(json.dumps({
        "coverage": run["coverage"], "embeddings": report["knowledge"]["embeddings"],
        "query_mode": answer["mode"], "source": answer["sources"][0]["url"],
    }, indent=2))


if __name__ == "__main__":
    main()
