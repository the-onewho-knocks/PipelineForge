package repository

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const githubPageSize = 10

type GitHub struct {
	BaseURL string
	Token   string
	Client  *http.Client
}

func NewGitHub(token string) *GitHub {
	return &GitHub{BaseURL: "https://api.github.com", Token: token, Client: &http.Client{
		Timeout: 35 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if req.URL.Scheme != "https" || req.URL.Host != "api.github.com" || len(via) >= 5 {
				return http.ErrUseLastResponse
			}
			return nil
		},
	}}
}

type GitHubError struct {
	Status      int
	Retryable   bool
	RetryAfter  time.Duration
	RateLimited bool
}

func (e *GitHubError) Error() string {
	if e.RateLimited {
		return fmt.Sprintf("GitHub API rate limit reached (HTTP %d)", e.Status)
	}
	return fmt.Sprintf("GitHub returned HTTP %d", e.Status)
}

type githubItem struct {
	ID             int64                   `json:"id"`
	SHA            string                  `json:"sha"`
	Number         int64                   `json:"number"`
	Title          string                  `json:"title"`
	Name           string                  `json:"name"`
	Tag            string                  `json:"tag_name"`
	Body           string                  `json:"body"`
	Description    string                  `json:"description"`
	HTMLURL        string                  `json:"html_url"`
	State          string                  `json:"state"`
	Content        string                  `json:"content"`
	Encoding       string                  `json:"encoding"`
	IssueURL       string                  `json:"issue_url"`
	PullRequestURL string                  `json:"pull_request_url"`
	PullRequest    *struct{}               `json:"pull_request"`
	User           struct{ Login string }  `json:"user"`
	Author         struct{ Login string }  `json:"author"`
	Labels         []struct{ Name string } `json:"labels"`
	Assignees      []struct{}              `json:"assignees"`
	CreatedAt      *time.Time              `json:"created_at"`
	UpdatedAt      *time.Time              `json:"updated_at"`
	ClosedAt       *time.Time              `json:"closed_at"`
	MergedAt       *time.Time              `json:"merged_at"`
	SubmittedAt    *time.Time              `json:"submitted_at"`
	PublishedAt    *time.Time              `json:"published_at"`
	Commit         struct {
		Message   string
		Committer struct{ Date *time.Time }
	} `json:"commit"`
	Files []ChangedFile `json:"files"`
}

type extracted struct {
	Metadata  json.RawMessage
	Artifacts []Artifact
	Coverage  Coverage
}

type extraction struct {
	github  *GitHub
	ctx     context.Context
	base    string
	limit   int
	saveRaw func(context.Context, string, []byte) error
	result  extracted
	seen    map[[2]string]bool
}

func (g *GitHub) Collect(ctx context.Context, run Run, saveRaw func(context.Context, string, []byte) error) (extracted, error) {
	e := &extraction{github: g, ctx: ctx, base: "/repos/" + run.Repository, limit: run.MaxPages,
		saveRaw: saveRaw, seen: make(map[[2]string]bool)}
	e.result.Coverage = Coverage{Counts: make(map[string]int), TruncatedEndpoints: []string{}, OptionalMissing: []string{}}
	if _, err := e.get("", "", &e.result.Metadata); err != nil {
		return extracted{}, err
	}
	var readme githubItem
	if _, err := e.get("/readme", "", &readme); err != nil {
		var apiErr *GitHubError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
			return extracted{}, err
		}
		e.result.Coverage.OptionalMissing = append(e.result.Coverage.OptionalMissing, "readme")
	} else {
		if readme.Encoding == "base64" {
			body, err := base64.StdEncoding.DecodeString(readme.Content)
			if err != nil {
				return extracted{}, fmt.Errorf("decode README: %w", err)
			}
			readme.Body = string(body)
		} else {
			e.result.Coverage.OptionalMissing = append(e.result.Coverage.OptionalMissing, "readme_text")
		}
		if err := e.add("readme", e.base+"/readme", readme); err != nil {
			return extracted{}, err
		}
	}

	sources := []struct{ kind, path, params string }{
		{"issue", "/issues", "state=all&sort=updated&direction=desc"},
		{"pull_request", "/pulls", "state=all&sort=updated&direction=desc"},
		{"comment", "/issues/comments", "sort=updated&direction=desc"},
		{"review_comment", "/pulls/comments", "sort=updated&direction=desc"},
		{"commit", "/commits", ""},
		{"release", "/releases", ""},
		{"label", "/labels", ""},
	}
	for _, source := range sources {
		size := githubPageSize
		if source.kind == "issue" || source.kind == "comment" || source.kind == "review_comment" {
			size = 30
		}
		err := e.pages(source.path, source.params, size, func(endpoint string, items []githubItem) error {
			for _, item := range items {
				if source.kind == "issue" && item.PullRequest != nil {
					continue
				}
				if err := e.add(source.kind, endpoint, item); err != nil {
					return err
				}
			}
			return nil
		})
		var apiErr *GitHubError
		if source.kind == "commit" && errors.As(err, &apiErr) && apiErr.Status == http.StatusConflict {
			e.result.Coverage.OptionalMissing = append(e.result.Coverage.OptionalMissing, "commit_history")
			continue
		}
		if err != nil {
			return extracted{}, err
		}
	}
	return e.result, nil
}

func (e *extraction) get(path, query string, target any) (bool, error) {
	endpoint := e.base + path
	if query != "" {
		endpoint += "?" + query
	}
	req, err := http.NewRequestWithContext(e.ctx, http.MethodGet, e.github.BaseURL+endpoint, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "PipelineForge")
	if e.github.Token != "" {
		req.Header.Set("Authorization", "Bearer "+e.github.Token)
	}
	e.result.Coverage.Requests++
	resp, err := e.github.Client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		wait, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
		remaining := resp.Header.Get("X-RateLimit-Remaining")
		secondaryLimit := false
		if resp.StatusCode == http.StatusForbidden {
			errorBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			secondaryLimit = strings.Contains(strings.ToLower(string(errorBody)), "secondary rate limit")
		}
		limited := resp.StatusCode == http.StatusTooManyRequests ||
			(resp.StatusCode == http.StatusForbidden && (remaining == "0" || wait > 0 || secondaryLimit))
		delay := time.Duration(wait) * time.Second
		if limited && remaining == "0" {
			reset, _ := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64)
			delay = max(delay, time.Until(time.Unix(reset, 0)))
		}
		if limited {
			delay = max(delay, time.Minute)
		}
		return false, &GitHubError{
			Status: resp.StatusCode, Retryable: limited || resp.StatusCode >= 500,
			RetryAfter: delay, RateLimited: limited,
		}
	}
	const maxResponse = 8 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return false, err
	}
	if len(body) > maxResponse {
		return false, fmt.Errorf("GitHub response exceeds maximum size for %s", path)
	}
	if err := json.Unmarshal(body, target); err != nil {
		return false, fmt.Errorf("decode %s: %w", path, err)
	}
	if path == "" {
		var metadata struct {
			Private bool `json:"private"`
		}
		if err := json.Unmarshal(body, &metadata); err != nil {
			return false, err
		}
		if metadata.Private {
			return false, &GitHubError{Status: http.StatusForbidden}
		}
	}
	if err := e.saveRaw(e.ctx, endpoint, body); err != nil {
		return false, err
	}
	return strings.Contains(resp.Header.Get("Link"), `rel="next"`), nil
}

func (e *extraction) pages(path, params string, size int, consume func(string, []githubItem) error) error {
	for page := 1; page <= e.limit; page++ {
		query := pageQuery(params, page, size)
		var items []githubItem
		more, err := e.get(path, query, &items)
		if err != nil {
			return err
		}
		if err := consume(e.base+path+"?"+query, items); err != nil {
			return err
		}
		if !more {
			return nil
		}
	}
	e.result.Coverage.TruncatedEndpoints = append(e.result.Coverage.TruncatedEndpoints, path)
	return nil
}

func pageQuery(params string, page, size int) string {
	if params != "" {
		params += "&"
	}
	return fmt.Sprintf("%sper_page=%d&page=%d", params, size, page)
}

func (e *extraction) add(kind, endpoint string, item githubItem) error {
	id := strconv.FormatInt(item.ID, 10)
	switch kind {
	case "readme":
		id = "default"
	case "commit":
		id = item.SHA
	default:
		if item.ID == 0 {
			return fmt.Errorf("missing GitHub ID for %s", kind)
		}
	}
	if id == "" {
		return fmt.Errorf("missing GitHub ID for %s", kind)
	}
	key := [2]string{kind, id}
	if e.seen[key] {
		e.result.Coverage.DuplicateArtifacts++
		return nil
	}
	e.seen[key] = true

	a := Artifact{Kind: kind, ID: id, Endpoint: endpoint, Title: item.Title, Body: item.Body,
		URL: item.HTMLURL, State: strings.ToLower(item.State), Author: item.User.Login, Assigned: len(item.Assignees) > 0,
		CreatedAt: item.CreatedAt, UpdatedAt: item.UpdatedAt, ClosedAt: item.ClosedAt, Labels: []string{}}
	number := item.Number
	for _, label := range item.Labels {
		a.Labels = append(a.Labels, label.Name)
	}
	switch kind {
	case "readme":
		a.Title = item.Name
	case "comment", "review_comment":
		parent := item.IssueURL
		if kind == "review_comment" {
			parent = item.PullRequestURL
		}
		number, _ = strconv.ParseInt(parent[strings.LastIndex(parent, "/")+1:], 10, 64)
		a.Title = fmt.Sprintf("%s on #%d", strings.ReplaceAll(kind, "_", " "), number)
	case "review":
		a.CreatedAt = item.SubmittedAt
		a.Title = fmt.Sprintf("Review on #%d", number)
	case "label":
		a.Title, a.Body = item.Name, item.Description
		a.URL = "https://github.com/" + strings.TrimPrefix(e.base, "/repos/") + "/labels/" + url.PathEscape(item.Name)
	case "release":
		a.Author = item.Author.Login
		if item.PublishedAt != nil {
			a.CreatedAt = item.PublishedAt
		}
		a.Title = strings.TrimSpace(item.Tag + " " + item.Name)
	case "commit":
		a.Author, a.CreatedAt = item.Author.Login, item.Commit.Committer.Date
		a.Title, _, _ = strings.Cut(item.Commit.Message, "\n")
		a.Body = item.Commit.Message
		if err := e.commitFiles(&a); err != nil {
			return err
		}
	case "pull_request":
		if err := e.pullDetails(&a, number); err != nil {
			return err
		}
	}
	if number > 0 {
		a.Number = &number
	}
	a.Title, a.Body = cleanText(a.Title), cleanText(a.Body)
	e.result.Artifacts = append(e.result.Artifacts, a)
	e.result.Coverage.Counts[kind]++
	return nil
}

func cleanText(value string) string {
	if !utf8.ValidString(value) {
		value = strings.ToValidUTF8(value, "�")
	}
	return strings.ReplaceAll(value, "\x00", " ")
}

func (e *extraction) pullDetails(a *Artifact, number int64) error {
	if number <= 0 {
		return errors.New("pull request missing number")
	}
	path := "/pulls/" + strconv.FormatInt(number, 10)
	var details githubItem
	if _, err := e.get(path, "", &details); err != nil {
		return err
	}
	detailEndpoint := e.base + path
	a.DetailEndpoint = &detailEndpoint
	a.MergedAt, a.ClosedAt, a.State = details.MergedAt, details.ClosedAt, details.State
	if err := e.pages(path+"/reviews", "", 100, func(endpoint string, reviews []githubItem) error {
		for _, review := range reviews {
			if review.SubmittedAt == nil {
				continue
			}
			if !strings.EqualFold(review.User.Login, a.Author) &&
				(a.MergedAt == nil || !review.SubmittedAt.After(*a.MergedAt)) &&
				(a.ReviewAt == nil || review.SubmittedAt.Before(*a.ReviewAt)) {
				a.ReviewAt = review.SubmittedAt
			}
			review.Number = number
			if err := e.add("review", endpoint, review); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if a.MergedAt == nil {
		return nil
	}
	for page := 1; page <= e.limit; page++ {
		var files []ChangedFile
		query := pageQuery("", page, 100)
		more, err := e.get(path+"/files", query, &files)
		if err != nil {
			return err
		}
		addFiles(a, files, e.base+path+"/files?"+query)
		if !more {
			return nil
		}
	}
	e.result.Coverage.TruncatedEndpoints = append(e.result.Coverage.TruncatedEndpoints, path+"/files")
	return nil
}

func (e *extraction) commitFiles(a *Artifact) error {
	path := "/commits/" + url.PathEscape(a.ID)
	for page := 1; page <= e.limit; page++ {
		var detail githubItem
		query := pageQuery("", page, 100)
		more, err := e.get(path, query, &detail)
		if err != nil {
			return err
		}
		addFiles(a, detail.Files, e.base+path+"?"+query)
		if !more {
			return nil
		}
	}
	e.result.Coverage.TruncatedEndpoints = append(e.result.Coverage.TruncatedEndpoints, path)
	return nil
}

func addFiles(artifact *Artifact, files []ChangedFile, endpoint string) {
	for _, file := range files {
		file.Endpoint = endpoint
		artifact.Files = append(artifact.Files, file)
	}
}
