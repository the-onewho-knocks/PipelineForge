import tempfile
import unittest
from pathlib import Path

from agents.changes import compare_commits
from agents.git_source import RevisionError, git, revision_ref


class CompareTest(unittest.TestCase):
    def test_comparison_reports_renames_and_cites_modified_and_removed_lines(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)

            def command(*args):
                return git("-C", directory, "-c", "user.name=Fixture",
                           "-c", "user.email=fixture@example.org", *args)

            command("init")
            (root / "game.py").write_text("def move():\n    return 1\n", encoding="utf-8")
            (root / "game_test.py").write_text("def test_move():\n    pass\n", encoding="utf-8")
            (root / "legacy.py").write_text("def legacy():\n    return True\n", encoding="utf-8")
            (root / "old.md").write_text("Name me something else.\n", encoding="utf-8")
            command("add", ".")
            command("commit", "-m", "base")
            base = command("rev-parse", "HEAD").decode().strip()
            (root / "game.py").write_text("def move():\n    return 2\n", encoding="utf-8")
            (root / "legacy.py").unlink()
            (root / "old.md").rename(root / "new.md")
            (root / "requirements.txt").write_text("example==1\n", encoding="utf-8")
            command("add", "-A")
            command("commit", "-m", "target")
            target = command("rev-parse", "HEAD").decode().strip()

            result = compare_commits("owner/game", root / ".git", base, target, "v1", "v2")
            self.assertEqual(result["counts"], {"modified": 1, "deleted": 1, "renamed": 1, "added": 1})
            self.assertEqual((result["additions"], result["deletions"]), (2, 3))
            changes = {item["path"]: item for item in result["files"]}
            self.assertTrue(changes["game.py"]["url"].endswith(f"/{target}/game.py#L2"))
            self.assertTrue(changes["legacy.py"]["url"].endswith(f"/{base}/legacy.py#L1-L2"))
            self.assertEqual(changes["new.md"]["previous_path"], "old.md")
            self.assertEqual(result["related_tests"][0]["path"], "game_test.py")
            self.assertTrue(result["review_flags"])

    def test_revision_accepts_tags_and_rejects_git_expressions(self):
        self.assertEqual(revision_ref("release/v1.2.3"), "refs/tags/release/v1.2.3")
        for value in ("--upload-pack", "HEAD~1", "HEAD^{tree}", "foo/../bar", "v1:main", ".invalid"):
            with self.subTest(value=value), self.assertRaises(RevisionError):
                revision_ref(value)
