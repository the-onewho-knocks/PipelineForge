"use strict";

const $ = (id) => document.getElementById(id);
const number = new Intl.NumberFormat();
const percent = new Intl.NumberFormat(undefined, { style: "percent", maximumFractionDigits: 1 });
const date = new Intl.DateTimeFormat(undefined, { dateStyle: "medium", timeStyle: "short" });
const runID = /^[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}$/;
const statusName = { queued: "Queued", running: "Running", completed: "Completed", failed: "Failed", removing: "Removing" };
let selectedRun = null;
let snapshot = null;
let currentView = "overview";
let selection = 0;
let pollTimer;

function element(tag, className, text) {
  const node = document.createElement(tag);
  if (className) node.className = className;
  if (text != null) node.textContent = text;
  return node;
}

function display(value, formatter = number) {
  return Number.isFinite(value) ? formatter.format(value) : "—";
}

function titleCase(value) {
  return String(value ?? "").replace(/_/g, " ").replace(/^./, (letter) => letter.toUpperCase());
}

function sourceLink(url, title) {
  try {
    const target = new URL(url);
    if (target.protocol !== "https:" || target.host !== "github.com") return element("strong", "", title);
    const link = element("a", "", title);
    link.href = target.href;
    link.target = "_blank";
    link.rel = "noopener noreferrer";
    return link;
  } catch {
    return element("strong", "", title);
  }
}

async function api(path, payload, method = payload === undefined ? "GET" : "POST") {
  const response = await fetch(path, payload === undefined ? { method } : {
    method,
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(payload),
  });
  const value = await response.json().catch(() => ({}));
  if (!response.ok) throw new Error(value.error || `The API returned HTTP ${response.status}.`);
  return value;
}

function runLocation(id) {
  return `/?run=${encodeURIComponent(id)}`;
}

function statusMessage(run) {
  switch (run.status) {
    case "queued": {
      if (!run.attempts) return "Queued. The worker will start collecting data shortly.";
      const retryAt = new Date(run.retry_at || "");
      const retry = retryAt.getTime() > Date.now() ? ` after ${date.format(retryAt)}` : " shortly";
      return `${run.error || "The last attempt failed"}. The worker will retry automatically${retry}.`;
    }
    case "running":
      if (run.mode === "code") return "Cloning or fetching the repository and indexing source files in Redis.";
      return run.loaded_at ? "PostgreSQL load complete. LangGraph is generating insights and indexing sources." : "Collecting GitHub pages and loading the PostgreSQL snapshot.";
    case "failed":
      return `${run.error || "Analysis failed"}. Submit the repository again to start a new run.`;
    case "removing":
      return "This snapshot is unavailable during removal. Use Remove repo to retry an incomplete removal.";
    default:
      return "";
  }
}

function renderRun(run) {
  snapshot = run;
  const completed = run.status === "completed" && run.report;
  const time = new Date(run.loaded_at || run.created_at);
  const timestamp = Number.isNaN(time.getTime()) ? "" : ` · ${date.format(time)}`;
  $("run-title").textContent = run.repository;
  $("run-caption").textContent = run.mode === "code"
    ? `Code search${run.report?.commit ? ` · Commit ${run.report.commit.slice(0, 10)}` : ""}${timestamp}`
    : `${run.max_pages} ${run.max_pages === 1 ? "page" : "pages"} per endpoint${timestamp}`;
  $("run-badge").textContent = statusName[run.status] || titleCase(run.status);
  $("run-badge").dataset.status = run.status;
  $("raw-report").href = `/v1/runs/${run.id}`;
  $("raw-report").hidden = false;
  $("remove-repo").hidden = run.mode !== "code";
  $("question").placeholder = run.mode === "code" ? "Where does the game loop run?" : "What discussions mention authentication?";
  $("onboarding-questions").hidden = run.mode !== "code";
  for (const tab of document.querySelectorAll(".activity-view")) tab.hidden = run.mode === "code";
  for (const tab of document.querySelectorAll(".code-view")) tab.hidden = run.mode !== "code";
  $("run-progress").hidden = Boolean(completed);
  $("run-progress").textContent = statusMessage(run);
  $("report").hidden = !completed;
  if (completed) showView(currentView);
}

async function poll(id, token, reveal = false) {
  try {
    const run = await api(`/v1/runs/${id}`);
    if (token !== selection) return;
    renderRun(run);
    if (reveal) $("run").scrollIntoView({ block: "start" });
    if (run.status === "queued" || run.status === "running") {
      pollTimer = setTimeout(() => poll(id, token), 2500);
    }
  } catch (error) {
    if (token !== selection) return;
    $("run-badge").textContent = "Unavailable";
    $("run-badge").dataset.status = "failed";
    $("run-progress").hidden = false;
    $("run-progress").textContent = error.message;
  }
}

function openRun(id, initial = null, navigate = true) {
  clearTimeout(pollTimer);
  const token = ++selection;
  selectedRun = runID.test(id || "") ? id : null;
  snapshot = null;
  currentView = "overview";
  $("answer").replaceChildren();
  $("ask-form").reset();
  $("ask-button").disabled = false;
  $("remove-repo").disabled = false;
  $("remove-repo").hidden = true;
  $("run-notice").hidden = true;
  $("run").hidden = !selectedRun;
  $("report").hidden = true;
  if (!selectedRun) return;
  if (navigate && location.search !== `?run=${id}`) window.history.pushState({}, "", runLocation(id));
  $("run-title").textContent = "Loading analysis";
  $("run-caption").textContent = id;
  $("run-badge").textContent = "";
  $("run-progress").hidden = false;
  $("run-progress").textContent = "Loading the run from PostgreSQL…";
  $("raw-report").hidden = true;
  if (initial) {
    renderRun(initial);
  }
  if (navigate) $("run").scrollIntoView({ block: "start" });
  poll(id, token, !navigate);
}

function stats(values) {
  const grid = element("div", "stats");
  for (const [name, value] of values) {
    const card = element("div", "stat");
    card.append(element("span", "", name), element("strong", "", value));
    grid.append(card);
  }
  return grid;
}

function metricList(values, empty = "No data in this snapshot.") {
  if (!values.length) return element("p", "muted", empty);
  const list = element("ul", "detail-list");
  for (const [key, value] of values) {
    const row = element("li");
    row.append(element("span", "", key), element("b", "", value));
    list.append(row);
  }
  return list;
}

function detailCard(title, contents) {
  const card = element("section", "detail-card");
  card.append(element("h3", "", title), ...contents);
  return card;
}

function ranked(rows, key, value = "count", limit = 6) {
  return (rows || []).slice(0, limit).map((row) => [row[key], display(row[value])]);
}

function overview(report) {
  const health = report.health || {};
  const issues = report.issues || {};
  const pulls = report.pull_requests || {};
  const changes = report.changes || {};
  const dashboard = element("div");
  dashboard.append(stats([
    ["Health score", Number.isFinite(health.health_score) ? `${display(health.health_score)}/100` : "—"],
    ["Sampled issue resolution", display(health.sampled_issue_resolution_rate, percent)],
    ["Sampled decided PRs merged", display(health.sampled_decided_pr_merge_rate, percent)],
    ["Sampled commits · 30 days", display(health.sampled_commits_last_30_days)],
  ]));
  const medianHours = (metric) => Number.isFinite(metric?.median_hours) ? `${display(metric.median_hours)} h` : "—";
  const grid = element("div", "details-grid");
  const chart = element("div", "trend-chart");
  const counts = [
    ["Prior 28 days", changes.sampled_commits_prior_28_days],
    ["Recent 28 days", changes.sampled_commits_recent_28_days],
  ];
  if (counts.every(([, count]) => Number.isFinite(count))) {
    const max = Math.max(1, ...counts.map(([, count]) => count));
    for (const [label, count] of counts) {
      const cell = element("div");
      const meter = element("meter");
      meter.max = max;
      meter.value = count;
      meter.setAttribute("aria-label", `${label}: ${display(count)} commits`);
      cell.append(meter, element("span", "", `${label} · ${display(count)}`));
      chart.append(cell);
    }
  }
  grid.append(
    detailCard("Issue intelligence", [
      metricList([["Open in snapshot", display(issues.open)], ["Stale and open", display(issues.stale_open)], ...ranked(issues.categories, "category")]),
    ]),
    detailCard("PR intelligence", [
      metricList([
        ["Merged in snapshot", display(pulls.merged)], ["Median time to merge", medianHours(pulls.time_to_merge)],
        ["Median time to first review", medianHours(pulls.time_to_first_external_review)],
        ...ranked(pulls.accepted_labels, "label", "count", 3),
      ]),
    ]),
    detailCard("Commit activity", [
      element("p", "muted", changes.window_complete ? `Trend: ${changes.activity_trend || "unavailable"}.` : "The sample does not cover both commit windows."),
      chart,
      metricList(ranked(changes.hotspots, "path", "changes"), "No commit hotspots in this snapshot."),
    ]),
    detailCard("Files changed in merged PRs", [metricList(ranked(pulls.frequently_modified_files, "path", "changes"))]),
  );
  dashboard.append(grid);
  return dashboard;
}

function contributions(report) {
  const result = element("div");
  result.append(element("h3", "", "Recommended issues"));
  const items = report.contributions?.recommendations || [];
  if (!items.length) {
    result.append(element("p", "muted", "No unassigned issues matched the recommendation rules in this snapshot."));
    return result;
  }
  const list = element("ol", "result-list");
  for (const issue of items) {
    const row = element("li");
    const tags = element("div", "tag-list");
    tags.append(element("span", `tag ${issue.difficulty || ""}`, `${titleCase(issue.difficulty)} difficulty`));
    for (const tag of [issue.estimated_effort, issue.beginner_label && "Beginner label", issue.stale && "Stale", ...(issue.skills || [])]) {
      if (tag) tags.append(element("span", "tag", tag));
    }
    row.append(sourceLink(issue.url, `#${issue.number ?? "?"} ${issue.title}`), tags);
    list.append(row);
  }
  result.append(list, element("p", "muted", report.contributions.method));
  return result;
}

function codeOverview(report) {
  const wrapper = element("div");
  wrapper.append(stats([
    ["Files indexed", display(report.files_indexed)],
    ["Searchable chunks", display(report.chunks)],
    ["New embeddings", display(report.embeddings_generated)],
    ["Embeddings reused", display(report.embeddings_reused ?? report.chunks - report.embeddings_generated)],
  ]));
  const grid = element("div", "details-grid");
  const link = sourceLink(`https://github.com/${report.repository}/tree/${report.commit}`, report.commit?.slice(0, 12) || "View source");
  grid.append(
    detailCard("Indexed commit", [link, element("p", "muted", report.reused_snapshot
      ? "Reused the Redis index for this commit." : "Code and citations are pinned to this Git commit."),
      element("p", "muted", `${display(report.github_api_requests)} GitHub REST API requests`)]),
    detailCard("Index coverage", [metricList([
      ["Embedding model", report.embedding_model],
      ["Files skipped", display(report.files_skipped)],
      ["Files with shortened lines", display(report.files_with_shortened_lines)],
      ["Reached a collection cap", report.truncated ? "Yes" : "No"],
    ])]),
  );
  wrapper.append(grid);
  return wrapper;
}

function revisionLabel(label, commit) {
  return label && label !== commit ? `${label} · ${commit.slice(0, 10)}` : commit.slice(0, 10);
}

function changeReport(report) {
  const section = element("section", "change-report");
  const comparison = report.comparison;
  if (!comparison) {
    section.append(element("h3", "", "This snapshot has no baseline"),
      element("p", "muted", "Start another analysis to compare this repository with its previous snapshot, or choose a base commit or tag."));
    return section;
  }

  const header = element("div", "comparison-header");
  const revisions = element("div");
  revisions.append(element("h3", "", "Commit comparison"), element("p", "muted",
    `${revisionLabel(comparison.base_ref, comparison.base_commit)} → ${revisionLabel(comparison.target_ref, comparison.target_commit)}`));
  header.append(revisions, sourceLink(comparison.compare_url, "Open GitHub comparison ↗"));
  section.append(header, stats([
    ["Files changed", display(comparison.files_changed)],
    ["Lines added", display(comparison.additions)],
    ["Lines removed", display(comparison.deletions)],
    ["Test files changed", display(comparison.changed_test_count)],
  ]));

  if (!comparison.files_changed) {
    section.append(element("p", "muted", "The base and target have identical tracked files."));
    return section;
  }

  const grid = element("div", "details-grid");
  const flags = comparison.review_flags?.length
    ? endpointList(comparison.review_flags) : element("p", "muted", "No dependency, migration, deployment, or path removal flags.");
  const tests = element("div");
  tests.append(element("p", "muted", "PipelineForge identifies test files by path and filename."));
  if (comparison.changed_tests?.length) {
    tests.append(element("h4", "", "Changed tests"), endpointList(comparison.changed_tests));
  }
  if (comparison.related_tests?.length) {
    const list = element("ul", "related-tests");
    for (const test of comparison.related_tests) {
      const row = element("li");
      row.append(sourceLink(test.url, test.path));
      list.append(row);
    }
    tests.append(element("h4", "", "Related tests by filename"), list);
  }
  if (!comparison.changed_tests?.length && !comparison.related_tests?.length) {
    tests.append(element("p", "muted", "No changed or filename-matched tests surfaced for this comparison."));
  }
  grid.append(detailCard("Release review", [flags]), detailCard("Tests to review", [tests]));
  section.append(grid, element("h3", "changed-heading", "Changed files"));
  const files = element("ul", "result-list");
  for (const file of comparison.files || []) {
    const row = element("li", "changed-file");
    const lines = file.start_line ? `:${file.start_line}${file.end_line > file.start_line ? `–${file.end_line}` : ""}` : "";
    const body = element("div", "changed-file-body");
    body.append(sourceLink(file.url, `${file.path}${lines}`));
    if (file.previous_path) body.append(element("p", "muted", `Previously ${file.previous_path}`));
    if (file.symbols?.length) body.append(element("p", "muted", `Detected symbols · ${file.symbols.join(", ")}`));
    const labels = element("div", "changed-file-labels");
    labels.append(element("span", `tag ${file.kind}`, titleCase(file.kind)));
    if (Number.isFinite(file.additions)) {
      labels.append(element("span", "line-additions", `+${file.additions}`),
        element("span", "line-deletions", `−${file.deletions}`));
    }
    row.append(body, labels);
    files.append(row);
  }
  section.append(files);
  if (comparison.details_truncated) section.append(element("p", "muted", "The list shows the first 50 changed files. Totals include the full comparison."));
  return section;
}

function endpointList(items, empty) {
  if (!items?.length) return element("p", "muted", empty);
  const list = element("ul", "endpoint-list");
  for (const item of items) list.append(element("li", "", item));
  return list;
}

function coverage(run) {
  const data = run.coverage || {};
  const knowledge = run.report.knowledge || {};
  const wrapper = element("div");
  wrapper.append(stats([
    ["GitHub requests", display(data.github_requests)],
    ["Artifacts loaded", display(Object.values(data.artifact_counts || {}).reduce((total, value) => total + value, 0))],
    ["Duplicate artifacts", display(data.duplicate_artifacts)],
    ["Embeddings", display(knowledge.embeddings)],
  ]));
  const counts = (values) => Object.entries(values || {}).sort().map(([kind, count]) => [titleCase(kind), display(count)]);
  const grid = element("div", "details-grid");
  grid.append(
    detailCard("PostgreSQL records", [metricList(counts(data.artifact_counts))]),
    detailCard("Qdrant index", [element("p", "muted", knowledge.embedding_model), metricList(counts(knowledge.artifacts_indexed))]),
    detailCard("Endpoints capped", [endpointList(data.truncated_endpoints, "No endpoint reported more pages than the selected depth.")]),
    detailCard("Optional data unavailable", [endpointList(data.optional_missing, "All supported optional sources were available.")]),
  );
  wrapper.append(grid);
  return wrapper;
}

function showView(view) {
  if (!snapshot?.report) return;
  currentView = view;
  for (const button of document.querySelectorAll("[data-view]")) {
    button.setAttribute("aria-pressed", String(button.dataset.view === view));
  }
  $("ask").hidden = view !== "ask";
  $("report-content").hidden = view === "ask";
  if (view === "overview") $("report-content").replaceChildren(
    snapshot.mode === "code" ? codeOverview(snapshot.report) : overview(snapshot.report),
  );
  if (view === "contribute") $("report-content").replaceChildren(contributions(snapshot.report));
  if (view === "coverage") $("report-content").replaceChildren(coverage(snapshot));
  if (view === "changes") $("report-content").replaceChildren(changeReport(snapshot.report));
}

$("analyze-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  $("submit").disabled = true;
  $("input-error").hidden = true;
  try {
    const mode = $("analysis-mode").value;
    const run = await api("/v1/runs", {
      repository_url: $("repo-url").value.trim(),
      mode,
      ...(mode === "activity" ? { max_pages: Number($("max-pages").value) } : {
        revision: $("target-revision").value.trim(),
        base_revision: $("base-revision").value.trim(),
      }),
    });
    openRun(run.id, run);
  } catch (error) {
    $("input-error").textContent = error.message;
    $("input-error").hidden = false;
  } finally {
    $("submit").disabled = false;
  }
});

$("analysis-mode").addEventListener("change", () => {
  $("depth-field").hidden = $("analysis-mode").value !== "activity";
  $("revision-options").hidden = $("analysis-mode").value !== "code";
});

$("remove-repo").addEventListener("click", () => {
  if (snapshot?.mode !== "code") return;
  $("remove-name").textContent = snapshot.repository;
  $("remove-dialog").returnValue = "cancel";
  $("remove-dialog").showModal();
});

$("remove-dialog").addEventListener("close", async () => {
  if ($("remove-dialog").returnValue !== "remove" || snapshot?.mode !== "code") return;
  const { id, repository } = snapshot;
  const token = selection;
  $("remove-repo").disabled = true;
  $("run-notice").hidden = false;
  $("run-notice").dataset.kind = "progress";
  $("run-notice").textContent = "Removing repository data…";
  try {
    await api(`/v1/runs/${id}/repository`, undefined, "DELETE");
    if (token !== selection) return;
    openRun(null);
    window.history.replaceState({}, "", "/");
    $("run").hidden = false;
    $("run-title").textContent = repository;
    $("run-caption").textContent = "Local repository removed";
    $("run-badge").textContent = "";
    $("raw-report").hidden = true;
    $("run-progress").hidden = true;
    $("run-notice").textContent = "The clone, Redis index, and code analysis history were removed.";
    $("run-notice").hidden = false;
  } catch (error) {
    if (token !== selection) return;
    $("run-notice").dataset.kind = "error";
    $("run-notice").textContent = error.message;
  } finally {
    if (selectedRun === id) $("remove-repo").disabled = false;
  }
});

for (const button of document.querySelectorAll("[data-repo]")) {
  button.addEventListener("click", () => {
    $("repo-url").value = `https://github.com/${button.dataset.repo}`;
    $("repo-url").focus();
  });
}
for (const button of document.querySelectorAll("[data-view]")) {
  button.addEventListener("click", () => showView(button.dataset.view));
}
for (const button of document.querySelectorAll("[data-question]")) {
  button.addEventListener("click", () => {
    $("question").value = button.dataset.question;
    $("question").focus();
  });
}

$("ask-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  if (snapshot?.status !== "completed") return;
  const question = $("question").value.trim();
  if (!question) {
    $("answer").replaceChildren(element("p", "error", "Enter a question about the repository."));
    return;
  }
  const token = selection;
  $("ask-button").disabled = true;
  $("answer").replaceChildren(element("p", "muted", "Searching the repository index…"));
  try {
    const result = await api(`/v1/runs/${selectedRun}/query`, { question });
    if (token !== selection) return;
    const sources = result.sources || [];
    const message = result.answer || (result.mode === "retrieval"
      ? "Matching excerpts from the repository."
      : "The index did not contain enough evidence to answer this question.");
    const status = element("p", result.answer ? "generated" : "muted", message);
    const list = element("ol", "result-list");
    for (const source of sources) {
      const row = element("li");
      const label = source.path && source.start_line
        ? `${source.path}:${source.start_line}${source.end_line === source.start_line ? "" : `–${source.end_line}`}`
        : source.title || titleCase(source.kind);
      row.append(sourceLink(source.url, `[${source.id}] ${label}`),
        source.kind === "code" ? element("pre", "code-excerpt", source.excerpt) : element("p", "muted excerpt", source.excerpt));
      list.append(row);
    }
    $("answer").replaceChildren(status, list);
  } catch (error) {
    if (token === selection) $("answer").replaceChildren(element("p", "error", error.message));
  } finally {
    if (token === selection) $("ask-button").disabled = false;
  }
});

function restoreRun() {
  openRun(new URLSearchParams(location.search).get("run"), null, false);
}
window.addEventListener("popstate", restoreRun);
restoreRun();
api("/healthz").then(() => {
  $("connection").dataset.state = "ok";
  $("connection").lastElementChild.textContent = "API online";
}).catch(() => {
  $("connection").dataset.state = "error";
  $("connection").lastElementChild.textContent = "API unavailable";
});
