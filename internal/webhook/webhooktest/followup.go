package webhooktest

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	rest "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
)

const (
	OwnerToken = "feishu-fixture-personal"
	OtherToken = "feishu-fixture-other"
	ChatTarget = "tenant_example/cli_example/oc_example"
)

type Followup struct {
	Core    *host.Services
	Config  *auth.ConfigStore
	Handler http.Handler
}

func NewFollowup(t *testing.T) Followup {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", filepath.Join(dir, "home"))
	t.Setenv("ATO_HOME", filepath.Join(dir, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(dir, "codex"))
	t.Setenv("ATO_REPO_ROOT", "")
	if _, err := host.Maintenance(t.Context(), host.LayoutFromEnv(), "initialize", "local"); err != nil {
		t.Fatal(err)
	}
	Core, err := host.Bootstrap(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = Core.Close() })
	repo := ports.Repository{Alias: "demo", Key: ports.RepoKey(filepath.Join(dir, "repo", ".git")), Root: filepath.Join(dir, "repo")}
	personal := auth.Principal{Name: "owner", Token: OwnerToken, Authority: ports.LocalAuthority,
		Personal: true, Scopes: map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeControl: true, ports.ScopeHuman: true},
		Repos: map[ports.RepoAlias]bool{"demo": true}, FeishuFollowupTargets: []string{ChatTarget}}
	second := personal
	second.Name, second.Token = "other", OtherToken
	service := auth.Principal{Name: "receiver", Token: BearerToken, Authority: ports.LocalAuthority,
		Scopes: map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeControl: true}, FeishuOperator: "owner",
		Repos: map[ports.RepoAlias]bool{"demo": true}, FeishuFollowupTargets: []string{ChatTarget}}
	cfg := auth.NewConfigStore(auth.Config{
		AllowedHosts: map[string]bool{"127.0.0.1:8765": true},
		Repositories: map[ports.RepoAlias]ports.Repository{"demo": repo}, MaxBodyBytes: 1 << 20,
		Principals: map[ports.PrincipalID]auth.Principal{"owner": personal, "other": second, "receiver": service},
	})
	if err := Core.ConfigureLocal(cfg.Current()); err != nil {
		t.Fatal(err)
	}
	document := ports.JSONDocument(`{"worker_contract":{"objective":"FIXTURE_PRIVATE_TASK","acceptance":[]}}`)
	if _, err := Core.Local.CreateTask(t.Context(), ports.TaskCreation{Task: ports.TaskRecord{
		Summary: ports.TaskSummary{Task: ports.TaskBinding{ID: TaskID, Kind: ports.StandaloneTask, Repository: repo}},
		Spec:    ports.FrozenSpec{Document: document, Base: ports.GitOID(strings.Repeat("a", 40)), Digest: contract.SHA256(document)},
	}}); err != nil {
		t.Fatal(err)
	}
	h := (&rest.Service{ConfigSource: cfg.Current, Gateway: Core.Gateway,
		Ops: catalog.ServerOperations(ports.LocalAuthority, false)}).NewHandler()
	return Followup{Core: Core, Config: cfg, Handler: h}
}

func (f Followup) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	f.Handler.ServeHTTP(w, r)
	return w.Result(), nil
}
