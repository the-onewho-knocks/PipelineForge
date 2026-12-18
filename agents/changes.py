import re
from collections import Counter
from pathlib import PurePosixPath
from urllib.parse import quote

from .git_source import LOCKFILES, git

MAX_CHANGE_DETAILS = 50
HUNK = re.compile(r"^@@ -([0-9]+)(?:,([0-9]+))? \+([0-9]+)(?:,([0-9]+))? @@(.*)$")
SYMBOL = re.compile(r"\b(?:def|class|function|fn|func\s*\([^)]*\)|func|interface|struct)\s+([A-Za-z_$][\w$]*)")
DECLARATION = re.compile(r"^\s*(?:(?:export\s+)?(?:const|let|var|type)\s+([A-Za-z_$][\w$]*)|([A-Z][A-Z_0-9]+)\s*=)")
KINDS = {"A": "added", "D": "deleted", "R": "renamed", "M": "modified", "T": "modified", "C": "added"}


def source_url(repository, commit, path, start=None, end=None):
    fragment = ""
    if start:
        fragment = f"#L{start}" if end is None or start == end else f"#L{start}-L{end}"
    return f"https://github.com/{repository}/blob/{commit}/{quote(path)}{fragment}"


def changeset(clone, base, target):
    fields = git("diff", "--name-status", "-z", "--find-renames", "--no-ext-diff", base, target, "--",
                 path=clone).decode(errors="replace").split("\0")
    fields = iter(fields[:-1])
    for status in fields:
        before = path = next(fields)
        if status.startswith(("R", "C")):
            path = next(fields)
        yield KINDS.get(status[0], "modified"), path, before


def line_totals(clone, base, target):
    fields = git("diff", "--numstat", "-z", "--find-renames", "--no-ext-diff", base, target, "--",
                 path=clone).decode(errors="replace").split("\0")
    fields = iter(fields[:-1])
    results = {}
    for line in fields:
        added, removed, path = line.split("\t", 2)
        if not path:
            next(fields)
            path = next(fields)
        results[path] = (int(added), int(removed)) if added.isdecimal() and removed.isdecimal() else (None, None)
    return results


def hunk_details(clone, base, target, path, before, kind):
    paths = [path] if path == before else [before, path]
    diff = git("diff", "--unified=0", "--no-color", "--no-ext-diff", "--no-textconv", "--find-renames",
               base, target, "--", *paths, path=clone).decode(errors="replace")
    first_range = None
    symbols = set()
    for line in diff.splitlines():
        hunk = HUNK.match(line)
        if hunk and first_range is None:
            start, length = (hunk[1], hunk[2]) if kind == "deleted" else (hunk[3], hunk[4])
            if length != "0" and int(start) > 0:
                first_range = (int(start), int(start) + int(length or 1) - 1)
        if hunk or line.startswith(("+", "-")):
            code = hunk[5] if hunk else line[1:]
            symbols.update(SYMBOL.findall(code))
            declaration = DECLARATION.match(code)
            if declaration:
                symbols.add(declaration[1] or declaration[2])
    return first_range or (None, None), sorted(symbols)[:8]


def is_test(path):
    name = PurePosixPath(path).name.lower()
    directories = {part.lower() for part in PurePosixPath(path).parts[:-1]}
    return bool(directories & {"test", "tests", "__tests__", "spec", "specs"}) or bool(
        re.search(r"(^test_|[._-](test|spec)\.)", name)
    )


def test_subject(path):
    name = PurePosixPath(path).stem.lower()
    return re.sub(r"^test_|[._-](test|spec)$", "", name)


def compare_commits(repository, clone, base, target, base_ref="", target_ref=""):
    changed = list(changeset(clone, base, target))
    totals = line_totals(clone, base, target) if changed else {}
    counts = Counter(kind for kind, _, _ in changed)
    items = []
    for kind, path, before in changed[:MAX_CHANGE_DETAILS]:
        commit = base if kind == "deleted" else target
        added, removed = totals.get(path, (None, None))
        line_range, symbols = hunk_details(clone, base, target, path, before, kind) if added is not None else (
            (None, None), [],
        )
        items.append({
            "kind": kind, "path": path, "previous_path": before if before != path else None,
            "additions": added, "deletions": removed, "symbols": symbols,
            "start_line": line_range[0], "end_line": line_range[1],
            "url": source_url(repository, commit, path, *line_range),
        })

    paths = {path for _, path, _ in changed}
    changed_tests = sorted(path for path in paths if is_test(path))
    subjects = {test_subject(path) for path in paths if not is_test(path)}
    related = []
    if subjects:
        target_paths = git("ls-tree", "-rz", "--name-only", target, path=clone).decode(errors="replace").split("\0")
        for path in target_paths:
            if path not in paths and is_test(path) and test_subject(path) in subjects:
                related.append({"path": path, "url": source_url(repository, target, path)})
    flags = []
    if any(PurePosixPath(path).name in LOCKFILES | {"go.mod", "go.sum", "package.json", "pyproject.toml", "requirements.txt"}
           for path in paths):
        flags.append("Review dependency changes and rebuild the affected components.")
    if any(re.search(r"(^|/)(migrations|alembic)(/|$)", path) for path in paths):
        flags.append("Review database migrations and check upgrade compatibility.")
    if any(path.startswith(".github/workflows/") or PurePosixPath(path).name.startswith(("Dockerfile", "compose."))
           for path in paths):
        flags.append("Review CI or deployment changes and verify the build configuration.")
    if counts["deleted"] or counts["renamed"]:
        flags.append("Check callers and documentation for deleted or renamed paths.")
    return {
        "base_commit": base, "target_commit": target, "base_ref": base_ref, "target_ref": target_ref,
        "files_changed": len(changed), "counts": dict(counts), "files": items,
        "details_truncated": len(changed) > MAX_CHANGE_DETAILS,
        "additions": sum(a for a, _ in totals.values() if a is not None),
        "deletions": sum(d for _, d in totals.values() if d is not None),
        "changed_tests": changed_tests[:20], "changed_test_count": len(changed_tests),
        "related_tests": related[:20], "review_flags": flags,
        "compare_url": f"https://github.com/{repository}/compare/{base}..{target}",
    }
