import re
from collections import Counter
from datetime import timedelta
from statistics import median

BEGINNER = {"good first issue", "first timers only", "beginner", "easy", "starter"}
BLOCKED = {"blocked", "duplicate", "invalid", "wontfix", "won't fix"}
SKILLS = {
    "documentation": r"\b(docs|documentation|readme)\b",
    "testing": r"\b(tests?|testing|pytest|jest)\b",
    "frontend": r"\b(frontend|react|css|ui)\b",
    "database": r"\b(sql|postgresql|database|migration)\b",
    "CI": r"\b(ci|github actions|workflow)\b",
    "Go": r"\b(golang|go modules?)\b",
    "Python": r"\b(python|pytest)\b",
    "JavaScript": r"\b(javascript|typescript|node\.js)\b",
    "API": r"\b(api|rest|graphql)\b",
}


def labels(row):
    return {re.sub(r"[-_]+", " ", label.lower()).strip() for label in row["labels"]}


def rows_of(state, kind):
    return [row for row in state["rows"] if row["kind"] == kind]


def ranked(counter, key, limit=10):
    return [
        {key: name, "count": count}
        for name, count in sorted(counter.items(), key=lambda entry: (-entry[1], entry[0]))[:limit]
    ]


def categories(row):
    names = labels(row)
    matching = {
        "bug": r"\b(bug|regression|defect)\b",
        "enhancement": r"\b(enhancement|feature|proposal)\b",
        "documentation": r"\b(docs|documentation)\b",
        "maintenance": r"\b(maintenance|refactor|chore|dependencies|tests?)\b",
        "support": r"\b(question|support)\b",
    }
    category = [key for key, pattern in matching.items() if any(re.search(pattern, label) for label in names)]
    if category:
        return category
    return [key for key, pattern in matching.items() if re.search(pattern, row["title"], re.I)] or ["uncategorized"]


def assess_issue(row, now):
    names = labels(row)
    text = f"{row['title']} {' '.join(names)} {row['body'][:4000]}"
    skills = [name for name, pattern in SKILLS.items() if re.search(pattern, text, re.I)]
    beginner = bool(names & BEGINNER)
    complex_issue = any(re.search(r"\b(complex|breaking|epic|hard)\b", label) for label in names)
    category = categories(row)
    if complex_issue:
        difficulty, effort = "high", "2+ days"
    elif beginner or category == ["documentation"]:
        difficulty, effort = "low", "1–4 hours"
    elif "bug" in category or "enhancement" in category:
        difficulty, effort = "medium", "4–16 hours"
    else:
        difficulty, effort = "unknown", None
    last_activity = row["updated_at"] or row["created_at"]
    stale = last_activity is not None and now - last_activity >= timedelta(days=90)
    return {
        "number": row["number"], "title": row["title"], "url": row["url"],
        "categories": category, "labels": sorted(names), "stale": stale,
        "difficulty": difficulty, "estimated_effort": effort, "skills": skills,
        "beginner_label": beginner, "assigned": row["assigned"],
    }


def issue_intelligence(state):
    issues = rows_of(state, "issue")
    open_issues = [assess_issue(row, state["as_of"]) for row in issues if row["state"] == "open"]
    areas = Counter(
        label for row in issues for label in labels(row)
        if label not in (BEGINNER | BLOCKED | {"help wanted"})
    )
    return {"issues": {
        "sampled": len(issues), "open": len(open_issues),
        "categories": ranked(Counter(name for row in issues for name in categories(row)), "category"),
        "common_labels": ranked(areas, "label"),
        "stale_open": sum(item["stale"] for item in open_issues),
        "open_issues": open_issues,
    }}


def elapsed_stats(rows, end):
    hours = sorted(
        (row[end] - row["created_at"]).total_seconds() / 3600
        for row in rows if row[end] and row["created_at"] and row[end] >= row["created_at"]
    )
    return {"observations": len(hours), "median_hours": round(median(hours), 2) if hours else None}


def merge_intelligence(state):
    pulls = rows_of(state, "pull_request")
    merged = [row for row in pulls if row["merged_at"]]
    kinds = Counter()
    for row in merged:
        match = re.match(r"^(feat|fix|docs|chore|refactor|test|ci|perf|build|style|revert)(?:\([^)]*\))?!?:", row["title"], re.I)
        kinds[match[1].lower() if match else "other"] += 1
    return {"pull_requests": {
        "sampled": len(pulls), "merged": len(merged),
        "time_to_merge": elapsed_stats(merged, "merged_at"),
        "time_to_first_external_review": elapsed_stats(merged, "first_review_at"),
        "accepted_title_prefixes": ranked(kinds, "prefix", limit=len(kinds)),
        "accepted_labels": ranked(Counter(label for row in merged for label in labels(row)), "label"),
        "frequently_modified_files": state["hotspots"]["pull_request"],
    }}


def rate(numerator, denominator):
    return round(numerator / denominator, 4) if denominator else None


def health(state):
    issues, pulls, commits = [rows_of(state, kind) for kind in ("issue", "pull_request", "commit")]
    closed = sum(row["state"] == "closed" for row in issues)
    decided = sum(row["state"] == "closed" or bool(row["merged_at"]) for row in pulls)
    merged = sum(bool(row["merged_at"]) for row in pulls)
    now = state["as_of"]
    window_start = now - timedelta(days=30)
    commits_30d = sum(bool(row["created_at"] and window_start <= row["created_at"] <= now) for row in commits)
    oldest_commit = min((row["created_at"] for row in commits if row["created_at"]), default=None)
    window_complete = "/commits" not in state["coverage"]["truncated_endpoints"] or (
        oldest_commit is not None and oldest_commit < window_start
    )
    issue_rate, merge_rate = rate(closed, len(issues)), rate(merged, decided)
    components = {"sampled_issue_resolution": issue_rate, "sampled_closed_pr_merge": merge_rate,
                  "commit_activity_30d": min(commits_30d / 12, 1) if window_complete else None}
    measured = [value for value in components.values() if value is not None]
    score = round(100 * sum(measured) / len(measured)) if measured else None
    return {"health": {
        "sampled_issue_resolution_rate": issue_rate, "issues_closed": closed, "issues_sampled": len(issues),
        "sampled_decided_pr_merge_rate": merge_rate, "prs_merged": merged, "prs_decided": decided,
        "sampled_commits_last_30_days": commits_30d, "commit_window_complete": window_complete,
        "sampled_commits_per_week_30d": round(commits_30d * 7 / 30, 2),
        "health_score": score, "score_components": components,
        "score_method": "Mean of available components × 100. Commit activity reaches 1 at 12 commits per 30 days.",
    }}


def change_patterns(state):
    newest = state["as_of"] - timedelta(days=28)
    oldest = newest - timedelta(days=28)
    dates = [row["created_at"] for row in rows_of(state, "commit") if row["created_at"]]
    recent = sum(newest <= dt <= state["as_of"] for dt in dates)
    previous = sum(oldest <= dt < newest for dt in dates)
    complete = "/commits" not in state["coverage"]["truncated_endpoints"] or (bool(dates) and min(dates) < oldest)
    trend = ("rising" if recent > previous else "falling" if recent < previous else "steady") if complete else None
    return {"changes": {
        "sampled_commits_recent_28_days": recent, "sampled_commits_prior_28_days": previous,
        "window_complete": complete, "activity_trend": trend,
        "hotspots": state["hotspots"]["commit"],
        "daily_activity": state["activity"],
    }}


def recommendations(state):
    issues = [
        issue for issue in state["issues"]["open_issues"]
        if not issue["assigned"] and not set(issue["labels"]) & BLOCKED
    ]
    order = {"low": 0, "medium": 1, "unknown": 2, "high": 3}
    issues.sort(key=lambda issue: (
        issue["stale"], order[issue["difficulty"]], not issue["beginner_label"],
        "help wanted" not in issue["labels"], issue["number"] or 0,
    ))
    return {"contributions": {
        "recommendations": issues[:10],
        "method": "Ranks sampled open, unassigned issues by activity, difficulty, and contributor labels. Effort and skills are estimates.",
    }}
