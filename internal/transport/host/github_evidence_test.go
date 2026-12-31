package host

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/github"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
)

type evidenceCache struct {
	application.GitHubStore
	reads, refreshes int
}

func (*evidenceCache) Bindings() []github.Binding {
	return []github.Binding{{Alias: "demo", FullName: "acme/demo"}}
}
func (s *evidenceCache) PREvidence(_ context.Context, visible []string, repo string, n int) (github.PREvidence, error) {
	if !slices.Contains(visible, repo) {
		return github.PREvidence{}, github.ErrForbidden
	}
	s.reads++
	return github.PREvidence{RepoFullName: "acme/demo", Number: n}, nil
}
func (s *evidenceCache) RefreshPREvidence(_ context.Context, visible, controlled []string, repo string, n int) (github.PREvidence, error) {
	if !slices.Contains(visible, repo) || !slices.Contains(controlled, repo) || n != 42 {
		return github.PREvidence{}, github.ErrForbidden
	}
	s.refreshes++
	return github.PREvidence{}, nil
}

func TestPREvidenceGrantsAndReplay(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "requests.db")
	if err := sqlite.InitializeRequests(ctx, path); err != nil {
		t.Fatal(err)
	}
	journal, err := sqlite.OpenRequests(ctx, path, contract.Codec{}, false)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	repos := map[ports.RepoAlias]ports.Repository{"demo": {Alias: "demo"}, "secret": {Alias: "secret"}}
	trust := LocalTrust{Repos: repos}
	q := &LocalQueries{Auth: trust, Repos: repos}
	cache := &evidenceCache{}
	svc := application.GitHub{Service: cache, Local: &application.Local{Journal: journal}, Repos: q.repositoriesFor, ProjectEvidence: q.githubProjection(auth.Config{})}
	g := gateway.Gateway{Backend: gateway.Backend{Authorizer: trust, Ingress: journal, Projector: presentation.New(), GitHub: svc}}
	p := auth.Principal{Name: "fixture", Authority: ports.LocalAuthority, Repos: map[ports.RepoAlias]bool{"demo": true}, Scopes: map[ports.Scope]bool{ports.ScopeRead: true}}
	call := func(repo string, refresh bool, want ports.ErrorCode) {
		t.Helper()
		args := map[string]any{"repo": repo, "number": "42"}
		op := ports.OpGithubPREvidence
		if refresh {
			op = ports.OpGithubPRRefresh
			args["refresh"] = true
			args["request_id"] = "target"
		}
		r := g.Call(auth.WithPrincipal(ctx, p), auth.NetworkCaller(p, ports.OriginREST, p.Authority), op, args)
		if want != "" {
			if r.Error == nil || r.Error.Code != want {
				t.Fatalf("expected %s: %+v", want, r)
			}
		} else if !r.OK || !strings.Contains(string(r.Data), `"internal":[]`) {
			t.Fatalf("unexpected result %+v", r)
		}
	}
	call("demo", false, "")
	call("demo", true, ports.ErrForbidden)
	p.Scopes[ports.ScopeControl] = true
	call("secret", false, ports.ErrNotFound)
	call("secret", true, ports.ErrNotFound)
	if cache.reads != 1 || cache.refreshes != 0 {
		t.Fatal(cache)
	}
	call("demo", true, "")
	call("demo", true, "")
	if cache.refreshes != 1 || cache.reads != 3 {
		t.Fatal(cache)
	}
	delete(p.Scopes, ports.ScopeRead)
	call("demo", true, ports.ErrForbidden)
	if cache.refreshes != 1 || cache.reads != 3 {
		t.Fatal(cache)
	}
}

func TestGitHubAssociationSelection(t *testing.T) {
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Query()
		if r.Method != "GET" || r.URL.Path != "/manage/github/associations" || p.Get("repo") != "demo" || p.Get("full_name") != "acme/demo" || p.Get("pr") != "42" || r.Header.Get("Authorization") != "Bearer fixture" {
			http.Error(w, "bad", 403)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"truncated": true, "associations": []any{
			map[string]any{"repo": "demo", "full_name": "acme/demo", "subject_kind": "issue", "subject_number": 42, "task_id": "issue"},
			map[string]any{"repo": "other", "full_name": "acme/demo", "subject_kind": "pr", "subject_number": 42, "task_id": "wrong"},
			map[string]any{"repo": "demo", "full_name": "acme/demo", "subject_kind": "pr", "subject_number": 41, "task_id": "previous"},
			map[string]any{"repo": "demo", "full_name": "old/demo", "subject_kind": "pr", "subject_number": 42, "task_id": "rebound"},
			map[string]any{"repo": "demo", "full_name": "acme/demo", "subject_kind": "pr", "subject_number": 42, "task_id": "task-00000000000000000000000000000042"},
			map[string]any{"repo": "demo", "full_name": "acme/demo", "subject_kind": "pr", "subject_number": 42, "task_id": "task-00000000000000000000000000000042"},
		}})
	}))
	defer endpoint.Close()
	a := githubAssociations{port: endpoint.Listener.Addr().(*net.TCPAddr).Port, token: "fixture"}
	e := github.PREvidence{RepoFullName: "acme/demo", Number: 42}
	// A matching receiver row for an inaccessible task must project exactly
	// the same response as an absent receiver.
	p := auth.Principal{Name: "caller", Authority: ports.LocalAuthority, Scopes: map[ports.Scope]bool{ports.ScopeRead: true}, Repos: map[ports.RepoAlias]bool{"demo": true}}
	ctx := auth.WithPrincipal(t.Context(), p)
	caller := auth.NetworkCaller(p, ports.OriginREST, p.Authority)
	path := filepath.Join(t.TempDir(), "tasks.db")
	if err := sqlite.InitializeLocal(ctx, path); err != nil {
		t.Fatal(err)
	}
	store, err := sqlite.OpenLocal(ctx, path, contract.Codec{}, "fixture", false)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	visible := ports.Repository{Alias: "demo", Root: t.TempDir(), Key: "repo-visible"}
	task := ports.TaskBinding{ID: "task-00000000000000000000000000000042", Kind: ports.StandaloneTask, Repository: visible}
	raw := ports.JSONDocument(`{"schema_version":1,"worker_contract":{"acceptance":[]}}`)
	row := ports.TaskRecord{Summary: ports.TaskSummary{Task: task}, Spec: ports.FrozenSpec{Document: raw, Digest: contract.SHA256(raw), Base: ports.GitOID(strings.Repeat("a", 40))}}
	if _, err := store.CreateTask(ctx, ports.TaskCreation{Task: row}); err != nil {
		t.Fatal(err)
	}
	repos := map[ports.RepoAlias]ports.Repository{"demo": {Alias: "demo", Root: t.TempDir(), Key: "repo-other"}}
	q := &LocalQueries{Store: store, Auth: LocalTrust{Rows: store, Repos: repos}}
	cfg := auth.Config{GitHub: auth.GitHubConfig{WebhookPort: a.port, WebhookPrincipal: "receiver"}, Principals: map[ports.PrincipalID]auth.Principal{"receiver": {Token: "fixture"}}}
	hidden, err := json.Marshal(q.githubProjection(cfg)(ctx, caller, "demo", e))
	if err != nil {
		t.Fatal(err)
	}
	absent, err := json.Marshal(q.githubProjection(auth.Config{})(ctx, caller, "demo", e))
	if err != nil || string(absent) != string(hidden) {
		t.Fatalf("hidden association leaked: %s", hidden)
	}
	repos["demo"] = visible
	result := q.githubProjection(cfg)(ctx, caller, "demo", e).(prDetail)
	if !result.Partial || len(result.Internal) != 1 || result.Internal[0].Task != task.ID || result.Internal[0].Comparison != "incomparable" {
		t.Fatalf("visible task: %+v", result)
	}
	if ids, _ := a.tasks(t.Context(), "demo", e); len(ids) != 1 || ids[0] != "task-00000000000000000000000000000042" {
		t.Fatal(ids)
	}
	a.token = "wrong"
	if ids, _ := a.tasks(t.Context(), "demo", e); len(ids) != 0 {
		t.Fatal(ids)
	}
}
