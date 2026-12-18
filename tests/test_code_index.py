import os
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch
from uuid import uuid4

from redis import Redis, ResponseError

from agents.code_index import CodeIndex, scope
from agents.git_source import GitSource, file_chunks, git


class TestEncoder:
    def passage_embed(self, texts):
        for text in texts:
            yield [1.0 if "game" in text else 0.0, 1.0] + [0.0] * 382

    def query_embed(self, question):
        return self.passage_embed([question])


class FixtureSource(GitSource):
    def fetch(self, repository):
        target = self.path(repository)
        if not target.exists():
            git("init", "--bare", str(target))
            # Populate a bare clone directly with a known file and line number.
            import subprocess

            blob = subprocess.run(
                ["git", "--git-dir", str(target), "hash-object", "-w", "--stdin"],
                input=b"// Start here.\nfunction gameLoop() { return 1 }\n", capture_output=True, check=True,
            ).stdout.strip()
            tree = subprocess.run(
                ["git", "--git-dir", str(target), "mktree"], input=b"100644 blob " + blob + b"\tgame.js\n",
                capture_output=True, check=True,
            ).stdout.strip().decode()
            commit = git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.org",
                         "commit-tree", tree, "-m", "fixture", path=target).strip().decode()
            git("update-ref", "HEAD", commit, path=target)
        return target, git("rev-parse", "HEAD", path=target).strip().decode()


class CodeIndexTest(unittest.TestCase):
    def test_chunks_keep_one_based_line_ranges(self):
        rows = list(file_chunks("\n".join(f"line {value}" for value in range(1, 41)) + "\n"))
        self.assertEqual(rows[0][:2], (1, 32))
        self.assertEqual(rows[-1][:2], (29, 40))
        self.assertEqual(rows[-1][2].splitlines()[0], "line 29")

    @unittest.skipUnless(os.getenv("PIPELINEFORGE_REDIS_TEST_URL"), "requires Redis vector support")
    def test_vector_search_cites_commit_and_removes_repository(self):
        redis = Redis.from_url(os.environ["PIPELINEFORGE_REDIS_TEST_URL"], protocol=2)
        repository = f"fixture/test-{uuid4().hex}"
        with tempfile.TemporaryDirectory() as temp:
            source = FixtureSource(Path(temp))
            index = CodeIndex(TestEncoder, "fixture", redis_client=redis, git_source=source)
            prefix, name = scope(repository)
            try:
                store_batch = index.store_batch

                def interrupted(*args):
                    store_batch(*args)
                    raise RuntimeError("simulated failure after the Redis write")

                with patch.object(index, "store_batch", side_effect=interrupted):
                    with self.assertRaisesRegex(RuntimeError, "simulated failure"):
                        index.index(repository)
                report = index.index(repository)
                self.assertEqual(report["embeddings_reused"], report["chunks"])
                self.assertEqual(len(list(redis.scan_iter(match=prefix + "doc:*"))), report["chunks"])
                hits = index.search(repository, report["commit"], "gameLoop")
                self.assertTrue(hits)
                self.assertEqual((hits[0]["path"], hits[0]["start_line"], hits[0]["end_line"]), ("game.js", 1, 2))
                self.assertIn(f"/blob/{report['commit']}/game.js#L1-L2", hits[0]["url"])
                self.assertEqual(report["github_api_requests"], 0)
                retry = index.index(repository)
                self.assertTrue(retry["reused_snapshot"])
                self.assertEqual(retry["embeddings_generated"], 0)
            finally:
                index.remove(repository)
            self.assertFalse(source.path(repository).exists())
            self.assertFalse(list(redis.scan_iter(match=prefix + "*")))
            if index.backend == "search":
                with self.assertRaises(ResponseError):
                    redis.execute_command("FT.INFO", name)
