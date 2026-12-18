import hashlib
import json
import os
import re
import struct
from collections import Counter, defaultdict
from itertools import batched
from pathlib import Path

from prometheus_client import Counter as MetricCounter
from redis import Redis, ResponseError

from .changes import compare_commits, source_url
from .git_source import COMMIT_PATTERN, GitSource, repository_key, scan_tree
from .knowledge import DIMENSIONS, RETRIEVAL

KEYWORDS = re.compile(r"[a-zA-Z0-9_]{2,}")
COMMON = set("about and are can code does find for from how look the this what when where which with works you".split())
BOUNDARY = re.compile(r"(?<=[a-z0-9])(?=[A-Z])|_")
FILE_NAMES = re.compile(r"\b[\w./-]+\.[a-zA-Z][\w]*\b")
CODE_EMBEDDINGS = MetricCounter("pipelineforge_code_embeddings", "Code snapshot embeddings by cache outcome.", ["outcome"])
CODE_SNAPSHOTS = MetricCounter("pipelineforge_code_snapshots", "Code snapshots by reuse outcome.", ["outcome"])

for outcome in ("generated", "reused"):
    CODE_EMBEDDINGS.labels(outcome)
for outcome in ("indexed", "reused"):
    CODE_SNAPSHOTS.labels(outcome)


def digest(value):
    return hashlib.sha256(value.encode()).hexdigest()


def pack_vector(vector):
    return struct.pack(f"<{DIMENSIONS}f", *vector)


def keywords(text):
    for word in KEYWORDS.findall(text):
        folded = word.lower()
        if folded not in COMMON:
            yield folded
        parts = BOUNDARY.split(word)
        if len(parts) > 1:
            yield from (part.lower() for part in parts if len(part) > 1 and part.lower() not in COMMON)


def scope(repository):
    key = repository_key(repository)
    return f"pipelineforge:code:{key}:", f"pipelineforge-code-{key}"


def rank_hits(semantic, lexical):
    ranks = defaultdict(float)
    for position, key in enumerate(semantic, 1):
        ranks[key] += 1 / (20 + position)
    for position, key in enumerate(lexical, 1):
        ranks[key] += 1 / (20 + position)
    return sorted(ranks, key=ranks.get, reverse=True)


class CodeIndex:
    def __init__(self, encoder, model, redis_client=None, git_source=None, backend=None):
        self.redis = redis_client if redis_client is not None else Redis.from_url(
            os.environ.get("REDIS_URL", "redis://localhost:6379/0"), protocol=2,
            socket_connect_timeout=5, socket_timeout=15,
        )
        self.source = git_source if git_source is not None else GitSource(
            os.environ.get("REPOSITORY_CLONE_DIR", Path(".pipelineforge-local") / "clones")
        )
        self.encoder = encoder
        self.model = model
        self.backend = backend or os.environ.get("REDIS_CODE_BACKEND", "search")
        if self.backend not in {"search", "vector-set"}:
            raise ValueError("REDIS_CODE_BACKEND must be search or vector-set")

    def snapshot(self, commit):
        return f"{commit}{digest(self.model + ':' + self.backend + ':2')[:12]}"

    def ensure_index(self, index, prefix):
        try:
            self.redis.execute_command(
                "FT.CREATE", index, "ON", "HASH", "PREFIX", 1, f"{prefix}doc:", "SCHEMA",
                "snapshot", "TAG", "terms", "TEXT", "NOSTEM",
                "embedding", "VECTOR", "HNSW", 6, "TYPE", "FLOAT32", "DIM", DIMENSIONS, "DISTANCE_METRIC", "COSINE",
            )
        except ResponseError as exc:
            if "index already exists" not in str(exc).lower():
                raise

    def index(self, repository, revision="", base_revision=""):
        prefix, index = scope(repository)
        with self.source.lock(repository):
            clone, head = self.source.fetch(repository)
            commit = self.source.resolve(repository, clone, revision) if revision and revision != "HEAD" else head
            comparison = None
            if base_revision:
                base = head if base_revision == "HEAD" else self.source.resolve(repository, clone, base_revision)
                comparison = compare_commits(repository, clone, base, commit, base_revision, revision or "HEAD")
            if self.backend == "search":
                self.ensure_index(index, prefix)
            report = self.index_snapshot(repository, clone, commit, prefix)
        report["embeddings_reused"] = report["chunks"] - report["embeddings_generated"]
        report["comparison"] = comparison
        CODE_EMBEDDINGS.labels("generated").inc(report["embeddings_generated"])
        CODE_EMBEDDINGS.labels("reused").inc(report["embeddings_reused"])
        CODE_SNAPSHOTS.labels("reused" if report["reused_snapshot"] else "indexed").inc()
        return report

    def index_snapshot(self, repository, clone, commit, prefix):
        snapshot = self.snapshot(commit)
        marker = f"{prefix}report:{snapshot}"
        existing = self.redis.get(marker)
        if existing is not None:
            return {**json.loads(existing), "embeddings_generated": 0, "reused_snapshot": True}
        coverage = {
            "files_indexed": 0, "files_skipped": 0, "files_with_shortened_lines": 0, "chunks": 0,
            "truncated": False,
        }
        generated = 0
        for batch in batched(scan_tree(clone, commit, coverage), 32):
            generated += self.store_batch(prefix, snapshot, batch)
        report = {
            "version": 1, "repository": repository, "commit": commit, "embedding_model": self.model,
            "vector_backend": "Redis Search" if self.backend == "search" else "Redis Vector Sets",
            "embeddings_generated": generated, "reused_snapshot": False, "github_api_requests": 0, **coverage,
        }
        self.redis.set(marker, json.dumps(report))
        return report

    def store_batch(self, prefix, snapshot, batch):
        items = [f"{row['path']}\n{row['excerpt']}" for row in batch]
        model_key = digest(self.model)[:12]
        cache = {f"{prefix}vector:{model_key}:{digest(text)}": text for text in items}
        vectors = dict(zip(cache, self.redis.mget(list(cache)), strict=True))
        missing = [key for key, value in vectors.items() if value is None]
        if missing:
            embeddings = self.encoder().passage_embed([cache[key] for key in missing])
            for key, vector in zip(missing, embeddings, strict=True):
                vectors[key] = pack_vector(vector)
        with self.redis.pipeline(transaction=True) as pipe:
            postings = defaultdict(dict)
            for key in missing:
                pipe.set(key, vectors[key])
            for row, text in zip(batch, items, strict=True):
                ident = digest(f"{row['path']}:{row['start_line']}")
                key = f"{prefix}doc:{snapshot}:{ident}"
                vector = vectors[f"{prefix}vector:{model_key}:{digest(text)}"]
                if self.backend == "search":
                    pipe.hset(key, mapping={**row, "terms": text, "snapshot": snapshot, "embedding": vector})
                else:
                    pipe.hset(key, mapping=row)
                    pipe.execute_command("VADD", f"{prefix}vectors:{snapshot}", "FP32", vector, key, "NOQUANT")
                    for term, frequency in Counter(keywords(text)).most_common(80):
                        postings[term][key] = frequency
            for term, keys in postings.items():
                pipe.zadd(f"{prefix}term:{snapshot}:{term}", keys)
            pipe.execute()
        return len(missing)

    def vector_set_keys(self, prefix, snapshot, blob, tokens):
        semantic = []
        if blob:
            hits = self.redis.execute_command(
                "VSIM", f"{prefix}vectors:{snapshot}", "FP32", blob, "WITHSCORES", "COUNT", 24,
            )
            semantic = [key for key, score in zip(hits[::2], hits[1::2]) if float(score) > .56]
        lexical = defaultdict(float)
        if tokens:
            with self.redis.pipeline(transaction=False) as pipe:
                for term in tokens:
                    key = f"{prefix}term:{snapshot}:{term}"
                    pipe.zcard(key)
                    pipe.zrevrange(key, 0, 79, withscores=True)
                found = pipe.execute()
            for count, rows in zip(found[::2], found[1::2]):
                for key, frequency in rows:
                    lexical[key] += (1 + min(frequency, 5) / 10) / (1 + count) ** .4
        return rank_hits(semantic, sorted(lexical, key=lexical.get, reverse=True)[:24])

    def search_keys(self, prefix, index, snapshot, blob, tokens):
        if self.backend == "vector-set":
            return self.vector_set_keys(prefix, snapshot, blob, tokens)
        guard = "@snapshot:{" + snapshot + "}"
        semantic = []
        if blob:
            hits = self.redis.execute_command(
                "FT.SEARCH", index, f"({guard})=>[KNN 24 @embedding $vector AS distance]",
                "PARAMS", 2, "vector", blob, "SORTBY", "distance", "RETURN", 1, "distance",
                "LIMIT", 0, 24, "DIALECT", 2,
            )
            semantic = [key for key, row in zip(hits[1::2], hits[2::2]) if row and float(row[1]) < .8]
        lexical = []
        if tokens:
            match = "|".join(f'"{word}"' for word in tokens)
            words = self.redis.execute_command(
                "FT.SEARCH", index, f"({guard}) @terms:({match})",
                "NOCONTENT", "LIMIT", 0, 24, "DIALECT", 2,
            )
            lexical = words[1:]
        return rank_hits(semantic, lexical)

    @RETRIEVAL.time()
    def search(self, repository, commit, question):
        if not COMMIT_PATTERN.fullmatch(commit):
            raise ValueError("invalid commit")
        prefix, index = scope(repository)
        snapshot = self.snapshot(commit)
        if not self.redis.exists(f"{prefix}report:{snapshot}"):
            return []
        vector = next(iter(self.encoder().query_embed(question)))
        blob = pack_vector(vector) if any(vector) else None
        tokens = list(dict.fromkeys(keywords(question)))[:10]
        keys = self.search_keys(prefix, index, snapshot, blob, tokens)
        with self.redis.pipeline(transaction=False) as pipe:
            for key in keys:
                pipe.hmget(key, "path", "start_line", "end_line", "excerpt")
            rows = pipe.execute() if keys else []
        paths = [name.lower().lstrip("./") for name in FILE_NAMES.findall(question)]
        if paths:
            rows.sort(key=lambda values: not (values[0] and any(
                values[0].decode().lower().endswith(name) for name in paths
            )))
        sources = []
        for values in rows:
            if any(value is None for value in values):
                continue
            path, start, end, excerpt = (value.decode() for value in values)
            start, end = int(start), int(end)
            if any(path == source["path"] and start <= source["end_line"] and end >= source["start_line"]
                   for source in sources):
                continue
            sources.append({
                "id": len(sources) + 1, "kind": "code", "path": path, "title": path, "start_line": start,
                "end_line": end, "commit": commit, "excerpt": excerpt,
                "url": source_url(repository, commit, path, start, end),
            })
            if len(sources) == 6:
                break
        return sources

    def remove(self, repository):
        prefix, index = scope(repository)
        with self.source.lock(repository):
            try:
                self.redis.execute_command("FT.DROPINDEX", index)
            except ResponseError as exc:
                error = str(exc).lower()
                if not ("unknown index" in error or "no such index" in error
                        or self.backend == "vector-set" and "unknown command" in error):
                    raise
            for keys in batched(self.redis.scan_iter(match=f"{prefix}*", count=250), 100):
                self.redis.unlink(*keys)
            self.source.remove(repository)
