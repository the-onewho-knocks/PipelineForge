package repository

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"strings"
	"time"
)

var (
	ownerPattern    = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9-]{0,38}$`)
	namePattern     = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,100}$`)
	runPattern      = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	revisionPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,99}$`)
)

func ParseURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err == nil && u.Scheme == "https" && strings.EqualFold(u.Host, "github.com") &&
		u.User == nil && u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" && u.RawPath == "" {
		parts := strings.Split(strings.TrimSuffix(strings.TrimPrefix(u.Path, "/"), "/"), "/")
		if len(parts) == 2 {
			name := strings.TrimSuffix(parts[1], ".git")
			if ownerPattern.MatchString(parts[0]) && namePattern.MatchString(name) && name != "." && name != ".." {
				return strings.ToLower(parts[0] + "/" + name), nil
			}
		}
	}
	return "", errors.New("repository_url must be an HTTPS github.com/owner/repository URL")
}

func NewID() string {
	var data [16]byte
	rand.Read(data[:])
	data[6] = data[6]&0x0f | 0x40
	data[8] = data[8]&0x3f | 0x80
	s := hex.EncodeToString(data[:])
	return s[:8] + "-" + s[8:12] + "-" + s[12:16] + "-" + s[16:20] + "-" + s[20:]
}

type Run struct {
	ID           string          `json:"id"`
	Repository   string          `json:"repository"`
	Mode         string          `json:"mode"`
	Revision     string          `json:"revision,omitempty"`
	BaseRevision string          `json:"base_revision,omitempty"`
	MaxPages     int             `json:"max_pages"`
	Status       string          `json:"status"`
	Attempts     int             `json:"attempts"`
	CreatedAt    time.Time       `json:"created_at"`
	StartedAt    *time.Time      `json:"started_at,omitempty"`
	RetryAt      *time.Time      `json:"retry_at,omitempty"`
	LoadedAt     *time.Time      `json:"loaded_at,omitempty"`
	FinishedAt   *time.Time      `json:"finished_at,omitempty"`
	Metadata     json.RawMessage `json:"metadata,omitempty"`
	Coverage     json.RawMessage `json:"coverage,omitempty"`
	Report       json.RawMessage `json:"report,omitempty"`
	Error        *string         `json:"error,omitempty"`
}

func validRevision(value string) bool {
	if value == "" {
		return true
	}
	if !revisionPattern.MatchString(value) || strings.Contains(value, "..") || strings.HasSuffix(value, ".") {
		return false
	}
	for part := range strings.SplitSeq(value, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

type Artifact struct {
	Kind, ID, Title, Body, URL, State, Author, Endpoint string
	Number                                              *int64
	DetailEndpoint                                      *string
	Assigned                                            bool
	Labels                                              []string
	CreatedAt, UpdatedAt, ClosedAt, MergedAt, ReviewAt  *time.Time
	Files                                               []ChangedFile
}

type ChangedFile struct {
	Path      string `json:"filename"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
	Endpoint  string `json:"-"`
}

type Coverage struct {
	Requests           int            `json:"github_requests"`
	Counts             map[string]int `json:"artifact_counts"`
	TruncatedEndpoints []string       `json:"truncated_endpoints"`
	OptionalMissing    []string       `json:"optional_missing"`
	DuplicateArtifacts int            `json:"duplicate_artifacts"`
}
