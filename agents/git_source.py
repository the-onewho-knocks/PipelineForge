import hashlib
import os
import re
import shutil
import stat
import subprocess
import tempfile
from itertools import chain
from pathlib import Path, PurePosixPath

from filelock import FileLock

REPO_PATTERN = re.compile(r"[a-z0-9][a-z0-9-]{0,38}/[a-z0-9_.-]{1,100}")
COMMIT_PATTERN = re.compile(r"[a-f0-9]{40}")
REVISION_PATTERN = re.compile(r"[A-Za-z0-9][A-Za-z0-9._/-]{0,99}")
MAX_FILES = 1500
MAX_FILE_BYTES = 256 * 1024
MAX_CHUNKS = 20000
MAX_LINE_CHARS = 720
SKIP_DIRS = {"node_modules", "vendor", "dist", "__pycache__", ".venv", ".next"}
LOCKFILES = {"package-lock.json", "pnpm-lock.yaml", "yarn.lock", "poetry.lock"}


def repository_key(repository):
    if not REPO_PATTERN.fullmatch(repository) or repository.split("/")[1] in {".", ".."}:
        raise ValueError("invalid GitHub repository")
    return hashlib.sha256(repository.encode()).hexdigest()


class RevisionError(ValueError):
    pass


class GitCommandError(RuntimeError):
    pass


def revision_ref(revision):
    if not REVISION_PATTERN.fullmatch(revision) or ".." in revision or revision.endswith("."):
        raise RevisionError("Use a full commit SHA or a Git tag for each revision.")
    if any(not part or part.startswith(".") or part.endswith(".lock") for part in revision.split("/")):
        raise RevisionError("Use a full commit SHA or a Git tag for each revision.")
    if revision == "HEAD" or COMMIT_PATTERN.fullmatch(revision):
        return revision
    return f"refs/tags/{revision}"


def git(*args, path=None, timeout=60):
    env = {key: value for key, value in os.environ.items() if not key.startswith("GIT_")}
    env.update(GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull, GIT_TERMINAL_PROMPT="0")
    command = ["git", "--literal-pathspecs", "-c", "credential.helper=", "-c", "protocol.file.allow=never",
               "-c", "core.hooksPath=" + os.devnull]
    if path is not None:
        command.extend(("--git-dir", str(path)))
    result = subprocess.run([*command, *args], env=env, capture_output=True, timeout=timeout)
    if result.returncode:
        raise GitCommandError(f"Git {args[0]} failed with exit code {result.returncode}: "
                              f"{result.stderr.decode(errors='replace')[:500]}")
    return result.stdout


class GitSource:
    def __init__(self, root):
        self.root = Path(root).resolve()

    def path(self, repository):
        clone = self.root / repository_key(repository)
        if clone.resolve() != clone:
            raise ValueError("repository cache path points outside its managed location")
        return clone

    def lock(self, repository):
        self.root.mkdir(parents=True, exist_ok=True)
        return FileLock(self.path(repository).with_suffix(".lock"), timeout=60)

    def fetch(self, repository):
        clone = self.path(repository)
        url = f"https://github.com/{repository}.git"
        if clone.exists():
            git("fetch", "--depth=1", "--no-tags", "--no-recurse-submodules", url, "HEAD", path=clone, timeout=240)
            ref = "FETCH_HEAD"
        else:
            with tempfile.TemporaryDirectory(prefix="clone-", dir=self.root) as staging:
                bare = Path(staging) / "repo"
                git("clone", "--bare", "--single-branch", "--depth=1", "--no-tags", "--", url, str(bare), timeout=240)
                bare.rename(clone)
            ref = "HEAD"
        commit = git("rev-parse", "--verify", f"{ref}^{{commit}}", path=clone).decode().strip()
        if not COMMIT_PATTERN.fullmatch(commit):
            raise RuntimeError("Git did not return a supported commit hash")
        return clone, commit

    def resolve(self, repository, clone, revision):
        ref = revision_ref(revision)
        if COMMIT_PATTERN.fullmatch(ref):
            try:
                return git("rev-parse", "--verify", "--quiet", f"{ref}^{{commit}}", path=clone).decode().strip()
            except GitCommandError:
                pass
        url = f"https://github.com/{repository}.git"
        try:
            git("fetch", "--depth=1", "--no-tags", "--no-recurse-submodules", url, ref, path=clone, timeout=240)
            return git("rev-parse", "--verify", "FETCH_HEAD^{commit}", path=clone).decode().strip()
        except GitCommandError as exc:
            if any(message in str(exc) for message in ("couldn't find remote ref", "not our ref", "expected commit type")):
                raise RevisionError(f"Git could not resolve revision {revision}. Check the commit SHA or tag.") from exc
            raise

    def remove(self, repository):
        clone = self.path(repository)
        if clone.exists():
            def clear_readonly(function, path, error):
                if os.name != "nt" or not isinstance(error, PermissionError):
                    raise error
                os.chmod(path, stat.S_IWRITE)
                function(path)
            shutil.rmtree(clone, onexc=clear_readonly)


def file_chunks(text):
    lines = text.split("\n")
    if lines[-1] == "":
        lines.pop()
    start = 0
    while start < len(lines):
        size = 0
        end = start
        pieces = []
        while end < min(start + 32, len(lines)):
            line = lines[end][:MAX_LINE_CHARS]
            if size + len(line) + 1 > 1400:
                break
            pieces.append(line)
            size += len(line) + 1
            end += 1
        excerpt = "\n".join(pieces)
        if excerpt.strip():
            yield start + 1, end, excerpt
        if end == len(lines):
            break
        start = max(start + 1, end - min(4, (end - start) // 3))


def scan_tree(clone, commit, coverage):
    entries = git("ls-tree", "-rlz", "--full-tree", commit, path=clone).split(b"\0")
    for entry in entries:
        if not entry:
            continue
        meta, name = entry.split(b"\t", 1)
        mode, kind, oid, size = meta.split()
        try:
            path = name.decode("utf-8")
        except UnicodeDecodeError:
            coverage["files_skipped"] += 1
            continue
        parts = PurePosixPath(path).parts
        if (mode not in {b"100644", b"100755"} or kind != b"blob" or int(size) > MAX_FILE_BYTES
                or parts[-1] in LOCKFILES or any(part in SKIP_DIRS for part in parts)
                or parts[-1] == ".env" or parts[-1].startswith(".env.")):
            coverage["files_skipped"] += 1
            continue
        if coverage["files_indexed"] >= MAX_FILES or coverage["chunks"] >= MAX_CHUNKS:
            coverage["truncated"] = True
            break
        blob = git("cat-file", "blob", oid.decode(), path=clone)
        try:
            text = blob.decode("utf-8")
        except UnicodeDecodeError:
            coverage["files_skipped"] += 1
            continue
        if "\0" in text:
            coverage["files_skipped"] += 1
            continue
        chunks = iter(file_chunks(text))
        first = next(chunks, None)
        if first is None:
            coverage["files_skipped"] += 1
            continue
        coverage["files_indexed"] += 1
        if any(len(line) > MAX_LINE_CHARS for line in text.split("\n")):
            coverage["files_with_shortened_lines"] += 1
        for start, end, excerpt in chain((first,), chunks):
            if coverage["chunks"] >= MAX_CHUNKS:
                coverage["truncated"] = True
                return
            coverage["chunks"] += 1
            yield {"path": path, "start_line": start, "end_line": end, "excerpt": excerpt}
