package integrationtests

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/provider"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/postgres"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	rest "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
)

const workerOld = "1.2.3"
const workerTarget = "1.3.0"

func syntheticCodex(version string) string {
	return `#!/bin/sh
set -eu
case "${1:-}:${2:-}" in
 --version:) printf '%s\n' 'codex-cli ` + version + `'; exit;;
 exec:--help) printf '%s\n' 'Usage: codex exec [OPTIONS] --sandbox --json --output-schema --output-last-message'; exit;;
 app-server:--help) printf '%s\n' 'Usage: codex app-server [OPTIONS] --listen stdio://'; exit;;
 app-server:--listen)
  IFS= read -r initialize
  case "$initialize" in *'"method":"initialize"'*) ;; *) exit 2;; esac
  printf '%s\n' '{"id":1,"result":{"codexHome":"probe","platformFamily":"unix","platformOs":"fixture","userAgent":"codex-cli/` + version + `"}}'
  IFS= read -r initialized
  case "$initialized" in *'"method":"initialized"'*) ;; *) exit 2;; esac
  exit;;
esac
umask 077
while [ "$#" -gt 1 ]; do
 if [ "$1" = -o ]; then
  printf '%s\n' '{"status":"completed","summary":"worker ` + version + `","blocker":"","next_step":""}' > "$2"
  exit
 fi
 shift
done
exit 2
`
}

func workerFixture(t *testing.T, root string, db string, remote bool) (*provider.WorkerVersions, string) {
	t.Helper()
	bin, state := filepath.Join(root, "bin"), filepath.Dir(db)
	must(t, os.MkdirAll(bin, 0700))
	must(t, sqlite.InitializeLocal(t.Context(), db))
	must(t, os.WriteFile(filepath.Join(bin, "codex"), []byte(syntheticCodex(workerOld)), 0700))
	var data bytes.Buffer
	gz := gzip.NewWriter(&data)
	ar := tar.NewWriter(gz)
	script := syntheticCodex(workerTarget)
	must(t, ar.WriteHeader(&tar.Header{Name: "bin/codex", Mode: 0755, Size: int64(len(script))}))
	_, err := io.WriteString(ar, script)
	must(t, err)
	must(t, ar.Close())
	must(t, gz.Close())
	must(t, os.WriteFile(filepath.Join(root, "codex.tar.gz"), data.Bytes(), 0600))
	manifest := filepath.Join(root, "releases.json")
	raw, err := json.Marshal(map[string]any{"version": 1, "releases": []map[string]any{{
		"provider": "codex", "version": workerTarget, "os": runtime.GOOS, "arch": runtime.GOARCH,
		"file": "codex.tar.gz", "sha256": contract.SHA256(data.Bytes()),
	}}})
	must(t, err)
	must(t, os.WriteFile(manifest, raw, 0600))
	cfg := provider.WorkerReleaseConfig{Manifest: manifest, AllowRemote: remote}
	raw, err = json.Marshal(map[string]any{"worker_versions": cfg})
	must(t, err)
	must(t, os.WriteFile(filepath.Join(state, "settings.json"), raw, 0600))
	store, err := sqlite.OpenLocal(t.Context(), db, contract.Codec{}, "fixture", true)
	must(t, err)
	t.Cleanup(func() { must(t, store.Close()) })
	inspector := platform.Inspector{}
	exec := platform.Executor{Inspector: inspector}
	return &provider.WorkerVersions{
		Adapter: provider.Adapter{Exec: exec, Inspector: inspector, Config: provider.Config{
			Env: []string{"HOME=" + root, "PATH=" + bin + ":/bin:/usr/bin"}, WorkerReleaseRoot: filepath.Join(state, "worker-releases"),
		}},
		Config: cfg, Maintenance: store.LockWorkerMaintenance,
	}, bin
}

func TestWorkerVersionUpgrade(t *testing.T) {
	root := isolated(t)
	layout := host.LayoutFromEnv()
	m, bin := workerFixture(t, root, layout.TasksDB, false)
	t.Setenv("PATH", bin+":/bin:/usr/bin")
	for _, name := range []string{"ATO_CODEX_BIN", "CTASK_CODEX_BIN", "ATO_CLAUDE_BIN", "CTASK_CLAUDE_BIN", "ATO_CURSOR_BIN", "CTASK_CURSOR_BIN", "ATO_PI_BIN", "CTASK_PI_BIN"} {
		t.Setenv(name, "")
	}
	login := filepath.Join(root, "codex", "auth.json")
	model := filepath.Join(root, "codex", "config.toml")
	must(t, os.MkdirAll(filepath.Dir(login), 0700))
	const authFixture = "synthetic login sentinel"
	const modelFixture = "model = 'synthetic-model'"
	must(t, os.WriteFile(login, []byte(authFixture), 0600))
	must(t, os.WriteFile(model, []byte(modelFixture), 0600))
	ctx := t.Context()
	call := func(action string, argv ...string) envelope.Result {
		t.Helper()
		var output bytes.Buffer
		code, handled := cli.RunStandalone(ctx, cli.Options{Out: &output, Err: &output}, append([]string{"agent", action}, argv...))
		if !handled {
			t.Fatalf("CLI did not handle %s", action)
		}
		result := decode[envelope.Result](t, output.Bytes())
		if result.OK != (code == 0) {
			t.Fatalf("CLI exit %d: %+v", code, result)
		}
		return result
	}
	flags := []string{"--provider", "codex", "--version", workerTarget}
	r := call("worker-version-preview", flags...)
	preview := decode[ports.WorkerVersionReceipt](t, r.Data)
	if preview.Result != "preview" || preview.Before != workerOld || preview.Target != workerTarget {
		t.Fatalf("preview: %+v", preview)
	}
	if _, err := os.Stat(m.Adapter.Config.WorkerReleaseRoot); !os.IsNotExist(err) {
		t.Fatalf("preview created managed files: %v", err)
	}
	r = call("worker-version-upgrade", append(flags, "--request-id", "install")...)
	requireReply(t, r, ports.ErrUsage)

	// Run preparation holds this same SQLite ledger lock. An upgrade must
	// refuse while an admission owns it without changing selection.
	lease, err := (platform.Locks{}).Acquire(ctx, layout.TasksDB+".maintenance.lock", false)
	must(t, err)
	r = call("worker-version-upgrade", append(flags, "--request-id", "install", "--confirm")...)
	must(t, lease.Release())
	requireReply(t, r, ports.ErrBusy)
	r = call("worker-version-upgrade", append(flags, "--request-id", "install", "--confirm")...)
	upgraded := decode[ports.WorkerVersionReceipt](t, r.Data)
	if upgraded.Result != "upgraded" || upgraded.Before != workerOld || upgraded.After != workerTarget {
		t.Fatalf("upgrade: %+v", upgraded)
	}

	r = call("worker-version-status", "--request-id", "install")
	status := decode[ports.WorkerVersionReceipt](t, r.Data)
	if upgraded != status {
		t.Fatalf("receipt changed: %+v vs %+v", upgraded, status)
	}
	r = call("worker-versions")
	view := decode[ports.WorkerVersionInventory](t, r.Data)
	protocols := 0
	for _, row := range view.Workers {
		if row.Provider == ports.ProviderCodex && row.MeasuredVersion == workerTarget && row.Preflight.State == ports.WorkerPassed {
			protocols++
		}
	}
	if protocols != 2 {
		t.Fatalf("new command did not measure both protocols: %+v", view)
	}

	task := ports.TaskID("task-0123456789abcdef0123456789abcdef")
	run := ports.RunID("run-0123456789abcdef0123456789abcdef")
	selection := ports.AgentSelection{Kind: ports.ProviderCodex, Transport: ports.WorkerBatch}
	prompt := "synthetic task"
	out, err := m.Adapter.RunWorker(ctx, ports.WorkerRequest{Agent: selection, Prompt: prompt, Worktree: t.TempDir(),
		RuntimeDir: filepath.Join(t.TempDir(), "runtime"), Sandbox: ports.SandboxPolicy{Mode: ports.SandboxWorkspaceWrite},
		Dispatch: ports.DispatchIntent{Run: ports.RunBinding{Task: ports.TaskBinding{ID: task}, RunID: run, Attempt: 1, Owner: "fixture"},
			Worker: selection, PromptSHA: contract.SHA256([]byte(prompt)), Ref: ports.EventRef{ID: 1, TaskID: task, RunID: &run}},
	})
	must(t, err)
	if out.Status != ports.WorkerCompleted || out.Summary != "worker "+workerTarget {
		t.Fatalf("actual Worker execution: %+v", out)
	}
	for name, want := range map[string]string{login: authFixture, model: modelFixture, filepath.Join(bin, "codex"): syntheticCodex(workerOld)} {
		data, err := os.ReadFile(name)
		must(t, err)
		if string(data) != want {
			t.Fatalf("%s changed", filepath.Base(name))
		}
	}
}

// The loopback test can run without a database server. Host acceptance also
// runs the same requests against the real PostgreSQL request ledger.
type workerVersionAuthorityFixture struct {
	cluster.ServiceAuthority
	observations []ports.NodeObservation
	mu           sync.Mutex
	requests     map[ports.RequestKey]workerVersionAdmissionFixture
}

type workerVersionAdmissionFixture struct {
	intent  ports.RequestIntent
	node    ports.NodeBinding
	receipt *ports.WorkerVersionReceipt
}

func (s *workerVersionAuthorityFixture) NodeInventory(context.Context) ([]ports.NodeObservation, error) {
	return s.observations, nil
}

func (s *workerVersionAuthorityFixture) ReserveWorkerVersion(_ context.Context, i ports.RequestIntent, node ports.NodeBinding) (*ports.WorkerVersionReceipt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	prior, exists := s.requests[i.Key]
	if !exists {
		s.requests[i.Key] = workerVersionAdmissionFixture{intent: i, node: node}
		return nil, nil
	}
	if prior.intent.Digest != i.Digest {
		return nil, contract.Error(ports.ErrRequestConflict, nil)
	}
	if prior.node != node {
		return nil, contract.Error(ports.ErrBindingChanged, nil)
	}
	return prior.receipt, nil
}

func (s *workerVersionAuthorityFixture) FinishWorkerVersion(_ context.Context, i ports.RequestIntent, r ports.WorkerVersionReceipt) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	prior := s.requests[i.Key]
	prior.receipt = &r
	s.requests[i.Key] = prior
	return nil
}

func (s *workerVersionAuthorityFixture) ReadWorkerVersion(_ context.Context, c ports.Caller, node ports.NodeID, key ports.RequestKey) (*ports.WorkerVersionReceipt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	prior := s.requests[key]
	if prior.intent.Caller != c || prior.node.Node != node {
		return nil, nil
	}
	return prior.receipt, nil
}

func (s *workerVersionAuthorityFixture) WithWorkerVersionMaintenance(ctx context.Context, _ ports.RequestIntent, _ ports.NodeBinding, dispatch func(context.Context) error) error {
	return dispatch(ctx)
}

func TestClusterWorkerVersionManagement(t *testing.T) {
	t.Run("loopback", func(t *testing.T) { clusterWorkerVersionScenario(t, false) })
	if os.Getenv("ATO_INTEGRATION_POSTGRES") == "1" {
		t.Run("postgres", func(t *testing.T) { clusterWorkerVersionScenario(t, true) })
	}
}

func clusterWorkerVersionScenario(t *testing.T, postgresEnabled bool) {
	ctx := t.Context()
	token := "synthetic-node-token-for-worker-version"
	var store *postgres.Store
	if postgresEnabled {
		pool, pgctx := privatePostgres(t)
		ctx = pgctx
		store = &postgres.Store{Pool: pool, Cluster: "fixture", Nodes: map[ports.NodeID]postgres.NodeConfig{}, Codec: contract.Codec{}}
	}
	home := isolated(t)
	key := "upgrade-edge"
	observations := []ports.NodeObservation{}
	endpoints := map[ports.NodeID]cluster.NodeEndpoint{}
	managers := map[ports.NodeID]*provider.WorkerVersions{}
	calls := map[ports.NodeID]*atomic.Int32{}
	repositories := map[ports.NodeID]map[ports.RepoAlias]bool{}
	policyNodes := map[ports.NodeID]any{}
	policyGrants := map[ports.NodeID][]ports.RepoAlias{}
	nodeRepos := map[ports.NodeID]ports.Repository{}
	now := time.Now().UTC()
	for _, node := range []ports.NodeID{"edge", "peer", "legacy", "disabled"} {
		root := filepath.Join(home, string(node))
		manager, _ := workerFixture(t, root, filepath.Join(root, "state", "ato.db"), node != "disabled")
		managers[node] = manager
		report, err := manager.Refresh(ctx)
		must(t, err)
		binding := ports.NodeBinding{Cluster: "fixture", Node: node, Instance: "generation-" + ports.InstanceID(node)}
		observation := ports.NodeObservation{Binding: binding, Capacity: 1, Ready: true, Current: true,
			ObservedAt: &now, Repositories: []ports.RepoAlias{"repo"}, Capabilities: report}
		observations = append(observations, observation)
		target := &cluster.Node{Binding: binding}
		if node != "legacy" {
			target.WorkerVersions = manager
		}
		counter := &atomic.Int32{}
		calls[node] = counter
		handler := cluster.RPCHandler{Node: target, ControllerToken: token}
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			counter.Add(1)
			handler.ServeHTTP(w, r)
		}))
		handler.AllowedHosts = map[string]bool{server.Listener.Addr().String(): true}
		server.Start()
		t.Cleanup(server.Close)
		endpoints[node] = cluster.NodeEndpoint{URL: server.URL, Token: token}
		repositories[node] = map[ports.RepoAlias]bool{"repo": true}
		policyGrants[node] = []ports.RepoAlias{"repo"}
		nodeRepos[node] = ports.Repository{Alias: "repo", Root: root, Key: ports.RepoKey(filepath.Join(root, ".git"))}
		if store != nil {
			digest := contract.SHA256([]byte(token))
			store.Nodes[node] = postgres.NodeConfig{Capacity: 1, Repositories: []ports.RepoAlias{"repo"}, TokenSHA: digest}
			policyNodes[node] = map[string]any{"capacity": 1, "repositories": []string{"repo"}, "token_sha256": digest}
		}
	}
	maintenance := map[ports.NodeID]bool{"edge": true, "legacy": true, "disabled": true}
	scopes := map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeMaintain: true}
	var authority cluster.ServiceAuthority = &workerVersionAuthorityFixture{observations: observations, requests: map[ports.RequestKey]workerVersionAdmissionFixture{}}
	if store != nil {
		policy, err := json.Marshal(map[string]any{"nodes": policyNodes, "principals": map[string]any{
			"operator": map[string]any{"worker_maintenance_nodes": maintenance, "scopes": []string{"maintain", "read"}, "grants": policyGrants},
			"reader":   map[string]any{"scopes": []string{"read"}, "grants": policyGrants},
		}})
		must(t, err)
		store.Policy, store.PolicySHA = policy, contract.SHA256(policy)
		_, err = store.Initialize(ctx)
		must(t, err)
		for _, o := range observations {
			must(t, store.BindNodeHeartbeat(ctx, o, []ports.Repository{nodeRepos[o.Binding.Node]}, contract.SHA256([]byte(token))))
		}
		authority = store
	}
	grant := cluster.Grants{Authority: authority, Principals: map[ports.PrincipalID]cluster.PrincipalGrant{
		"operator": {Scopes: scopes, Repositories: repositories, WorkerMaintenanceNodes: maintenance},
		"reader":   {Scopes: map[ports.Scope]bool{ports.ScopeRead: true}, Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{"edge": {"repo": true}}},
	}}
	rpc := cluster.RPCClient{Cluster: "fixture", Endpoints: endpoints}
	service := cluster.Service{Authority: authority, NodesRPC: rpc, Auth: grant, ProtectedValues: []string{token}}
	gw := host.NewClusterGateway(service, ports.InsightPricing{}, nil)
	cfg := auth.Config{AllowedHosts: map[string]bool{"fixture.invalid": true}, MaxBodyBytes: 65536,
		Principals: map[ports.PrincipalID]auth.Principal{
			"operator": {Name: "operator", Authority: ports.ClusterAuthority, Scopes: scopes, Token: "operator-token"},
			"reader":   {Name: "reader", Authority: ports.ClusterAuthority, Scopes: map[ports.Scope]bool{ports.ScopeRead: true}, Token: "reader-token"},
		}}
	handler := (&rest.Service{Config: cfg, Gateway: gw, Cluster: true, Ops: catalog.ServerOperations(ports.ClusterAuthority, false)}).NewHandler()
	call := func(method, path, jsonBody, key, principal string) envelope.Result {
		t.Helper()
		r := request(ctx, method, path, jsonBody, key)
		r.Header.Set("Authorization", "Bearer "+principal+"-token")
		_, out := matrixHTTP(t, handler, r)
		if strings.Contains(string(out.Data), home) || strings.Contains(string(out.Data), token) {
			t.Fatal("private material in response")
		}
		return out
	}
	r := call("GET", "/api/v1/worker-versions", "", "", "reader")
	views := decode[[]ports.WorkerVersionInventory](t, r.Data)
	if !r.OK || len(views) != 1 || views[0].Node.Node != "edge" || calls["edge"].Load() != 0 {
		t.Fatalf("cached visibility: %+v / %+v", r.Error, views)
	}
	r = call("GET", "/api/v1/worker-versions?node=edge&refresh=true", "", "", "reader")
	if !r.OK || calls["edge"].Load() != 1 || calls["peer"].Load() != 0 {
		t.Fatalf("targeted refresh: %+v", r.Error)
	}
	b := observations[0].Binding
	b.Instance = "stale"
	_, err := rpc.RefreshWorkerVersions(ctx, b)
	requireCode(t, err, ports.ErrNodeIdentityMismatch)
	const upgrade = `{"provider":"codex","version":"` + workerTarget + `","confirm":true}`
	edge := "/api/v1/nodes/edge/worker-versions/"
	r = call("GET", edge+"preview?"+url.Values{"provider": {"codex"}, "version": {workerTarget}}.Encode(), "", "", "reader")
	if got := decode[ports.WorkerVersionReceipt](t, r.Data); got.Result != "preview" || got.Before != workerOld {
		t.Fatalf("preview: %+v", got)
	}
	r = call("POST", edge+"upgrade", upgrade, key, "reader")
	requireReply(t, r, ports.ErrForbidden)
	r = call("POST", "/api/v1/nodes/peer/worker-versions/upgrade", upgrade, key, "operator")
	requireReply(t, r, ports.ErrForbidden)
	r = call("POST", "/api/v1/nodes/disabled/worker-versions/upgrade", upgrade, "disabled", "operator")
	requireReply(t, r, ports.ErrUnsupportedCapability)
	r = call("POST", "/api/v1/nodes/legacy/worker-versions/upgrade", upgrade, "legacy", "operator")
	requireReply(t, r, ports.ErrUnsupportedCapability)
	r = call("POST", edge+"upgrade", strings.Replace(upgrade, "true", "false", 1), key, "operator")
	requireReply(t, r, ports.ErrUsage)
	if store != nil {
		_, err = store.Pool.Exec(ctx, `INSERT INTO ato_cluster.tasks
			(task_id,node_id,repo,base_commit,spec_sha256,raw_spec,frozen,local_task_id,reserved)
			VALUES('worker-test','edge','repo','base','digest','{}','{}','local-worker-test',true)`)
		must(t, err)
		r = call("POST", edge+"upgrade", upgrade, key, "operator")
		requireReply(t, r, ports.ErrBusy)
		_, err = store.Pool.Exec(ctx, `DELETE FROM ato_cluster.tasks WHERE task_id='worker-test'`)
		must(t, err)
	}
	r = call("POST", edge+"upgrade", upgrade, key, "operator")
	got := decode[ports.WorkerVersionReceipt](t, r.Data)
	if !r.OK || got.Node != observations[0].Binding || got.Result != "upgraded" || got.After != workerTarget {
		t.Fatalf("upgrade did not reach selected node: %+v / %+v", r.Error, got)
	}
	afterCall := calls["edge"].Load()
	r = call("POST", edge+"upgrade", upgrade, key, "operator")
	if replay := decode[ports.WorkerVersionReceipt](t, r.Data); replay != got || calls["edge"].Load() != afterCall {
		t.Fatalf("replay %+v, RPC count %d then %d", replay, afterCall, calls["edge"].Load())
	}
	r = call("POST", edge+"upgrade", strings.Replace(upgrade, workerTarget, "2.0.0", 1), key, "operator")
	requireReply(t, r, ports.ErrRequestConflict)
	r = call("GET", edge+"receipt?request_id="+key, "", "", "operator")
	if status := decode[ports.WorkerVersionReceipt](t, r.Data); status != got || calls["edge"].Load() != afterCall {
		t.Fatalf("stored controller receipt: %+v", status)
	}
	nodeStatus, err := rpc.ManageWorkerVersion(ctx, got.Node, ports.OpWorkerVersionStatus, ports.WorkerVersionRequest{Key: ports.RequestKey(key), Owner: "operator"})
	must(t, err)
	if nodeStatus != got {
		t.Fatalf("node receipt: %+v", nodeStatus)
	}
	if _, err := os.Stat(filepath.Join(managers["peer"].Adapter.Config.WorkerReleaseRoot, "state.json")); !os.IsNotExist(err) {
		t.Fatalf("peer changed: %v", err)
	}
	if calls["peer"].Load() != 0 {
		t.Fatalf("unexpected peer calls: %d", calls["peer"].Load())
	}
}
