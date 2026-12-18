package repository

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestParseURL(t *testing.T) {
	got, err := ParseURL(" https://GitHub.com/OctoCat/Hello-World.git/ ")
	if err != nil || got != "octocat/hello-world" {
		t.Fatalf("ParseURL = %q, %v", got, err)
	}
	for _, invalid := range []string{
		"http://github.com/o/r", "https://github.com.evil.example/o/r", "https://github.com:443/o/r",
		"https://someone@github.com/o/r", "https://github.com/o/%2e%2e", "https://github.com/o/r/issues",
		"https://github.com/o/r?q=1", "https://github.com/o/r#readme", "https://github.com/o/..",
	} {
		if _, err := ParseURL(invalid); err == nil {
			t.Errorf("accepted %s", invalid)
		}
	}
}

func TestCollectTracksCoverageAndSourceLineage(t *testing.T) {
	const prefix = "/repos/owner/repo"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, prefix)
		switch path {
		case "":
			io.WriteString(w, `{"id":1,"private":false}`)
		case "/readme":
			io.WriteString(w, `{"name":"README.md","encoding":"base64","content":"SGVsbG8="}`)
		case "/issues":
			w.Header().Set("Link", `<https://api.github.com/resource?page=3>; rel="next"`)
			if r.URL.Query().Get("page") == "1" {
				io.WriteString(w, `[{"id":1,"number":4,"title":"Docs","state":"open","assignees":[{}]},
					{"id":2,"number":5,"pull_request":{}}]`)
			} else {
				io.WriteString(w, `[{"id":1,"number":4},{"id":3,"number":3}]`)
			}
		case "/pulls":
			io.WriteString(w, `[{"id":2,"number":5,"title":"fix: docs","state":"closed","user":{"login":"author"}}]`)
		case "/pulls/5":
			io.WriteString(w, `{"id":2,"number":5,"state":"closed","merged_at":"2020-01-03T00:00:00Z"}`)
		case "/pulls/5/reviews":
			io.WriteString(w, `[
				{"id":10,"user":{"login":"author"},"submitted_at":"2020-01-01T00:00:00Z"},
				{"id":11,"user":{"login":"reviewer"},"submitted_at":"2020-01-02T00:00:00Z"}]`)
		case "/pulls/5/files":
			io.WriteString(w, `[{"filename":"README.md","additions":2}]`)
		case "/commits":
			io.WriteString(w, `[{"sha":"a1","commit":{"message":"fix: docs","committer":{"date":"2020-01-02T00:00:00Z"}}}]`)
		case "/commits/a1":
			io.WriteString(w, `{"files":[{"filename":"README.md","deletions":1}]}`)
		case "/issues/comments":
			io.WriteString(w, `[{"id":42,"issue_url":"https://api.github.com/repos/owner/repo/issues/4","body":"Context"}]`)
		case "/pulls/comments", "/releases", "/labels":
			io.WriteString(w, "[]")
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	raw := make(map[string]bool)
	collector := GitHub{BaseURL: server.URL, Client: server.Client()}
	result, err := collector.Collect(context.Background(), Run{Repository: "owner/repo", MaxPages: 2},
		func(_ context.Context, endpoint string, _ []byte) error {
			raw[endpoint] = true
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	c := result.Coverage
	if c.Counts["issue"] != 2 || c.Counts["pull_request"] != 1 || c.DuplicateArtifacts != 1 ||
		len(c.TruncatedEndpoints) != 1 || c.TruncatedEndpoints[0] != "/issues" || c.Requests != len(raw) {
		t.Fatalf("unexpected coverage: %+v", c)
	}
	for _, row := range result.Artifacts {
		if !raw[row.Endpoint] {
			t.Errorf("missing source page for %+v", row)
		}
		for _, file := range row.Files {
			if !raw[file.Endpoint] {
				t.Errorf("missing source page for file %+v", file)
			}
		}
		switch row.Kind {
		case "readme":
			if row.Body != "Hello" {
				t.Errorf("readme body = %q", row.Body)
			}
		case "pull_request":
			if row.MergedAt == nil || row.ReviewAt == nil || row.ReviewAt.Day() != 2 || len(row.Files) != 1 {
				t.Errorf("missing pull request enrichment: %+v", row)
			}
		case "issue":
			if row.ID == "1" && !row.Assigned {
				t.Error("assigned issue was marked unassigned")
			}
		case "comment":
			if row.Number == nil || *row.Number != 4 {
				t.Errorf("missing comment parent: %+v", row)
			}
		case "commit":
			if row.CreatedAt == nil || len(row.Files) != 1 {
				t.Errorf("missing commit enrichment: %+v", row)
			}
		}
	}
}

func TestCollectRejectsPrivateBeforeStorage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"private":true}`)
	}))
	defer server.Close()
	collector := GitHub{BaseURL: server.URL, Client: server.Client()}
	_, err := collector.Collect(context.Background(), Run{Repository: "owner/private", MaxPages: 1},
		func(_ context.Context, endpoint string, _ []byte) error {
			t.Errorf("persisted private endpoint %s", endpoint)
			return nil
		})
	var githubErr *GitHubError
	if !errors.As(err, &githubErr) || githubErr.Status != http.StatusForbidden || githubErr.Retryable {
		t.Fatalf("expected permanent GitHub 403, got %v", err)
	}
}

func TestGitHubRateLimitDescribesScheduledRetry(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()
	collector := GitHub{BaseURL: server.URL, Client: server.Client()}
	_, err := collector.Collect(context.Background(), Run{Repository: "owner/repo", MaxPages: 1},
		func(context.Context, string, []byte) error { return nil })
	var githubErr *GitHubError
	if !errors.As(err, &githubErr) || !githubErr.RateLimited || !githubErr.Retryable ||
		githubErr.RetryAfter != 2*time.Minute || !strings.Contains(githubErr.Error(), "rate limit") {
		t.Fatalf("expected a retryable rate-limit error, got %v", err)
	}
}
