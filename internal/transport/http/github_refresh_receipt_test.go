package http_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/github"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	rest "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
)

type refreshTransport func(*http.Request) (*http.Response, error)

func (f refreshTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestPRRefreshReceipts(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	for _, k := range []string{"HOME", "ATO_HOME", "CODEX_HOME"} {
		t.Setenv(k, filepath.Join(root, k))
	}
	t.Setenv("ATO_REPO_ROOT", "")
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err := host.Maintenance(ctx, host.LayoutFromEnv(), "initialize", "local")
	check(err)
	local, err := host.Bootstrap(ctx)
	check(err)
	defer local.Close()
	cfg := boardConfig(ports.LocalAuthority)
	cfg.ExecutionBoardActions = true
	cfg.Repositories = map[ports.RepoAlias]ports.Repository{}
	actor := cfg.Principals["alice"]
	actor.Repos = map[ports.RepoAlias]bool{"demo": true, "unbound": true}
	for alias := range actor.Repos {
		cfg.Repositories[alias] = ports.Repository{Alias: alias, Key: ports.RepoKey("repo-" + string(alias)), Root: filepath.Join(root, string(alias))}
	}
	cfg.Principals["alice"] = actor
	check(local.ConfigureLocal(cfg))
	const name = "acme/demo"
	path := filepath.Join(root, "cache.db")
	calls := 0
	var during func()
	var interrupt context.CancelFunc
	transport := refreshTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		if during != nil {
			during()
		}
		if interrupt != nil {
			interrupt()
		}
		return nil, errors.New("fixture offline")
	})
	cache, err := github.Open(github.Config{Token: "fixture", DBPath: path, Bindings: []github.Binding{{Alias: "demo", FullName: name}}, HTTPClient: &http.Client{Transport: transport}})
	check(err)
	defer cache.Close()
	db, err := github.OpenStore(path)
	check(err)
	defer db.Close()
	local.Gateway.Backend.GitHub = application.GitHub{Service: cache, Local: local.App, Repos: func(context.Context, ports.Caller, ports.Operation) ([]ports.RepoAlias, error) {
		return []ports.RepoAlias{"demo", "unbound"}, nil
	}}
	store := auth.NewConfigStore(cfg)
	h := (&rest.Service{ConfigSource: store.Current, Gateway: local.Gateway, BasePath: "/local", MCPPath: "/mcp", Ops: catalog.ServerOperations(ports.LocalAuthority, false), ExecutionBoardAssets: boardAssets(t)}).NewHandler()
	cookie := boardLogin(t, h, boardMount, actor.Token)
	const target = "github/pr-evidence"
	invoke := func(kind, repo, key, want string) {
		t.Helper()
		path := "/local/api/v1/" + target
		body := fmt.Sprintf(`{"repo":%q,"number":42,"refresh":true}`, repo)
		headers := map[string]string{"Origin": boardOrigin, "Content-Type": "application/json", "Idempotency-Key": key}
		var session *http.Cookie
		if kind == "board" {
			session = cookie
			path = boardAPI + target
		} else {
			headers["Authorization"] = "Bearer " + actor.Token
			if strings.HasPrefix(kind, "mcp") {
				path = "/local/mcp"
				headers["Accept"] = "application/json, text/event-stream"
				tool := "ato_github_pr_evidence"
				if kind == "mcp-refresh" {
					tool += "_refresh"
				}
				body = fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":%q,"arguments":%s,"request_id":%q}}}`, tool, strings.TrimSuffix(body, "}"), key)
				delete(headers, "Idempotency-Key")
			}
		}
		rec := boardRequest(h, "POST", path, body, session, headers)
		if (kind == "rest" || kind == "board") && want == "NOT_FOUND" && rec.Code != http.StatusNotFound {
			t.Fatalf("%s %s: expected HTTP 404, got %d %s", kind, key, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("%s %s: %d %s", kind, key, rec.Code, rec.Body.String())
		}
	}
	visible := []string{"demo"}
	track := func() { _, err := cache.Add(ctx, visible, "demo", ""); check(err) }
	snapshot := func(state string) {
		var items []github.Item
		if state != "" {
			items = []github.Item{{ID: "pr:42", RepoFullName: name, ItemType: "pr", Number: 42, State: state}}
		}
		check(db.ReplaceRepoSnapshot(ctx, name, "main", items, nil, 0, 0, "sample"))
	}
	invoke("rest", "unbound", "unbound", "USAGE")
	invoke("rest", "demo", "untracked", "NOT_FOUND")
	track()
	invoke("rest", "demo", "missing", "NOT_FOUND")
	invoke("mcp", "demo", "conditional", "NOT_FOUND")
	invoke("mcp-refresh", "demo", "independent", "NOT_FOUND")
	snapshot("OPEN")
	snapshot("")
	invoke("board", "demo", "removed", "NOT_FOUND")
	snapshot("CLOSED")
	invoke("rest", "demo", "closed", "NOT_FOUND")
	snapshot("MERGED")
	invoke("rest", "demo", "merged", "NOT_FOUND")
	snapshot("OPEN")
	invoke("board", "demo", "removed", "NOT_FOUND")
	invoke("mcp", "demo", "conditional", "NOT_FOUND")
	invoke("mcp-refresh", "demo", "independent", "NOT_FOUND")
	invoke("rest", "demo", "closed", "NOT_FOUND")
	invoke("rest", "demo", "merged", "NOT_FOUND")
	invoke("rest", "demo", "untracked", "NOT_FOUND")
	invoke("rest", "demo", "missing", "NOT_FOUND")
	if calls != 0 {
		t.Fatalf("replay sampled %d times", calls)
	}
	invoke("rest", "demo", "new", "sync_error")
	if calls != 1 {
		t.Fatal(calls)
	}
	during = func() { check(cache.Remove(ctx, visible, "demo")) }
	invoke("rest", "demo", "race", "NOT_FOUND")
	during = nil
	track()
	snapshot("OPEN")
	invoke("rest", "demo", "race", "NOT_FOUND")
	if calls != 2 {
		t.Fatal(calls)
	}
	before, err := cache.PREvidence(ctx, visible, "demo", 42)
	check(err)
	canceled, stop := context.WithCancel(ctx)
	defer stop()
	interrupt = stop
	caller := auth.NetworkCaller(actor, ports.OriginREST, actor.Authority)
	args := map[string]any{"repo": "demo", "number": "42", "refresh": true, "request_id": "interrupted"}
	local.Gateway.Call(auth.WithPrincipal(canceled, actor), caller, ports.OpGithubPRRefresh, args)
	interrupt = nil
	evidence, err := cache.PREvidence(ctx, visible, "demo", 42)
	check(err)
	if evidence.Reason != "sync_error" || evidence.Version != before.Version+1 || canceled.Err() == nil {
		t.Fatal(evidence)
	}
	invoke("rest", "demo", "interrupted", "sync_error")
	if calls != 3 {
		t.Fatal(calls)
	}
	report, err := local.Queries.RuntimeStatus(ctx, auth.LocalCaller())
	check(err)
	if len(report.Unresolved) != 0 {
		t.Fatal(report.Unresolved)
	}
	_, err = host.UpgradePreflight(ctx, nil)
	check(err)
	// An ambiguous commit must not be replayed or silently resolved.
	svc := local.Gateway.Backend.GitHub.(application.GitHub)
	svc.Service = uncertainRefresh{GitHubStore: cache}
	local.Gateway.Backend.GitHub = svc
	invoke("rest", "demo", "uncertain", "REQUEST_UNRESOLVED")
	invoke("rest", "demo", "uncertain", "REQUEST_UNRESOLVED")
	report, err = local.Queries.RuntimeStatus(ctx, auth.LocalCaller())
	check(err)
	if len(report.Unresolved) != 1 {
		t.Fatal(report.Unresolved)
	}
	if _, err = host.UpgradePreflight(ctx, nil); err == nil {
		t.Fatal("ambiguous outcome did not block preflight")
	}
}

type uncertainRefresh struct{ application.GitHubStore }

func (uncertainRefresh) RefreshPREvidence(context.Context, []string, []string, string, int) (github.PREvidence, error) {
	return github.PREvidence{}, errors.New("commit outcome unavailable")
}
