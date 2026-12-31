package http

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type prReader struct {
	ports.GitHubService
	reads, refreshes int
}

func (s *prReader) GitHubPREvidence(_ context.Context, _ ports.Caller, q ports.GitHubPRQuery) (any, error) {
	if q.Repo != "demo" || q.Number != 42 {
		return nil, &ports.APIError{Code: ports.ErrUsage}
	}
	if q.Refresh {
		s.refreshes++
		return map[string]any{"scope": "targeted"}, nil
	}
	s.reads++
	return map[string]any{"scope": "cached"}, nil
}

func TestPREvidenceHTTPAndMCP(t *testing.T) {
	svc, _ := testBrowserService()
	svc.MCPPath = "/mcp"
	reader := &prReader{}
	svc.Gateway.Backend.GitHub = reader
	entered := make(chan struct{})
	svc.Gateway.Backend.Ingress = reloadIngress{entered: entered, resume: entered}
	h := svc.NewHandler()
	const endpoint = "/api/v1/github/pr-evidence"
	const query = "?repo=demo&number=42"
	const mutation = `{"repo":"demo","number":42,"refresh":true}`
	call := func(name, method, path, body, key, want string) {
		t.Helper()
		req := httptest.NewRequest(method, browserTestOrigin+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+svc.Config.Principals[ports.PrincipalID(name)].Token)
		if method == "POST" {
			req.Header.Set("Content-Type", "application/json")
		}
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		if path == "/mcp" {
			req.Header.Set("Accept", "application/json, text/event-stream")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body.String())
		}
	}
	call("alice", "GET", endpoint+query, "", "", "cached")
	select {
	case <-entered:
		t.Fatal("cached GET started an ingress write")
	default:
	}
	svc.Gateway.Backend.Ingress = nil
	call("bob", "GET", endpoint+query+"&refresh=true", "", "", "USAGE")
	call("alice", "POST", endpoint, mutation, "denied", "FORBIDDEN")
	call("bob", "POST", endpoint, `{"repo":"demo","number":42,"refresh":false}`, "invalid", "USAGE")
	call("bob", "POST", endpoint, mutation, "first", "targeted")
	const mcp = `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"ato_github_pr_evidence","arguments":{"repo":"demo","number":42`
	call("alice", "POST", "/mcp", mcp+`}}}`, "", "cached")
	call("alice", "POST", "/mcp", mcp+`,"refresh":true,"request_id":"key"}}}`, "", "FORBIDDEN")
	call("bob", "POST", "/mcp", mcp+`,"refresh":true,"request_id":"key"}}}`, "", "targeted")
	if reader.reads != 2 || reader.refreshes != 2 {
		t.Fatalf("unexpected calls: %+v", reader)
	}
}
