package repository

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCodeWorkerUsesOnlyCodeAgent(t *testing.T) {
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/code/index" {
			t.Errorf("unexpected route %q", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		var payload map[string]string
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || payload["repository"] != "owner/repo" {
			t.Errorf("invalid payload %+v: %v", payload, err)
		}
		_, _ = w.Write([]byte(`{"github_api_requests":0}`))
	}))
	defer agent.Close()

	worker := Worker{Agent: AgentClient{URL: agent.URL, Client: agent.Client()}}
	report, _, err := worker.execute(context.Background(), nil, Run{Mode: "code", Repository: "owner/repo", BaseRevision: "v1"})
	if err != nil || string(report) != `{"github_api_requests":0}` {
		t.Fatalf("code worker returned %s, %v", report, err)
	}
}
