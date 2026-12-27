package host

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/github"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
)

func TestGitHubMutationReplay(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	path := filepath.Join(root, "requests.db")
	if err := sqlite.InitializeRequests(ctx, path); err != nil {
		t.Fatal(err)
	}
	journal, err := sqlite.OpenRequests(ctx, path, contract.Codec{}, false)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	repos := map[ports.RepoAlias]ports.Repository{"demo": {Alias: "demo"}}
	trust := LocalTrust{Repos: repos}
	s := &Services{
		Layout: Layout{StateRoot: root}, App: &application.Local{Journal: journal},
		Queries: &LocalQueries{Auth: trust, Repos: repos},
		Gateway: &gateway.Gateway{Backend: gateway.Backend{Authorizer: trust, Projector: presentation.New(), Ingress: journal}},
	}
	cfg := auth.Config{GitHub: auth.GitHubConfig{Token: "fixture", Bindings: map[ports.RepoAlias]string{"demo": "acme/demo"}}}
	if err := s.configureGitHub(cfg); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	p := auth.Principal{Name: "fixture", Authority: ports.LocalAuthority,
		Scopes: map[ports.Scope]bool{ports.ScopeControl: true}, Repos: map[ports.RepoAlias]bool{"demo": true}}
	call := func(op ports.Operation, key string, want ports.ErrorCode) {
		t.Helper()
		args := map[string]any{"repo": "demo", "request_id": key}
		if op == ports.OpGithubRepoUpdate {
			args["enabled"] = false
		}
		r := s.Gateway.Call(auth.WithPrincipal(ctx, p), auth.NetworkCaller(p, ports.OriginREST, p.Authority), op, args)
		if want == "" && !r.OK || want != "" && (r.Error == nil || r.Error.Code != want) {
			t.Fatalf("%s %s: got %+v, want %s", op, key, r.Error, want)
		}
	}
	call(ports.OpGithubRepoUpdate, "early", ports.ErrNotFound)
	call(ports.OpGithubRepoAdd, "first", "")
	call(ports.OpGithubRepoRemove, "delete", "")
	call(ports.OpGithubRepoAdd, "restore", "")
	call(ports.OpGithubRepoRemove, "delete", "")
	call(ports.OpGithubRepoUpdate, "early", ports.ErrNotFound)
	call(ports.OpGithubRepoUpdate, "restore", ports.ErrRequestConflict)
	p.Scopes = map[ports.Scope]bool{ports.ScopeRead: true}
	r := s.Gateway.Call(auth.WithPrincipal(ctx, p), auth.NetworkCaller(p, ports.OriginREST, p.Authority), ports.OpGithubBoard, map[string]any{"year": "2025"})
	var board github.Board
	if !r.OK || json.Unmarshal(r.Data, &board) != nil || board.Year != 2025 || len(board.Repos) != 1 || !board.Repos[0].Enabled {
		t.Fatalf("retries changed tracking: %s, error %+v", r.Data, r.Error)
	}
	p.Scopes = map[ports.Scope]bool{ports.ScopeControl: true}
	cfg.GitHub.Bindings["demo"] = "acme/new"
	if err := s.configureGitHub(cfg); err != nil {
		t.Fatal(err)
	}
	call(ports.OpGithubRepoAdd, "restore", ports.ErrRequestConflict)
	if pending, err := journal.UnresolvedRequests(ctx); err != nil || len(pending) != 0 {
		t.Fatalf("pending requests %+v, %v", pending, err)
	}
}
