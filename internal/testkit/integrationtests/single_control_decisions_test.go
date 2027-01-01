package integrationtests

import (
	"context"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	stdsignal "os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/observer"
	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/core/verification"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/testkit/testfixture/socketdir"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func TestSingleControlDecisions(t *testing.T) {
	t.Setenv("ATO_INTEGRATION_GIT", "1")
	t.Run("desktop", desktopDecisions)
	t.Run("sqlite", func(t *testing.T) { singleControlDecisions(t, false) })
	if os.Getenv("ATO_INTEGRATION_POSTGRES") == "1" {
		t.Run("postgres", func(t *testing.T) { singleControlDecisions(t, true) })
	}
}

func TestDecisionReloadListener(t *testing.T) {
	i := slices.Index(os.Args, "--")
	if i < 0 {
		return
	}
	ctx, stop := stdsignal.NotifyContext(t.Context(), syscall.SIGTERM)
	defer stop()
	if code := cli.Run(ctx, cli.Options{}, os.Args[i+1:]); code != 0 {
		t.Fatalf("controller listener exited with code %d", code)
	}
}

// Use the real configured listener to commit the policy via SIGHUP. The
// fixture scheduler joins that revision, as a separate scheduler process does.
func decisionReloadListener(t *testing.T, config map[string]any) func(*testing.T) {
	t.Helper()
	dir := socketdir.New(t)
	path, socket, logPath := filepath.Join(dir, "controller.json"), filepath.Join(dir, "http.sock"), filepath.Join(dir, "listener.log")
	write := func(t *testing.T) {
		t.Helper()
		must(t, os.WriteFile(path, []byte(jsonText(t, config)), 0600))
	}
	write(t)
	exe, err := os.Executable()
	must(t, err)
	log, err := os.Create(logPath)
	must(t, err)
	defer log.Close()
	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestDecisionReloadListener$", "--", "cluster", "serve", "--config", path, "--uds", socket)
	cmd.Env = []string{"HOME=" + dir, "ATO_HOME=" + filepath.Join(dir, "ato"),
		"CODEX_HOME=" + filepath.Join(dir, "codex"), "PATH=" + os.Getenv("PATH"), "TMPDIR=" + os.TempDir(), "LC_ALL=C"}
	for _, name := range []string{"ATO_CLUSTER_DECISION_LOCAL", "ATO_CLUSTER_DECISION_WEST", "ATO_CLUSTER_DECISION_DSN",
		"ATO_SERVER_TOKEN_DECISION_0", "ATO_SERVER_TOKEN_DECISION_1"} {
		if value, ok := os.LookupEnv(name); ok {
			cmd.Env = append(cmd.Env, name+"="+value)
		}
	}
	cmd.Stdout, cmd.Stderr = log, log
	must(t, cmd.Start())
	done := make(chan error, 1)
	go func() { done <- cmd.Wait(); close(done) }()
	t.Cleanup(func() {
		defer cancel()
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("controller listener: %v", err)
			}
		case <-time.After(5 * time.Second):
			cancel()
			<-done
			t.Error("controller listener did not stop")
		}
	})
	wait := func(t *testing.T, ready func(string) bool) {
		t.Helper()
		for deadline := time.Now().Add(6 * time.Second); time.Now().Before(deadline); {
			raw, err := os.ReadFile(logPath)
			must(t, err)
			if ready(string(raw)) {
				return
			}
			select {
			case err := <-done:
				t.Fatalf("controller failed: %v\n%s", err, raw)
			case <-time.After(20 * time.Millisecond):
			}
		}
		raw, _ := os.ReadFile(logPath)
		t.Fatalf("controller readiness or reload timed out: %s", raw)
	}
	wait(t, func(string) bool {
		info, err := os.Stat(socket)
		return err == nil && info.Mode()&os.ModeSocket != 0
	})
	generation := 1
	return func(t *testing.T) {
		t.Helper()
		write(t)
		must(t, cmd.Process.Signal(syscall.SIGHUP))
		generation++
		want := fmt.Sprintf("config reload succeeded (generation %d)", generation)
		wait(t, func(log string) bool { return strings.Contains(log, want) })
	}
}

func TestDecisionExecutor(t *testing.T) {
	i := slices.Index(os.Args, "--")
	if i < 0 {
		return
	}
	root := os.Getenv("HOME")
	path := filepath.Join(root, "tasks.db")
	codec := contract.Codec{Exec: platform.Executor{}, ATOHome: filepath.Join(root, "ato")}
	store, err := sqlite.OpenLocal(t.Context(), path, codec, "synthetic", false, platform.Inspector{})
	must(t, err)
	defer store.Close()
	f := &localFixture{root: root, path: path, store: store, ctx: t.Context(), process: &fakeProcess{children: platform.Inspector{}}}
	env := schedulerRuntime(t, f, codec)
	// Only the offline agents are fixtures. Launch, check execution, review
	// binding, settlement, node journal and transport are production paths.
	worker := workflowFixtureWorker(func(ctx context.Context, req ports.WorkerRequest) (ports.WorkerResult, error) {
		// A rehearsal can partition the RPC link after the worker starts.
		gate := filepath.Join(root, "hold-worker")
		if _, err := os.Stat(gate); err == nil {
			started := filepath.Join(root, "executing-"+string(req.Dispatch.Run.RunID))
			if err := os.WriteFile(started, nil, 0600); err != nil {
				return ports.WorkerResult{}, err
			}
			for deadline := time.Now().Add(45 * time.Second); ; {
				if _, err := os.Stat(gate); os.IsNotExist(err) {
					break
				}
				if time.Now().After(deadline) {
					return ports.WorkerResult{}, context.DeadlineExceeded
				}
				select {
				case <-ctx.Done():
					return ports.WorkerResult{}, ctx.Err()
				case <-time.After(30 * time.Millisecond):
				}
			}
		}
		if _, err := os.Stat(filepath.Join(root, "ask")); err == nil {
			return ports.WorkerResult{Reported: true, Status: ports.WorkerNeedsInput, Summary: "Select a fixture", Blocker: "fixture choice required"}, nil
		}
		data := []byte("print('first')\n")
		if _, err := os.Stat(filepath.Join(root, "approved")); err == nil {
			data = []byte("print('corrected')\n")
		}
		report := ports.WorkerResult{Reported: true, Status: ports.WorkerCompleted}
		for _, item := range req.RepairItems {
			report.RepairChecks = append(report.RepairChecks, ports.WorkerRepairCheck{ItemID: item.ID, Verified: true, Path: "app.py", Lines: "L1", Observation: fixtureObservation(item, "corrected fixture output ")})
		}
		return report, os.WriteFile(filepath.Join(req.Worktree, "app.py"), data, 0600)
	})
	env.executor.Workers[ports.ProviderCodex] = worker
	env.executor.Proof, env.executor.Publication = store, store
	env.executor.Packages = verification.Packages{Git: env.repository, Exec: platform.Executor{}, Env: []string{}}
	env.executor.Reviewers = map[ports.ProviderKind]ports.ReviewAdapter{ports.ProviderClaude: fixtureReviewFunc(func(req ports.ReviewRequest) ports.ReviewResult {
		result := regressionVerdict("approve")
		if _, err := os.Stat(filepath.Join(root, "approved")); os.IsNotExist(err) {
			result = regressionVerdict("request_changes", regressionFinding("BRANCH"))
		}
		return fixtureCoverage(t, req, []ports.Criterion{{ID: "fixture"}}, result)
	})}
	identity, e := (platform.Inspector{}).Identify(t.Context(), os.Getpid())
	must(t, e)
	f.process.self = &identity
	env.executor.Inspector = platform.Inspector{}
	handled, err := runtime.ServeExecutor(t.Context(), os.Args[i+1:], store, env.executor)
	must(t, err)
	if !handled {
		t.Fatal("missing launch gate")
	}
}

type decisionStore interface {
	deploymentStore
	ParentCommand(context.Context, ports.TaskID, ports.CommandID) (ports.ParentCommand, error)
	ReleaseParent(context.Context, ports.TaskLease) error
}

type decisionDeployment struct {
	decisionStore
	service   cluster.Service
	scheduler cluster.Scheduler
	sites     []*maintenanceFixture
	actor     auth.Principal
	down      *atomic.Bool
	policy    func(*testing.T, string, string)
}

func bindDecisionSite(t *testing.T, f *maintenanceFixture, client cluster.NodeAuthorityBackend, digest ports.SHA256) {
	t.Helper()
	ctx := t.Context()
	node := f.node.Binding
	now := time.Now().UTC()
	obs := ports.NodeObservation{Binding: node, Capacity: 1, Repositories: []ports.RepoAlias{f.repo.Alias},
		Ready: true, Current: true, ObservedAt: &now, Runtime: &ports.RuntimeInstance{Binding: &node,
			Declaration: ports.RuntimeDeclaration{Policy: ports.ObserverOnly, Handover: ports.RuntimeHandoverVersion}}}
	obs.Capabilities.WorkerDiagnostics = []ports.WorkerDiagnostic{{Provider: ports.ProviderCodex, Protocol: "batch", Declared: true, Selection: "selected", SelectedVersion: "1.2.3", VersionSource: "cli_version"}}

	f.node.Observation = func(context.Context) (ports.NodeObservation, error) {
		view := obs
		view.ObservedAt = new(time.Now().UTC())
		return view, nil
	}
	must(t, client.BindNodeHeartbeat(ctx, obs, []ports.Repository{f.repo}, digest))
	f.node.Authority = client
	f.node.BoardObservations = f.store.BoardObservations
	codec := contract.Codec{Exec: platform.Executor{}, ATOHome: filepath.Join(f.root, "ato")}
	f.node.Codec = codec
	h := &host.RuntimeHost{App: f.app, Queries: f.queries, Node: &node}
	env := schedulerRuntime(t, f.localFixture, codec)
	f.app.Worktrees, f.app.Products, f.queries.Git = env.repository, env.repository, env.repository
	binary, err := os.Executable()
	must(t, err)
	executable := filepath.Join(f.root, "runner")
	must(t, os.WriteFile(executable, []byte("#!/bin/sh\nexec '"+strings.ReplaceAll(binary, "'", "'\\''")+"' -test.run='^TestDecisionExecutor$' -- \"$@\"\n"), 0700))
	identity, e := (platform.Inspector{}).Identify(ctx, os.Getpid())
	must(t, e)
	f.process.self = &identity
	f.process.children = platform.Inspector{}
	actual := &runtime.Launcher{Rows: f.store, Runs: f.store, Inspector: platform.Inspector{}, Locks: platform.Locks{}, RuntimeRoot: filepath.Join(f.root, "runtime"), Executable: executable, Environment: []string{"HOME=" + f.root, "PATH=/usr/bin:/bin:/opt/homebrew/bin"}}
	launcher := actual
	local := cluster.LocalNodeRuntime{Store: f.store, Journal: f.node.Journal, Git: env.repository, Host: h, Launcher: launcher, GitAuthority: client}
	f.node.Runtime = local
	f.node.Parent = &cluster.ParentNode{Authority: client, Mirror: env.authority,
		Backend:     parent.LocalBackend{Store: f.store, Git: env.repository, Launcher: launcher, Runtime: h, Live: h.SyncMemberLive},
		Integration: parent.GitIntegration{Git: env.repository}, Bundles: cluster.Bundles{Directory: filepath.Join(f.root, "bundles"), Locks: platform.Locks{}}, Runtime: local}

	f.app.Locks = platform.Locks{}
}

func openDecisionDeployment(t *testing.T, shared bool) decisionDeployment {
	t.Helper()
	d, enroll, _ := prepareDecisionDeployment(t, shared, true)
	enroll()
	return d
}

func prepareDecisionDeployment(t *testing.T, shared, embedded bool) (decisionDeployment, func(), map[string]any) {
	t.Helper()
	ctx := t.Context()
	edge, peer := newMaintenanceSite(t, "local", "local"), newMaintenanceSite(t, "local", "west")
	b, other := edge.node.Binding, peer.node.Binding
	git := fixtureGit(t, edge.localFixture)
	git(peer.repo.Root, "fetch", edge.repo.Root, string(edge.spec.Base))
	git(peer.repo.Root, "reset", "--hard", string(edge.spec.Base))
	git(edge.repo.Root, "branch", "-M", "main")
	git(peer.repo.Root, "branch", "-M", "main")

	tokens := map[ports.NodeID]string{b.Node: fixtureNodeToken, other.Node: fixtureNodeToken + "-peer"}
	alias := edge.repo.Alias
	configs := map[ports.NodeID]record.ClusterNodeConfig{}
	rawNodes, policyNodes := map[ports.NodeID]any{}, map[ports.NodeID]any{}
	config := map[string]any{"cluster_id": b.Cluster, "allowed_hosts": []string{"localhost"}, "nodes": rawNodes}
	grants := map[ports.NodeID][]ports.RepoAlias{}
	endpoints := map[ports.NodeID]cluster.NodeEndpoint{}
	var down atomic.Bool
	listener := httptest.NewUnstartedServer(nil)
	serve := cluster.RPCHandler{Node: peer.node, ControllerToken: tokens[other.Node], AllowedHosts: map[string]bool{listener.Listener.Addr().String(): true}}
	listener.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			http.Error(w, "offline", http.StatusServiceUnavailable)
			return
		}
		serve.ServeHTTP(w, r)
	})
	here := httptest.NewUnstartedServer(nil)
	here.Config.Handler = cluster.RPCHandler{Node: edge.node, ControllerToken: tokens[b.Node], AllowedHosts: map[string]bool{here.Listener.Addr().String(): true}}
	for _, srv := range []*httptest.Server{here, listener} {
		srv.StartTLS()
		t.Cleanup(srv.Close)
	}
	for id, token := range tokens {
		grants[id] = []ports.RepoAlias{alias}
		configs[id] = record.ClusterNodeConfig{Capacity: 2, Repositories: grants[id], TokenSHA: contract.SHA256([]byte(token))}
		env := "ATO_CLUSTER_DECISION_" + strings.ToUpper(string(id))
		t.Setenv(env, token)
		srv := here
		if id == other.Node {
			srv = listener
		}
		url := srv.URL
		endpoints[id] = cluster.NodeEndpoint{URL: url, Token: token}
		ca := filepath.Join(t.TempDir(), "ca.pem")
		must(t, os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0600))
		rawNodes[id] = map[string]any{"url": url, "ca_file": ca, "token_env": env, "repositories": grants[id], "capacity": 2}
		policyNodes[id] = map[string]any{"url": url, "token_sha256": configs[id].TokenSHA, "repositories": grants[id], "capacity": 2}
	}

	var ledger decisionStore
	var backend cluster.NodeAuthorityBackend
	scopes := []ports.Scope{ports.ScopeRead, ports.ScopeControl, ports.ScopeHuman, ports.ScopeMaintain}
	slices.Sort(scopes)
	rawPrincipals, policyPrincipals := map[string]any{}, map[string]any{}
	for i, id := range []string{"codex", "other-reviewer"} {
		env := fmt.Sprintf("ATO_SERVER_TOKEN_DECISION_%d", i)
		token := fmt.Sprintf("%s-%d", fixturePrincipalToken, i)
		t.Setenv(env, token)
		rawPrincipals[id] = map[string]any{"token_env": env, "grants": grants, "scopes": scopes, "personal": true}
		policyPrincipals[id] = map[string]any{"token_sha256": contract.SHA256([]byte(token)), "grants": grants, "scopes": scopes, "personal": true}
	}
	owner := rawPrincipals["codex"].(map[string]any)
	targets := map[string][]string{"codex": {fixtureNotificationCodex}}
	owner["notification_targets"] = targets
	policyPrincipals["codex"].(map[string]any)["codex_target_sha256"] = []ports.SHA256{contract.SHA256([]byte(fixtureNotificationCodex))}
	config["principals"] = rawPrincipals
	doc := map[string]any{"nodes": policyNodes, "principals": policyPrincipals}
	policy, err := (contract.Codec{}).CanonicalJSON(ports.JSONDocument(jsonText(t, doc)))
	must(t, err)
	var install func(ports.JSONDocument) error
	var reload func(context.Context, ports.JSONDocument) error
	var verifyRevision func(*testing.T, ports.JSONDocument)
	if shared {
		pool, dbctx := privatePostgres(t)
		t.Setenv("ATO_CLUSTER_DECISION_DSN", pool.Config().ConnString())
		config["dsn_env"] = "ATO_CLUSTER_DECISION_DSN"
		verifyRevision = func(t *testing.T, raw ports.JSONDocument) {
			t.Helper()
			var saved ports.SHA256
			must(t, pool.QueryRow(ctx, "SELECT policy_sha256 FROM ato_cluster.meta WHERE singleton").Scan(&saved))
			if saved != contract.SHA256(raw) {
				t.Fatal("listener did not publish persistent authorization")
			}
		}
		db := initPostgresController(t, dbctx, pool, b.Cluster, configs, policy)
		must(t, db.EnsureLifecycle(dbctx))
		ledger, backend = db, host.WrapPostgresNodeAuthority(db)
		reload = db.ReloadPolicy
		install = func(policy ports.JSONDocument) error {
			_, err := pool.Exec(ctx, "UPDATE ato_cluster.meta SET policy=$1::jsonb WHERE singleton", string(policy))
			return err
		}
	} else {
		db := &sqlite.Controller{Cluster: b.Cluster, Path: filepath.Join(t.TempDir(), "authority.db"), Policy: policy, Codec: contract.Codec{}}
		config["sqlite_path"] = db.Path
		verifyRevision = func(t *testing.T, raw ports.JSONDocument) {
			t.Helper()
			fresh := &sqlite.Controller{Cluster: b.Cluster, Path: db.Path, Policy: raw, Codec: contract.Codec{}}
			must(t, fresh.Open(ctx))
			must(t, fresh.Close())
		}
		_, err = db.Initialize(ctx)
		must(t, err)
		must(t, db.Open(ctx))
		t.Cleanup(func() { must(t, db.Close()) })
		ledger, backend = db, db
		reload = db.ReloadPolicy
		install = func(policy ports.JSONDocument) error {
			db.Policy = policy
			return nil
		}
	}
	listenerReload := decisionReloadListener(t, config)
	join := func(t *testing.T, raw ports.JSONDocument) {
		t.Helper()
		listenerReload(t)
		verifyRevision(t, raw)
		must(t, reload(ctx, raw))
	}
	// Rotate only the public grants in the isolated authority fixture at
	// deterministic dispatch boundaries. Leave node and owner grants intact.
	hot := false
	change := func(t *testing.T, actor, field string) {
		t.Helper()
		if field == "" {
			if hot {
				delete(rawPrincipals["other-reviewer"].(map[string]any), "tool_profile")
				owner["notification_targets"] = targets
				join(t, policy)
				hot = false
				return
			}
			must(t, install(policy))
			return
		}
		var next map[string]any
		must(t, json.Unmarshal(policy, &next))
		principal := next["principals"].(map[string]any)[actor].(map[string]any)
		if field == "tool_profile" {
			principal[field] = auth.ToolProfileRouter
		} else {
			delete(principal, field)
		}
		raw, err := contract.CanonicalJSON([]byte(jsonText(t, next)))
		must(t, err)
		if field == "codex_target_sha256" || field == "tool_profile" {
			if field == "codex_target_sha256" {
				delete(owner, "notification_targets")
			} else {
				rawPrincipals[actor].(map[string]any)["tool_profile"] = auth.ToolProfileRouter
			}
			join(t, raw)
			hot = true
			return
		}
		must(t, install(raw))
	}
	bind := func(f *maintenanceFixture, client cluster.NodeAuthorityBackend) {
		bindDecisionSite(t, f, client, configs[f.node.Binding.Node].TokenSHA)
	}
	bind(edge, backend)
	proxyServer := httptest.NewUnstartedServer(nil)
	proxy, err := cluster.NewNodeProxyHandler(cluster.NodeProxyHandlerConfig{Backend: backend, AllowedHosts: map[string]bool{proxyServer.Listener.Addr().String(): true}, NodeTokens: map[ports.NodeID]string{other.Node: tokens[other.Node]}})
	must(t, err)
	proxyServer.Config.Handler = proxy
	proxyServer.Start()
	t.Cleanup(func() { proxyServer.Close(); must(t, proxy.Close()) })
	client, err := cluster.NewNodeProxyClient(cluster.NodeProxyClientConfig{Cluster: b.Cluster, Node: other.Node, ControllerURL: proxyServer.URL, AllowHTTP: true, Token: tokens[other.Node]})
	must(t, err)
	t.Cleanup(func() { must(t, client.Close()) })
	enroll := func() { bind(peer, client) }

	rpc := cluster.RPCClient{Cluster: b.Cluster, HTTP: listener.Client(), Endpoints: endpoints}
	actor := auth.Principal{Name: "codex", Authority: ports.ClusterAuthority, Personal: true, Scopes: map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeHuman: true, ports.ScopeControl: true, ports.ScopeMaintain: true},
		NotificationTargets: map[ports.NotificationChannel][]string{ports.ChannelFeishu: {"fixture/cli_fixture/oc_fixture"}, ports.ChannelCodex: {fixtureNotificationCodex}}}
	permissions := cluster.PrincipalGrant{Scopes: actor.Scopes, Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{b.Node: {alias: true}, other.Node: {alias: true}}}
	principals := map[ports.PrincipalID]cluster.PrincipalGrant{actor.Name: permissions}
	// The embedded decision and board suites also exercise the trusted
	// in-process path. A standalone controller has only configured endpoints.
	if embedded {
		rpc.Local = edge.node
		delete(endpoints, b.Node)
		principals[auth.LocalCaller().Principal] = permissions
	}
	service, scheduler, err := cluster.NewController(ledger, ledger, ledger, rpc, principals, "decision-controller", time.Minute, 10*time.Second)
	must(t, err)
	service.LocalSite = rpc.Local
	service.Origin = host.SubmissionOrigin
	return decisionDeployment{ledger, service, scheduler, []*maintenanceFixture{edge, peer}, actor, &down, change}, enroll, maps.Clone(config)
}

func singleControlDecisions(t *testing.T, shared bool) {
	d := openDecisionDeployment(t, shared)
	bindDecisionSession(t)
	for _, site := range d.sites {
		t.Run(string(site.node.Binding.Node), func(t *testing.T) {
			d.siteDecisions(t, site, "")
			d.finalGate(t, site)
		})
	}
}

func (d decisionDeployment) reviewer(t *testing.T) (context.Context, ports.Caller) {
	t.Helper()
	p := d.actor
	p.Name = "other-reviewer"
	principals := d.service.Auth.(cluster.Grants).Principals
	principals[p.Name] = principals[d.actor.Name]
	t.Cleanup(func() { delete(principals, p.Name) })
	return auth.WithPrincipal(t.Context(), p), auth.NetworkCaller(p, ports.OriginREST, ports.ClusterAuthority)
}

func (d decisionDeployment) denyQueued(t *testing.T, id ports.TaskID, queued ports.ControlReceipt, err error, changed string) {
	t.Helper()
	must(t, err)
	if queued.Command == nil {
		t.Fatal("decision was not queued")
	}
	ctx := t.Context()
	pending, err := d.PendingCommand(ctx, id)
	must(t, err)
	if pending == nil || pending.ID != *queued.Command || pending.Principal != "other-reviewer" {
		t.Fatalf("decision lost its operator: %+v", pending)
	}
	d.policy(t, "other-reviewer", changed)
	defer d.policy(t, "", "")
	_, err = d.scheduler.Tick(ctx)
	must(t, err)
	history, err := d.CommandHistory(ctx, id, ports.InputPage{})
	must(t, err)
	last := history.Items[len(history.Items)-1]
	if last.ID != *queued.Command || last.State != ports.CommandFailed || !strings.Contains(string(last.Result), string(ports.ErrForbidden)) {
		t.Fatalf("revoked %s took effect: %+v", pending.Kind, last)
	}
}

// Interleave a grant change with the real authority callback, including
// the loopback node's reverse proxy. No execution response is substituted.
type withdrawMemberDecision struct {
	cluster.ParentNodeAuthority
	withdraw func()
}

func (w *withdrawMemberDecision) WithParentFence(ctx context.Context, fence ports.ParentFence, node ports.NodeBinding, stop bool, fn func(context.Context, ports.ParentSnapshot) error) error {
	if fence.Effect != "" && w.withdraw != nil {
		w.withdraw()
		w.withdraw = nil
	}
	return w.ParentNodeAuthority.WithParentFence(ctx, fence, node, stop, fn)
}

// Simulate losing the node between the durable journal commit and the
// first host write. The actual node journal survives the next scheduler tick.
type interruptedDecision struct {
	ports.NodeJournal
	reserved bool
}

func (j *interruptedDecision) ReserveCommand(ctx context.Context, entry ports.JournalEntry) (ports.JournalEntry, error) {
	saved, err := j.NodeJournal.ReserveCommand(ctx, entry)
	if err == nil {
		j.reserved = true
		return ports.JournalEntry{}, contract.Error(ports.ErrNodeUnavailable, nil)
	}
	return saved, err
}

func (d decisionDeployment) recoverReservation(t *testing.T, site *maintenanceFixture, id ports.TaskID, queued ports.ControlReceipt, err error) {
	t.Helper()
	must(t, err)
	ctx := t.Context()
	j := &interruptedDecision{NodeJournal: site.node.Journal}
	site.node.Journal = j
	_, err = d.scheduler.Tick(ctx)
	site.node.Journal = j.NodeJournal
	must(t, err)
	unknown, err := d.PendingCommand(ctx, id)
	must(t, err)
	if !j.reserved || unknown == nil || unknown.State != ports.CommandUnknown || !ports.Equal(&unknown.ID, queued.Command) {
		t.Fatalf("reservation was not durable: %+v", unknown)
	}
	_, err = d.scheduler.Tick(ctx)
	must(t, err)
	pending, err := d.PendingCommand(ctx, id)
	must(t, err)
	log, err := d.CommandHistory(ctx, id, ports.InputPage{})
	must(t, err)
	last := log.Items[len(log.Items)-1]
	if pending != nil || last.ID != unknown.ID || last.State != ports.CommandFailed || !strings.Contains(string(last.Result), string(ports.ErrLaunchFailed)) {
		t.Fatalf("reservation without host admission did not settle: %+v", last)
	}
}

func (d decisionDeployment) decisionInbox(ctx context.Context, id ports.TaskID) (ports.Page[ports.Question], error) {
	if d.service.LocalSite != nil {
		operator := auth.LocalCaller()
		operator.Authority = ports.ClusterAuthority
		return d.service.Inbox(ctx, operator, ports.InboxRequest{})
	}
	operator := auth.NetworkCaller(d.actor, ports.OriginCLI, ports.ClusterAuthority)
	return d.service.Inbox(ctx, operator, ports.InboxRequest{Target: &ports.TaskTarget{TaskID: id}, CurrentOnly: true})
}

func (d decisionDeployment) siteDecisions(t *testing.T, site *maintenanceFixture, controllerFile string) ports.DecisionReceipt {
	ctx := auth.WithPrincipal(t.Context(), d.actor)
	caller := auth.NetworkCaller(d.actor, ports.OriginREST, ports.ClusterAuthority)
	siteID := site.node.Binding.Node
	edge := d.sites[0]
	actorCLI := auth.NetworkCaller(d.actor, ports.OriginCLI, ports.ClusterAuthority)
	submit := func(key ports.RequestKey, spec map[string]any) ports.TaskID {
		t.Helper()
		spec["schema_version"], spec["repo"], spec["base_ref"] = 1, site.repo.Alias, edge.spec.Base
		if controllerFile != "" {
			path := filepath.Join(t.TempDir(), "decision.json")
			must(t, os.WriteFile(path, []byte(jsonText(t, spec)), 0600))
			f := entrySurfaces{t: t, ctx: ctx, config: controllerFile}
			return f.taskID(f.cli("run", "--node", string(siteID), "--repo", "@"+string(site.repo.Alias),
				"--spec", path, "--request-id", string(key)))
		}
		q := ports.SubmitRequest{Key: &key, SpecSource: ports.SpecSource{RawSpec: ports.JSONDocument(jsonText(t, spec)), RepoAlias: site.repo.Alias}}
		var receipt ports.SubmissionReceipt
		var err error
		if d.service.LocalSite == site.node {
			q.LocalRepoPath = edge.repo.Root
			receipt, err = d.service.SubmitLocal(ctx, actorCLI, q, site.node)
		} else {
			q.Node = &siteID
			receipt, err = d.service.Submit(ctx, actorCLI, q)
		}
		must(t, err)
		return receipt.Task.ID
	}
	must(t, os.WriteFile(filepath.Join(site.root, "ask"), nil, 0600))
	spec := map[string]any{"reviewer": map[string]any{"agent": map[string]any{"kind": "claude"}, "max_review_rounds": 1}, "worker_contract": map[string]any{
		"objective": "verify temporary product", "scope": "isolated checkout", "authorization": "fixture only",
		"acceptance": []any{map[string]any{"id": "fixture", "kind": "manual", "description": "inspect offline work"}}}}
	id := submit(ports.RequestKey("admit-"+siteID), spec)
	wait := func(state ports.TaskState) ports.ClusterTask {
		t.Helper()
		deadline := time.Now().Add(25 * time.Second)
		for {
			_, err := d.scheduler.Tick(ctx)
			must(t, err)
			row, err := d.ClusterTask(ctx, id)
			must(t, err)
			command, err := d.PendingCommand(ctx, id)
			must(t, err)
			if row.Status == state && !row.Placement.Reserved && command == nil {
				must(t, site.node.RecordHeartbeat(ctx, d.decisionStore))
				return row
			}
			if time.Now().After(deadline) || !row.Placement.Reserved && command == nil && row.Snapshot != nil {
				raw, _ := filepath.Glob(filepath.Join(site.root, "runtime", string(id), "*", "runner.log"))
				for _, p := range raw {
					body, _ := os.ReadFile(p)
					t.Logf("offline executor %s", body)
				}
				t.Fatalf("expected %s on %s, observed %s, fault %v, pending %v, snapshot %s", state, siteID, row.Status, row.Fault, command, row.Snapshot.Document)
			}
			time.Sleep(60 * time.Millisecond)
		}
	}
	initial := wait("waiting_input")
	page, err := d.decisionInbox(ctx, id)
	must(t, err)
	if len(page.Items) != 1 || page.Items[0].TaskID != id || page.Items[0].Occurrence == nil {
		t.Fatalf("ordinary inbox: %+v", page)
	}
	question := page.Items[0]
	if site != edge {
		d.down.Store(true)
		cache, err := d.service.Status(ctx, caller, ports.StatusRequest{Target: ports.TaskTarget{TaskID: id}})
		must(t, err)
		if cache.Execution.Current || cache.Execution.Source != "cluster_snapshot" || cache.Execution.Activity == ports.ObservationWitnessed {
			t.Fatalf("disconnected execution advertised as current: %+v", cache.Execution)
		}
		gaps, err := d.service.ActionItems(ctx, caller, ports.ActionItemsRequest{})
		must(t, err)
		if len(gaps.Items) != 1 || gaps.Items[0].Freshness != "last_known" || gaps.Items[0].Occurrence == nil || gaps.Items[0].Occurrence.ID != question.Occurrence.ID {
			t.Fatalf("lost last confirmed occurrence: %+v", gaps)
		}
		if len(gaps.MissingSources) != 1 || gaps.MissingSources[0].TaskID != id || gaps.MissingSources[0].Source != string(siteID) || gaps.MissingSources[0].Code != "source_unavailable" {
			t.Fatalf("remote outage not visible: %+v", gaps)
		}
		offline, err := d.decisionInbox(ctx, id)
		if d.service.LocalSite == nil {
			// The TLS listener returns a plain HTTP 503 without the expected
			// node envelope. A targeted read must reject that response.
			requireCode(t, err, ports.ErrNodeProtocolError)
		} else {
			must(t, err)
			if len(offline.Items) != 0 || len(offline.Unavailable) != 1 || offline.Unavailable[0].Node != siteID || offline.InboxTotal != nil {
				t.Fatalf("partial inbox %+v", offline)
			}
		}
		d.down.Store(false)
		must(t, site.node.RecordHeartbeat(ctx, d.decisionStore))
	}
	action, err := d.service.ActionItems(ctx, caller, ports.ActionItemsRequest{Node: &siteID})
	must(t, err)
	if len(action.MissingSources) != 0 || len(action.Items) != 1 || action.Items[0].Freshness != "current" || action.Items[0].Occurrence == nil || action.Items[0].Occurrence.ID != question.Occurrence.ID {
		t.Fatalf("aggregate: %+v", action)
	}
	board := application.ExecutionBoard{Reader: d.service}
	card, err := board.Group(ctx, caller, id)
	must(t, err)
	if card.Root.DisplayPhase != ports.PhaseNeedsInput || card.Root.Responsible != ports.ResponsibleHuman || len(card.Root.Questions) != 1 ||
		card.Root.Questions[0].OccurrenceID != question.Occurrence.ID || !card.Root.AssignedToMe || card.Root.RunID == nil || !ports.Equal(card.Root.RunID, question.RunID) {
		t.Fatalf("incorrect wait: %+v", card.Root)
	}
	submissionGateway := host.NewClusterGateway(d.service, ports.InsightPricing{}, nil)
	notifications := submissionGateway.Backend.Notification.(application.BoardNotifications)
	notifications.Board = submissionGateway.Backend.Board
	origin, err := submissionGateway.Backend.SubmissionOrigin(ctx, ports.TaskBinding{ID: id, Kind: ports.StandaloneTask})
	must(t, err)
	if origin.Kind != "codex" || origin.SessionID == nil || *origin.SessionID != fixtureNotificationCodex {
		t.Fatal("lost original channel")
	}
	current, err := d.service.Status(ctx, caller, ports.StatusRequest{Target: ports.TaskTarget{TaskID: id}})
	must(t, err)
	if current.Execution.Source != "node_read" || !current.Execution.Current || current.Run == nil || !ports.Equal(&current.Run.Binding.RunID, card.Root.RunID) {
		t.Fatalf("online evidence is not bound to the same run: %+v", current.Execution)
	}
	if strings.Contains(string(current.Document), fixtureNotificationCodex) {
		t.Fatal("session address sent to execution or status surface")
	}
	notifyDecisionOrigin(t, ctx, notifications, caller, id)
	// Another principal has independently enrolled the same delivery
	// target. Only a single channel claim may cross the send boundary.
	other := d.actor
	other.Name = "other-reviewer"
	principals := d.service.Auth.(cluster.Grants).Principals
	otherCtx, operator := d.reviewer(t)
	duplicate := func(key string) ports.NotificationRoute {
		r, err := notifications.Subscribe(otherCtx, operator, ports.RequestKey(key+"-"+string(siteID)), ports.NotificationRoute{
			Task: id, Channel: ports.ChannelFeishu, Target: other.NotificationTargets[ports.ChannelFeishu][0],
			Events: []ports.BoardNoticeKind{ports.BoardNoticeQuestion, ports.BoardNoticeAcceptance, ports.BoardNoticeCompleted}})
		must(t, err)
		return r
	}
	route, err := notifications.Subscribe(ctx, caller, ports.RequestKey("subscribe-"+siteID), ports.NotificationRoute{
		Task: id, Channel: ports.ChannelFeishu, Target: d.actor.NotificationTargets[ports.ChannelFeishu][0],
		Events: []ports.BoardNoticeKind{ports.BoardNoticeQuestion, ports.BoardNoticeAcceptance}})
	must(t, err)
	notices, err := notifications.Pending(ctx, caller, route.ID)
	must(t, err)
	if len(notices) != 1 || notices[0].OccurrenceID != question.Occurrence.ID {
		t.Fatalf("notification question binding %+v", notices)
	}
	second := duplicate("overlap")
	more, err := notifications.Pending(otherCtx, operator, second.ID)
	must(t, err)
	if len(more) != 1 || more[0].OccurrenceID != question.Occurrence.ID {
		t.Fatalf("second destination occurrence %+v", more)
	}
	notice := notices[0]
	start, err := notifications.Begin(ctx, caller, route.Channel, route.ID, notice.ID)
	must(t, err)
	if start.State != ports.BoardNoticeUncertain {
		t.Fatalf("missing send intent %+v", start)
	}
	_, err = notifications.Begin(ctx, caller, route.Channel, route.ID, notice.ID)
	requireCode(t, err, ports.ErrRequestConflict)
	// No channel acknowledgement: even a fresh subscription must leave
	// the uncertain attempt to its original owner for reconciliation.
	more, err = notifications.Pending(otherCtx, operator, second.ID)
	must(t, err)
	if len(more) != 0 {
		t.Fatal("uncertain question was reoffered by another subscription")
	}
	must(t, notifications.Revoke(otherCtx, operator, second.ID))
	second = duplicate("re-enroll")
	more, err = notifications.Pending(otherCtx, operator, second.ID)
	must(t, err)
	if len(more) != 0 {
		t.Fatal("a replacement subscription repeated the uncertain attempt")
	}
	noTarget := d.actor
	noTarget.NotificationTargets = nil
	_, err = notifications.Receipt(auth.WithPrincipal(ctx, noTarget), caller, route.ID, notice.ID)
	requireCode(t, err, ports.ErrNotFound)
	_, err = notifications.VerifyAttempt(auth.WithPrincipal(ctx, noTarget), caller, route.Channel, route.ID, notice.ID, start.Attempt)
	requireCode(t, err, ports.ErrNotFound)
	for range 2 {
		sent, err := notifications.Confirm(ctx, caller, route.Channel, route.ID, notice.ID, start.Attempt, "om_fixture")
		must(t, err)
		if sent.State != ports.BoardNoticeSent {
			t.Fatalf("missing confirmation %+v", sent)
		}
	}
	notices, err = notifications.Pending(ctx, caller, route.ID)
	must(t, err)
	if len(notices) != 0 {
		t.Fatal("repeated delivery")
	}
	// A second subscription to the original channel must not cross its
	// send fence after an acknowledged question, even after route replacement.
	must(t, notifications.Revoke(otherCtx, operator, second.ID))
	second = duplicate("repeat")
	pending, err := notifications.Pending(otherCtx, operator, second.ID)
	must(t, err)
	if len(pending) != 0 {
		t.Fatal("confirmed question offered to another route")
	}
	must(t, os.Remove(filepath.Join(site.root, "ask")))
	req := ports.AnswerRequest{Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: id}, Key: new(ports.RequestKey("answer-" + siteID))}, QuestionID: question.ID, Answer: "choose fixture", OccurrenceID: question.Occurrence.ID}
	withdrawn := req
	withdrawn.Key = new(ports.RequestKey("answer-revoked-" + siteID))
	withdrawn.Answer = "revoked choice"
	queued, err := d.service.Answer(otherCtx, operator, withdrawn)
	must(t, err)
	// A second question opens on the host after admission. Rejecting the
	// first writer must retain the evidence just reconciled by this tick.
	followup, err := site.store.OpenQuestion(ctx, ports.Question{
		TaskID: initial.Placement.LocalTaskID, Kind: question.Kind, RunID: question.RunID,
		Text: "Which fixture should be checked next?", Reason: question.Reason,
	}, nil)
	must(t, err)
	d.denyQueued(t, id, queued, err, "scopes")
	withdrawn.Key = new(ports.RequestKey("router-answer-" + siteID))
	queued, err = d.service.Answer(otherCtx, operator, withdrawn)
	d.denyQueued(t, id, queued, err, "tool_profile")
	checkpoint, err := d.ClusterTask(ctx, id)
	must(t, err)
	if checkpoint.Snapshot == nil || !strings.Contains(string(checkpoint.Snapshot.Document), string(followup.ID)) {
		t.Fatal("denied answer erased the concurrent question from the controller checkpoint")
	}
	withdrawn.Key = new(ports.RequestKey("reserved-answer-" + siteID))
	queued, err = d.service.Answer(otherCtx, operator, withdrawn)
	must(t, err)
	reservation := &revokeAfterReservation{NodeAuthority: site.node.Authority, revoke: func() error {
		d.policy(t, "other-reviewer", "tool_profile")
		return nil
	}}
	site.node.Authority = reservation
	_, err = d.scheduler.Tick(ctx)
	site.node.Authority = reservation.NodeAuthority
	must(t, err)
	d.policy(t, "", "")
	rejected, err := d.CommandHistory(ctx, id, ports.InputPage{})
	must(t, err)
	refusal := rejected.Items[len(rejected.Items)-1]
	if reservation.revoke != nil || queued.Command == nil || refusal.ID != *queued.Command || refusal.State != ports.CommandFailed ||
		!strings.Contains(string(refusal.Result), string(ports.ErrForbidden)) {
		t.Fatalf("revoked answer crossed the node write boundary: %+v", refusal)
	}
	withdrawn.Key = new(ports.RequestKey("interrupt-answer-" + siteID))
	queued, err = d.service.Answer(otherCtx, operator, withdrawn)
	d.recoverReservation(t, site, id, queued, err)
	open, err := site.store.Question(ctx, question.ID)
	must(t, err)
	if open.State != "open" || open.Decision != nil || !ports.Equal(open.RunID, question.RunID) {
		t.Fatalf("interruption consumed the question: %+v", open)
	}
	if site == edge {
		d.down.Store(true)
	}
	ack, err := d.service.Answer(ctx, caller, req)
	must(t, err)
	_, err = d.scheduler.Tick(ctx)
	must(t, err)
	d.down.Store(false)
	receipt, err := d.service.Answer(ctx, caller, req)
	must(t, err)
	if ack.Command == nil || !ports.Equal(ack.Command, receipt.Command) || receipt.State != ports.EffectApplied {
		t.Fatalf("answer lost: %+v", receipt)
	}
	decision, err := d.service.DecisionReceipt(ctx, caller, ports.DecisionRequest{Target: req.Target, OccurrenceID: req.OccurrenceID})
	must(t, err)
	if decision.Occurrence.TaskID != id || decision.Actor != caller.Principal || decision.Origin != ports.OriginREST {
		t.Fatalf("unbound decision %+v", decision)
	}
	if _, err = notifications.Receipt(ctx, caller, route.ID, notice.ID); err != nil {
		t.Fatalf("authorized question history: %v", err)
	}
	afterAnswer, err := board.Group(ctx, caller, id)
	must(t, err)
	if slices.ContainsFunc(afterAnswer.Root.Questions, func(q ports.ExecutionQuestionRef) bool { return q.OccurrenceID == req.OccurrenceID }) {
		t.Fatal("stale heartbeat sample restored an acknowledged question")
	}
	history, err := d.CommandHistory(ctx, id, ports.InputPage{})
	must(t, err)
	if len(history.Items) != 6 || history.Items[1].State != ports.CommandFailed || history.Items[2].State != ports.CommandFailed ||
		history.Items[3].State != ports.CommandFailed || history.Items[4].State != ports.CommandFailed || history.Items[5].ID != *ack.Command || history.Items[5].State != ports.CommandAcknowledged {
		t.Fatalf("duplicated answers %+v", history)
	}
	conflict := req
	conflict.Answer = "another value"
	_, err = d.service.Answer(ctx, caller, conflict)
	requireCode(t, err, ports.ErrRequestConflict)
	next := req
	next.QuestionID, next.OccurrenceID = followup.ID, followup.Occurrence.ID
	next.Key = new(ports.RequestKey("followup-" + siteID))
	_, err = d.service.Answer(ctx, caller, next)
	must(t, err)
	_, err = d.scheduler.Tick(ctx)
	must(t, err)
	otherDecision, err := d.service.DecisionReceipt(ctx, caller, ports.DecisionRequest{Target: req.Target, OccurrenceID: next.OccurrenceID})
	must(t, err)
	if otherDecision.Occurrence.QuestionID != next.QuestionID || otherDecision.Actor != caller.Principal {
		t.Fatalf("wrong operator or question on the concurrent answer: %+v", otherDecision)
	}
	row, err := d.ClusterTask(ctx, id)
	must(t, err)
	if row.Status != "waiting_input" && row.Status != "blocked" {
		t.Fatalf("unexpected settlement %s", row.Status)
	}
	if row.Status != "completed" {
		_, err = d.service.Resume(ctx, caller, ports.ResumeRequest{Mutation: ports.Mutation{Target: req.Target, Key: new(ports.RequestKey("continue-" + siteID))}})
		must(t, err)
	}
	wait("blocked")
	card, err = board.Group(ctx, caller, id)
	must(t, err)
	if card.Root.Review != "awaiting_review_budget" || card.Root.Reason != "REVIEW_CHANGES_REQUESTED" || card.Root.Responsible != ports.ResponsibleHuman {
		t.Fatalf("review waiting for additional rounds: %+v", card.Root)
	}
	targeted, err := d.service.Inbox(ctx, caller, ports.InboxRequest{Target: &req.Target})
	must(t, err)
	if len(targeted.Items) != 1 || targeted.Items[0].Kind != ports.ReviewBudgetQuestion || targeted.Items[0].Occurrence == nil {
		t.Fatalf("review occurrence: %+v", targeted)
	}
	review := targeted.Items[0]
	req.QuestionID, req.OccurrenceID, req.Answer, req.Key = review.ID, review.Occurrence.ID, "2", new(ports.RequestKey("grant-"+siteID))
	_, err = d.service.Answer(ctx, caller, req)
	must(t, err)
	_, err = d.scheduler.Tick(ctx)
	must(t, err)
	_, err = d.service.Answer(ctx, caller, req)
	must(t, err)
	must(t, os.WriteFile(filepath.Join(site.root, "approved"), nil, 0600))
	queued, err = d.service.Resume(otherCtx, operator, ports.ResumeRequest{Mutation: ports.Mutation{Target: req.Target, Key: new(ports.RequestKey("revoked-repair-" + siteID))}})
	// A router retains submission scope and repository access. Its queued
	// resume still requires the operation allowed by its current profile.
	d.denyQueued(t, id, queued, err, "tool_profile")
	_, err = d.service.Resume(ctx, caller, ports.ResumeRequest{Mutation: ports.Mutation{Target: req.Target, Key: new(ports.RequestKey("repair-" + siteID))}})
	must(t, err)
	wait("completed")
	card, err = board.Group(ctx, caller, id)
	must(t, err)
	if card.Root.DisplayPhase != ports.PhaseAwaitingAcceptance || card.Root.Responsible != ports.ResponsibleHuman {
		t.Fatalf("premature success %+v", card.Root)
	}
	action, err = d.service.ActionItems(ctx, caller, ports.ActionItemsRequest{Node: &siteID})
	must(t, err)
	if len(action.Items) != 1 || action.Items[0].Type != ports.ActionAcceptance || action.Items[0].Occurrence == nil {
		t.Fatalf("approval not bound %+v", action)
	}
	for _, entry := range []struct {
		reader context.Context
		c      ports.Caller
		r      ports.NotificationRoute
	}{{ctx, caller, route}, {otherCtx, operator, second}} {
		rows, err := notifications.Pending(entry.reader, entry.c, entry.r.ID)
		must(t, err)
		if entry.r.ID == route.ID {
			if len(rows) != 1 || rows[0].Kind != ports.BoardNoticeAcceptance {
				t.Fatalf("manual acceptance missing %+v", rows)
			}
			_, err = notifications.Begin(ctx, caller, route.Channel, route.ID, rows[0].ID)
			must(t, err)
		} else if len(rows) != 0 {
			t.Fatal("manual acceptance sent twice")
		}
	}
	first := action.Items[0].Occurrence
	queued, err = d.service.Recheck(otherCtx, operator, ports.RecheckRequest{TaskID: id, Key: new(ports.RequestKey("revoked-check-" + siteID))})
	d.denyQueued(t, id, queued, err, "scopes")
	lateCheck := ports.RecheckRequest{TaskID: id, Key: new(ports.RequestKey("reserved-check-" + siteID))}
	queued, err = d.service.Recheck(otherCtx, operator, lateCheck)
	must(t, err)
	reservation = &revokeAfterReservation{NodeAuthority: site.node.Authority, revoke: func() error {
		d.policy(t, "other-reviewer", "tool_profile")
		return nil
	}}
	site.node.Authority = reservation
	_, err = d.scheduler.Tick(ctx)
	site.node.Authority = reservation.NodeAuthority
	must(t, err)
	d.policy(t, "", "")
	rejected, err = d.CommandHistory(ctx, id, ports.InputPage{})
	must(t, err)
	refusal = rejected.Items[len(rejected.Items)-1]
	if reservation.revoke != nil || queued.Command == nil || refusal.ID != *queued.Command || refusal.State != ports.CommandFailed ||
		!strings.Contains(string(refusal.Result), string(ports.ErrForbidden)) {
		t.Fatalf("revoked recheck did not settle at its final launch fence: %+v", refusal)
	}
	action, err = d.service.ActionItems(ctx, caller, ports.ActionItemsRequest{Node: &siteID})
	must(t, err)
	if len(action.Items) != 1 || action.Items[0].Occurrence == nil || !ports.Equal(action.Items[0].Occurrence.RunID, first.RunID) {
		t.Fatalf("revoked recheck replaced the approval: %+v", action)
	}
	recheck := ports.RecheckRequest{TaskID: id, Key: new(ports.RequestKey("verify-" + siteID))}
	check, err := d.service.Recheck(ctx, caller, recheck)
	must(t, err)
	wait("completed")
	verified, err := d.service.Recheck(ctx, caller, recheck)
	must(t, err)
	if check.Command == nil || !ports.Equal(check.Command, verified.Command) || verified.RunID == nil || ports.Equal(verified.RunID, first.RunID) {
		t.Fatalf("recheck did not bind a fresh, unique run: %+v", verified)
	}
	action, err = d.service.ActionItems(ctx, caller, ports.ActionItemsRequest{Node: &siteID})
	must(t, err)
	if len(action.Items) != 1 || action.Items[0].Occurrence == nil || action.Items[0].Occurrence.ID == first.ID || !ports.Equal(action.Items[0].Occurrence.RunID, verified.RunID) {
		t.Fatalf("stale approval after recheck: %+v", action)
	}
	approve := ports.AcceptRequest{Mutation: ports.Mutation{Target: req.Target, Key: new(ports.RequestKey("accept-" + siteID))}, OccurrenceID: action.Items[0].Occurrence.ID, Note: []byte("checked temporary product")}
	stale := approve
	stale.Key = new(ports.RequestKey("stale-" + siteID))
	stale.OccurrenceID = first.ID
	_, err = d.service.Accept(ctx, caller, stale)
	requireCode(t, err, ports.ErrProductChanged)
	refused := approve
	refused.Key = new(ports.RequestKey("revoked-accept-" + siteID))
	queued, err = d.service.Accept(otherCtx, operator, refused)
	d.denyQueued(t, id, queued, err, "scopes")
	refused.Key = new(ports.RequestKey("interrupt-accept-" + siteID))
	queued, err = d.service.Accept(otherCtx, operator, refused)
	d.recoverReservation(t, site, id, queued, err)
	action, err = d.service.ActionItems(ctx, caller, ports.ActionItemsRequest{Node: &siteID})
	must(t, err)
	if len(action.Items) != 1 || action.Items[0].Occurrence == nil || action.Items[0].Occurrence.ID != approve.OccurrenceID {
		t.Fatal("interrupted approval replaced the unaccepted product")
	}
	_, err = d.service.Accept(ctx, caller, approve)
	must(t, err)
	wait("completed")
	control, err := d.service.Accept(ctx, caller, approve)
	must(t, err)
	if control.State != ports.EffectApplied {
		t.Fatalf("unsettled approval %+v", control)
	}
	action, err = d.service.ActionItems(ctx, caller, ports.ActionItemsRequest{Node: &siteID})
	must(t, err)
	if len(action.Items) > 0 {
		t.Fatalf("stale actions %+v", action)
	}
	card, err = board.Group(ctx, caller, id)
	must(t, err)
	if card.Root.DisplayPhase != ports.PhasePassed || card.Root.ProductID == "" {
		t.Fatalf("receipt did not close acceptance %+v", card.Root)
	}

	completed, err := notifications.Pending(otherCtx, operator, second.ID)
	must(t, err)
	if len(completed) != 1 || completed[0].Kind != ports.BoardNoticeCompleted {
		t.Fatalf("missing terminal occurrence %+v", completed)
	}
	_, err = notifications.Begin(otherCtx, operator, second.Channel, second.ID, completed[0].ID)
	must(t, err)
	must(t, notifications.Revoke(otherCtx, operator, second.ID))
	last := duplicate("after-completion")
	completed, err = notifications.Pending(otherCtx, operator, last.ID)
	must(t, err)
	if len(completed) != 0 {
		t.Fatal("a replaced route retried an uncertain completion")
	}
	// Simulate a fresh authenticated request after repository revocation.
	principals = d.service.Auth.(cluster.Grants).Principals
	original := principals[caller.Principal]
	revoked := original
	revoked.Repositories = map[ports.NodeID]map[ports.RepoAlias]bool{}
	principals[caller.Principal] = revoked
	defer func() { principals[caller.Principal] = original }()
	_, err = d.service.DecisionReceipt(ctx, caller, ports.DecisionRequest{Target: req.Target, OccurrenceID: decision.Occurrence.ID})
	requireCode(t, err, ports.ErrNotFound)
	_, err = board.Group(ctx, caller, id)
	requireCode(t, err, ports.ErrNotFound)
	_, err = d.service.Answer(ctx, caller, req)
	requireCode(t, err, ports.ErrNotFound)
	_, err = notifications.Receipt(ctx, caller, route.ID, notice.ID)
	requireCode(t, err, ports.ErrNotFound)
	_, err = d.service.Accept(ctx, caller, approve)
	requireCode(t, err, ports.ErrNotFound)
	hidden, err := d.service.ActionItems(ctx, caller, ports.ActionItemsRequest{})
	must(t, err)
	if len(hidden.Items)+len(hidden.MissingSources) != 0 {
		t.Fatal("withdrawn read disclosed history")
	}
	return decision
}

func (d decisionDeployment) finalGate(t *testing.T, memberSite *maintenanceFixture) ports.TaskID {
	site := memberSite.node.Binding.Node
	prompt := filepath.Join(memberSite.root, "ask")
	must(t, os.WriteFile(prompt, nil, 0600))
	ctx := auth.WithPrincipal(t.Context(), d.actor)
	edge := d.sites[0]
	caller := auth.NetworkCaller(d.actor, ports.OriginREST, ports.ClusterAuthority)
	makeContract := func(name string, manual bool) map[string]any {
		argv := []string{"/usr/bin/true"}
		check := map[string]any{"id": "fixture", "description": "fixture outcome", "kind": "command", "checks": [][]string{argv}}
		if manual {
			check = map[string]any{"id": "fixture", "kind": "manual", "description": "inspect fixture artifact"}
		}
		return map[string]any{"objective": name, "scope": "temporary worktree", "authorization": "fixture", "acceptance": []map[string]any{check}}
	}

	spec := map[string]any{"schema_version": 1, "repo": edge.repo.Alias, "base_ref": edge.spec.Base, "max_parallel": 1,
		"integration_node_id": "local", "final_node_id": site,
		"worker_contract": makeContract("final evidence", true), "children": []any{
			map[string]any{"child_key": "produce", "execution_node_id": site, "depends_on": []string{}, "worker_contract": makeContract("produce", false)},
		}}
	req := ports.SubmitRequest{Key: new(ports.RequestKey("workflow-" + site)), SpecSource: ports.SpecSource{RepoAlias: edge.repo.Alias, RawSpec: ports.JSONDocument(jsonText(t, spec))}}
	admitter := caller
	if memberSite != edge {
		admitter = auth.NetworkCaller(d.actor, ports.OriginCLI, ports.ClusterAuthority)
	}
	graph, err := d.service.Submit(ctx, admitter, req)
	must(t, err)
	id := graph.Task.ID
	gateway := host.NewClusterGateway(d.service, ports.InsightPricing{}, nil)
	view := jsonText(t, gateway.PresentSubmission(ctx, graph))
	if strings.Contains(view, fixtureNotificationCodex) || !strings.Contains(view, "intervention_destination") {
		t.Fatalf("public workflow receipt exposed a private thread or lost its destination state: %s", view)
	}
	if memberSite == edge && (!strings.Contains(view, "NO_ORIGIN_DESTINATION") || !strings.Contains(view, "intervention_next_step")) {
		t.Fatalf("API admission invented a destination: %s", view)
	}
	progress := func(stage string) ports.ParentSnapshot {
		t.Helper()
		deadline := time.Now().Add(35 * time.Second)
		for {
			_, err := d.scheduler.Parents.Tick(ctx)
			must(t, err)
			p, err := d.Parent(ctx, id)
			must(t, err)
			if stage != "completed" && p.Status == "completed" {
				t.Fatal("parent passed without a final receipt")
			}
			if stage == "running" && p.Children[0].State == "running" && p.Children[0].RunID != nil ||
				stage == "question" && p.Children[0].State == "waiting_input" || stage == "final" && p.Final.State == "awaiting_acceptance" || stage == "completed" && p.Status == "completed" {
				for _, member := range d.sites {
					must(t, member.node.RecordHeartbeat(ctx, d.decisionStore))
				}
				return p
			}
			if time.Now().After(deadline) {
				t.Fatalf("workflow %s status %s child %s final %s, checkpoint %s", id, p.Status, p.Children[0].State, p.Final.State, p.Final.Document)
			}
			time.Sleep(120 * time.Millisecond)
		}
	}
	var notices application.BoardNotifications
	var origin, questionRoute ports.NotificationRoute
	if memberSite != edge {
		// Publish the node's question before the parent scheduler has
		// observed the worker exit. The two outboxes share this destination.
		active := progress("running")
		child := active.Children[0].Task.ID
		for deadline := time.Now().Add(10 * time.Second); ; {
			open := "open"
			questions, err := memberSite.store.Questions(ctx, &child, &open)
			must(t, err)
			if len(questions) != 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("worker did not publish its question")
			}
			time.Sleep(25 * time.Millisecond)
		}
		must(t, memberSite.node.RecordHeartbeat(ctx, d.decisionStore))
		notices = gateway.Backend.Notification.(application.BoardNotifications)
		notices.Board = gateway.Backend.Board
		origin, err = notices.Store.NotificationRoute(ctx, contract.SubmissionRouteID(id))
		must(t, err)
		questionRoute, err = notices.Subscribe(ctx, caller, "member-input", ports.NotificationRoute{
			Root: id, Task: child, Channel: ports.ChannelCodex, Target: origin.Target, Events: []ports.BoardNoticeKind{ports.BoardNoticeQuestion}})
		must(t, err)
		pre, err := notices.Board.Group(ctx, caller, id)
		must(t, err)
		if len(pre.Members) != 1 || len(pre.Members[0].Questions) != 1 {
			t.Fatalf("early node sample did not carry the question: %+v", pre.Members)
		}
		early, err := notices.Pending(ctx, caller, questionRoute.ID)
		must(t, err)
		if len(early) != 0 {
			t.Fatal("ordinary destination offered a second parent question before the checkpoint")
		}
	}
	p := progress("question")
	child := p.Children[0].Task.ID
	inbox, err := d.decisionInbox(ctx, child)
	must(t, err)
	if len(inbox.Items) != 1 || inbox.Items[0].TaskID != child || inbox.Items[0].Occurrence == nil {
		t.Fatalf("member missing from ordinary inbox: %+v", inbox)
	}
	question := inbox.Items[0]
	pending, err := d.service.ActionItems(ctx, caller, ports.ActionItemsRequest{ParentID: &id})
	must(t, err)
	if len(pending.Items) != 1 || !ports.Equal(pending.Items[0].ParentID, &id) || pending.Items[0].TaskID != child || pending.Items[0].Occurrence == nil || pending.Items[0].Occurrence.ID != question.Occurrence.ID {
		t.Fatalf("decision lost workflow binding: %+v", pending)
	}
	board := application.ExecutionBoard{Reader: d.service}
	waiting, err := board.Group(ctx, caller, id)
	must(t, err)
	if waiting.Root.DisplayPhase != ports.PhaseNeedsInput || waiting.Root.Responsible != ports.ResponsibleHuman ||
		len(waiting.Members) != 1 || waiting.Members[0].Responsible != ports.ResponsibleHuman || waiting.Members[0].DisplayPhase != ports.PhaseNeedsInput || len(waiting.Members[0].Questions) != 1 || waiting.Members[0].Questions[0].OccurrenceID != question.Occurrence.ID {
		t.Fatalf("missing workflow question: %+v", waiting)
	}
	if memberSite != edge {
		sanitized := record.ExecutionParent(p)
		if strings.Contains(string(sanitized.Document), fixtureNotificationCodex) || strings.Contains(string(sanitized.Document), "go_parent_exception_outbox") {
			t.Fatal("private route escaped through member checkpoint")
		}
		nodeView, err := memberSite.node.Parent.Authority.Parent(ctx, id)
		must(t, err)
		if strings.Contains(string(nodeView.Document), fixtureNotificationCodex) || record.ParentSubmissionOrigin(nodeView).SessionID != nil {
			t.Fatal("remote node received the workflow channel address")
		}
		if origin.Target != fixtureNotificationCodex || origin.Owner != caller.Principal {
			t.Fatal("workflow lost its original route")
		}
		box := record.ParentOutbox{Store: d.decisionStore.(record.ParentNoticeStore)}
		pending, err := box.Pending(ctx)
		must(t, err)
		found := false
		for _, notice := range pending {
			if notice.TaskID != id || notice.Kind != ports.NoticeParentInput {
				continue
			}
			if found {
				t.Fatal("duplicate member intervention")
			}
			claim, err := box.Claim(ctx, notice)
			must(t, err)
			if claim == nil {
				t.Fatal("workflow question not claimable")
			}
			out, err := box.Begin(ctx, *claim, nil)
			must(t, err)
			if out == nil || out.Notice.Target == nil || *out.Notice.Target != origin.Target {
				t.Fatal("original actor lost the enrolled workflow destination")
			}
			repeat, err := box.Begin(ctx, *claim, nil)
			must(t, err)
			if repeat != nil {
				t.Fatal("workflow send intent replayed")
			}
			found = true
		}
		if !found {
			t.Fatal("missing workflow exception outbox")
		}
		rows, err := notices.Pending(ctx, caller, questionRoute.ID)
		must(t, err)
		if len(rows) != 0 {
			t.Fatal("workbench route duplicated the parent input")
		}
		must(t, notices.Revoke(ctx, caller, questionRoute.ID))
		replacement, err := notices.Subscribe(ctx, caller, "member-input-replacement", ports.NotificationRoute{
			Root: id, Task: child, Channel: ports.ChannelCodex, Target: origin.Target, Events: []ports.BoardNoticeKind{ports.BoardNoticeQuestion}})
		must(t, err)
		rows, err = notices.Pending(ctx, caller, replacement.ID)
		must(t, err)
		if len(rows) != 0 {
			t.Fatal("replacement subscription repeated the unconfirmed parent input")
		}
	}
	must(t, os.Remove(prompt))
	input := ports.AnswerRequest{Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: child}, Key: new(ports.RequestKey("answer-produce-" + site))}, QuestionID: question.ID, OccurrenceID: question.Occurrence.ID, Answer: "build the fixture"}
	otherCtx, operator := d.reviewer(t)
	withdrawn := input
	withdrawn.Answer = "withdrawn member answer"
	withdrawn.Key = new(ports.RequestKey("revoked-member-" + site))
	queued, err := d.service.Answer(otherCtx, operator, withdrawn)
	must(t, err)
	d.policy(t, "other-reviewer", "tool_profile")
	_, err = d.scheduler.Parents.Tick(ctx)
	d.policy(t, "", "")
	must(t, err)
	declined, err := d.ParentCommand(ctx, id, *queued.Command)
	must(t, err)
	if declined.State != ports.CommandFailed || !strings.Contains(string(declined.Result), string(ports.ErrForbidden)) {
		t.Fatalf("router took ownership of member answer: %+v", declined)
	}
	withdrawn.Key = new(ports.RequestKey("revoke-executing-member-" + site))
	queued, err = d.service.Answer(otherCtx, operator, withdrawn)
	must(t, err)
	claim := &withdrawMemberDecision{ParentNodeAuthority: memberSite.node.Parent.Authority, withdraw: func() {
		d.policy(t, "other-reviewer", "tool_profile")
	}}
	memberSite.node.Parent.Authority = claim
	_, err = d.scheduler.Parents.Tick(ctx)
	memberSite.node.Parent.Authority = claim.ParentNodeAuthority
	d.policy(t, "", "")
	must(t, err)
	refusal, err := d.ParentCommand(ctx, id, *queued.Command)
	must(t, err)
	if claim.withdraw != nil || refusal.Principal != operator.Principal || refusal.State != ports.CommandFailed ||
		!strings.Contains(string(refusal.Result), string(ports.ErrForbidden)) {
		t.Fatalf("withdrawn member answer crossed the node fence: %+v", refusal)
	}
	ack, err := d.service.Answer(ctx, caller, input)
	must(t, err)
	_, err = d.scheduler.Parents.Tick(ctx)
	must(t, err)
	replay, err := d.service.Answer(ctx, caller, input)
	must(t, err)
	if ack.Command == nil || !ports.Equal(ack.Command, replay.Command) {
		t.Fatal("member decision replay changed command")
	}
	p, err = d.Parent(ctx, id)
	must(t, err)
	if p.Children[0].State == "waiting_input" || p.Children[0].State == "blocked" {
		_, err = d.service.Resume(ctx, caller, ports.ResumeRequest{Mutation: ports.Mutation{Target: input.Target, Key: new(ports.RequestKey("resume-produce-" + site))}})
		must(t, err)
	}
	p = progress("final")
	final := p.Final
	if len(p.Children) != 1 || p.Children[0].State != "passed" || final.Approval != nil || final.Artifact == nil || final.Manifest == nil || final.RunID == nil {
		t.Fatalf("missing frozen final gate, %s %+v", p.Status, final)
	}
	group, err := board.Group(ctx, caller, id)
	must(t, err)
	if group.Root.DisplayPhase != ports.PhaseAwaitingAcceptance || group.Root.Responsible != ports.ResponsibleHuman ||
		group.FinalAcceptance == nil || group.FinalAcceptance.TaskID != final.Task.ID || group.FinalAcceptance.DisplayPhase != ports.PhaseAwaitingAcceptance ||
		group.FinalAcceptance.Responsible != ports.ResponsibleHuman || group.Root.DisplayPhase == ports.PhasePassed ||
		len(group.Members) != 1 || group.Members[0].DisplayPhase != ports.PhasePassed {
		t.Fatalf("invalid final phase: %+v", group)
	}
	bound := ports.AcceptanceBinding{ProductID: final.Artifact.ProductID, RunID: *final.RunID, Generation: final.Generation, InputSHA256: final.Manifest.Digest}
	q := ports.AcceptRequest{Mutation: ports.Mutation{Key: new(ports.RequestKey("final-" + site)), Target: ports.TaskTarget{TaskID: id, ChildTaskID: &final.Task.ID}}, Binding: &bound, Note: []byte("checked integrated offline work")}
	// Stop between the scheduler's first write and the graph checkpoint.
	// Reconciliation may settle prior work, but a new acceptance requires
	// the executing reviewer to retain human rights on every member site.
	revoked := q
	revoked.Key = new(ports.RequestKey("withdrawn-final-" + site))
	queued, err = d.service.Accept(otherCtx, operator, revoked)
	must(t, err)
	lease, err := d.ClaimParent(ctx, "approval-reviewer", nil, time.Minute)
	must(t, err)
	if lease == nil || lease.TaskID != id {
		t.Fatal("final decision not claimable")
	}
	cmd, err := d.BeginParentCommand(ctx, ports.ParentFence{ParentID: id, Owner: lease.Owner, Fence: lease.Epoch, ControlEpoch: p.Epoch})
	must(t, err)
	if cmd == nil || cmd.ID != *queued.Command || cmd.Principal != operator.Principal {
		t.Fatal("workflow did not prepare the reviewer's approval")
	}
	must(t, d.ReleaseParent(ctx, *lease))
	d.policy(t, "other-reviewer", "tool_profile")
	_, err = d.scheduler.Parents.Tick(ctx)
	d.policy(t, "", "")
	must(t, err)
	refusal, err = d.ParentCommand(ctx, id, cmd.ID)
	must(t, err)
	if refusal.State != ports.CommandFailed || !strings.Contains(string(refusal.Result), string(ports.ErrForbidden)) {
		t.Fatalf("revoked approval crossed graph checkpoint: %+v", refusal)
	}
	old := bound
	old.InputSHA256 = contract.SHA256([]byte("stale integrated manifest"))
	mismatch := q
	mismatch.Key = new(ports.RequestKey("stale-final-" + site))
	mismatch.Binding = &old
	denied, err := d.service.Accept(ctx, caller, mismatch)
	if err == nil {
		_, err = d.scheduler.Parents.Tick(ctx)
		must(t, err)
		command, e := d.ParentCommand(ctx, id, *denied.Command)
		must(t, e)
		if command.State != ports.CommandFailed || !strings.Contains(string(command.Result), string(ports.ErrProductChanged)) {
			t.Fatalf("unbound final decision %s", command.Result)
		}
	} else {
		requireCode(t, err, ports.ErrProductChanged)
	}
	p = progress("final")
	if p.Final.Approval != nil || p.Final.Generation != bound.Generation || !ports.Equal(p.Final.RunID, &bound.RunID) {
		t.Fatal("stale approval advanced final gate")
	}
	if memberSite != edge {
		route, err := notices.Subscribe(ctx, caller, "member-final", ports.NotificationRoute{
			Root: id, Task: final.Task.ID, Channel: ports.ChannelCodex, Target: origin.Target, Events: []ports.BoardNoticeKind{ports.BoardNoticeAcceptance}})
		must(t, err)
		for _, sub := range []ports.NotificationRoute{route, origin} {
			rows, err := notices.Pending(ctx, caller, sub.ID)
			must(t, err)
			if len(rows) != 0 {
				t.Fatal("workflow ordinary route duplicated manual final gate")
			}
		}
		// Withdrawal after claim must be observed by the durable send
		// transaction. Restoring the enrollment cannot revive the old claim.
		outbox := record.ParentOutbox{Store: d.decisionStore.(record.ParentNoticeStore)}
		pending, err := outbox.Pending(ctx)
		must(t, err)
		revoked := false
		for _, n := range pending {
			if n.TaskID != id || n.Kind != ports.NoticeParentInput {
				continue
			}
			claim, err := outbox.Claim(ctx, n)
			must(t, err)
			if claim == nil || revoked {
				t.Fatal("expected one live final claim")
			}
			checkHistory := func(visible bool) {
				t.Helper()
				view, err := d.service.Status(ctx, caller, ports.StatusRequest{Target: ports.TaskTarget{TaskID: id}})
				must(t, err)
				if strings.Contains(string(view.Document), "parent_exception_delivery") != visible ||
					strings.Contains(string(view.Document), fixtureNotificationCodex) {
					t.Fatalf("unexpected parent delivery visibility %t: %s", visible, view.Document)
				}
			}
			checkHistory(true)
			d.policy(t, "codex", "codex_target_sha256")
			checkHistory(false)
			// No consumer attempted a send while the destination was
			// withdrawn. Restoring it must still invalidate the old claim.
			d.policy(t, "", "")
			attempt, err := outbox.Begin(ctx, *claim, nil)
			must(t, err)
			checkHistory(true)
			if attempt != nil {
				t.Fatal("withdrawn parent destination was selected")
			}
			retry, err := outbox.Begin(ctx, *claim, nil)
			must(t, err)
			if retry != nil {
				t.Fatal("a cancelled claim crossed the reload boundary")
			}
			revoked = true
		}
		if !revoked {
			t.Fatal("final gate had no original-channel intervention")
		}
	}
	receipt, err := d.service.Accept(ctx, caller, q)
	must(t, err)
	p = progress("completed")
	if memberSite != edge {
		overlap, err := notices.Subscribe(otherCtx, operator, "same-parent-completion", ports.NotificationRoute{
			Root: id, Task: id, Channel: ports.ChannelCodex, Target: origin.Target, Events: []ports.BoardNoticeKind{ports.BoardNoticeCompleted}})
		must(t, err)
		origins, err := notices.Pending(ctx, caller, origin.ID)
		must(t, err)
		if len(origins) != 1 || origins[0].Kind != ports.BoardNoticeCompleted || origins[0].Settlement == nil ||
			origins[0].Settlement.ProductID != bound.ProductID || !ports.Equal(origins[0].Settlement.RunID, &bound.RunID) {
			t.Fatalf("workflow did not bind its verified completion: %+v", origins)
		}
		notifyDecisionOrigin(t, ctx, notices, caller, id)
		rows, err := notices.Pending(otherCtx, operator, overlap.ID)
		must(t, err)
		if len(rows) != 0 {
			t.Fatal("second subscription repeated verified parent completion")
		}
	}
	again, err := d.service.Accept(ctx, caller, q)
	must(t, err)
	if receipt.Command == nil || !ports.Equal(receipt.Command, again.Command) || p.Final.Approval == nil || p.Final.State != "passed" || p.Final.Approval.ProductID != bound.ProductID {
		t.Fatalf("missing final receipt %s", p.Final.Document)
	}
	return id
}

const fixtureNotificationCodex = "00000000-0000-4000-8900-555555555555"

func bindDecisionSession(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	t.Setenv("ATO_SUBMISSION_KIND", "codex")
	t.Setenv("CODEX_THREAD_ID", fixtureNotificationCodex)
	path := filepath.Join(home, "fixture.jsonl")
	data := jsonText(t, map[string]any{"type": "session_meta", "payload": map[string]any{"id": fixtureNotificationCodex}})
	must(t, os.WriteFile(path, []byte(data+"\n"), 0600))
	index, err := sql.Open("sqlite", filepath.Join(home, "state_1.sqlite"))
	must(t, err)
	defer index.Close()
	_, err = index.Exec("CREATE TABLE threads(id TEXT PRIMARY KEY,rollout_path TEXT NOT NULL)")
	must(t, err)
	_, err = index.Exec("INSERT INTO threads VALUES (?,?)", fixtureNotificationCodex, path)
	must(t, err)
}

type decisionReceiver struct{ root string }

func (s decisionReceiver) VerifyTarget(ctx context.Context, target string) (bool, error) {
	origin, err := host.SubmissionOrigin(ctx, auth.LocalCaller())
	return origin.SessionID != nil && *origin.SessionID == target, err
}

func (s decisionReceiver) Send(ctx context.Context, a ports.NoticeAttempt) (*ports.QueueReceipt, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	message := string(contract.SHA256([]byte(a.AttemptID)))
	body, err := json.Marshal(a)
	if err != nil {
		return nil, err
	}
	entry, err := os.CreateTemp(s.root, "queued-*")
	if err != nil {
		return nil, err
	}
	_, err = entry.Write(body)
	closeErr := entry.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, closeErr
	}
	return &ports.QueueReceipt{MessageID: fmt.Sprintf("%s-%s-%s-%s-%s", message[8:16], message[16:20], message[20:24], message[24:28], message[28:40]), Target: *a.Notice.Target, AttemptID: a.AttemptID, Binding: a.Binding}, nil
}

func notifyDecisionOrigin(t *testing.T, ctx context.Context, n application.BoardNotifications, caller ports.Caller, id ports.TaskID) {
	t.Helper()
	route, err := n.Store.NotificationRoute(ctx, contract.SubmissionRouteID(id))
	must(t, err)
	if route.Target != fixtureNotificationCodex || route.Owner != caller.Principal || route.Channel != ports.ChannelCodex || route.Task != id {
		t.Fatal("submission destination changed")
	}
	// Use a private receiving directory. Every call to Send produces a
	// distinct file, so a redelivery would survive even a receipt replay.
	queue := decisionReceiver{root: t.TempDir()}
	for range 2 {
		must(t, observer.DeliverBoardCodex(ctx, n, caller, func(ctx context.Context) context.Context { return ctx }, queue))
	}
	files, err := os.ReadDir(queue.root)
	must(t, err)
	delivered := 0
	for _, file := range files {
		raw, err := os.ReadFile(filepath.Join(queue.root, file.Name()))
		must(t, err)
		delivery := decode[ports.NoticeAttempt](t, raw)
		if delivery.Notice.TaskID != id {
			continue
		}
		delivered++
		if delivery.Notice.Target == nil || *delivery.Notice.Target != route.Target || !strings.Contains(delivery.Notice.Body, string(id)) {
			t.Fatal("incorrect notice binding")
		}
	}
	if delivered != 1 {
		t.Fatalf("expected one original destination delivery for %s, got %d", id, delivered)
	}
}

// Exercise the actual default CLI, including its private scheduler, without
// installing a source registry or a notification listener.
func desktopDecisions(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 85*time.Second)
	defer cancel()
	root := isolated(t)
	for _, name := range []string{"ATO_SOURCES_FILE", "ATO_TASK_SOURCES_FILE", "ATO_REPO_ALIAS", "CODEX_THREAD_ID", "ATO_SUBMISSION_KIND", "ANTIGRAVITY_CONVERSATION_ID"} {
		t.Setenv(name, "")
	}
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	for _, role := range []string{"AUTHOR", "COMMITTER"} {
		t.Setenv("GIT_"+role+"_NAME", "Fixture")
		t.Setenv("GIT_"+role+"_EMAIL", "fixture@example.invalid")
	}
	tool := filepath.Join(root, "offline-worker")
	must(t, os.WriteFile(tool, []byte(syntheticCodex(workerOld)), 0700))
	t.Setenv("ATO_CODEX_BIN", tool)
	repo := filepath.Join(root, "repo")
	must(t, os.Mkdir(repo, 0700))
	git := fixtureGit(t, &localFixture{ctx: ctx, root: root})
	git(repo, "init", "--object-format=sha1")
	git(repo, "commit", "--allow-empty", "-m", "temporary decision fixture")
	spec := map[string]any{"schema_version": 1, "repo": "demo", "base_ref": string(git(repo, "rev-parse", "HEAD")),
		"worker_contract": map[string]any{"objective": "answer a decision", "scope": "isolated worktree", "authorization": "fixture only",
			"acceptance": []any{map[string]any{"id": "fixture", "kind": "manual", "description": "inspect sample"}}}}
	path := filepath.Join(root, "decision.json")
	must(t, os.WriteFile(path, []byte(jsonText(t, spec)), 0600))
	ca := filepath.Join(root, "ca.pem")
	certificate := httptest.NewTLSServer(http.NotFoundHandler())
	must(t, os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate.Certificate().Raw}), 0600))
	certificate.Close()
	_, err := host.InitializeDesktop(ctx, host.LayoutFromEnv())
	must(t, err)
	s, err := host.Bootstrap(ctx)
	must(t, err)
	defer s.Close()
	desktopFixture(t, s, ca)
	f := entrySurfaces{t: t, ctx: ctx, options: cli.Options{Gateway: s.Gateway, Host: s}}
	drain := func(id ports.TaskID) {
		t.Helper()
		for {
			must(t, ctx.Err())
			work, e := s.Controller.HasWork(ctx, id)
			must(t, e)
			drivers, e := filepath.Glob(filepath.Join(root, "driver-*"))
			must(t, e)
			if !work && len(drivers) == 0 {
				return
			}
			time.Sleep(80 * time.Millisecond)
		}
	}
	submit := func(key string) (ports.TaskID, string) {
		t.Helper()
		reply := f.cli("run", "--repo", repo, "--spec", path, "--request-id", key)
		id := f.taskID(reply)
		drain(id)
		return id, string(reply.Data)
	}
	must(t, os.WriteFile(filepath.Join(root, "request-input"), nil, 0600))
	blocked, raw := submit("no-origin")
	if !strings.Contains(raw, "NO_ORIGIN_DESTINATION") || !strings.Contains(raw, "intervention_next_step") || strings.Contains(raw, "source:task-id") {
		t.Fatalf("missing honest destination at admission: %s", raw)
	}
	status := string(f.ok(f.cli("status", string(blocked))))
	if !strings.Contains(status, "WORKER_BLOCKED") || !strings.Contains(status, "NO_ORIGIN_DESTINATION") {
		t.Fatalf("missing blocker or delivery gap: %s", status)
	}
	_, err = s.Controller.BoardNotifications().NotificationRoute(ctx, contract.SubmissionRouteID(blocked))
	requireCode(t, err, ports.ErrNotFound)
	bindDecisionSession(t)
	replayed, again := submit("no-origin")
	if replayed != blocked || !strings.Contains(again, "NO_ORIGIN_DESTINATION") {
		t.Fatal("replay adopted the retrier's thread")
	}
	sender := s.Gateway.Backend.Notification.(application.BoardNotifications)
	routed, _ := submit("notify-blocked")
	taskPolicy := func(task ports.TaskID, want bool, args ...string) {
		t.Helper()
		flags := []string{"system", "notification-policy", "--task-id", string(task)}
		got := decode[struct {
			Task  ports.TaskID `json:"task_id"`
			Muted bool         `json:"task_failure_muted"`
		}](t, f.ok(f.cli(append(flags, args...)...)))
		if got.Task != task || got.Muted != want {
			t.Fatalf("task notice policy=%+v", got)
		}
	}
	taskPolicy(blocked, false)
	taskPolicy(blocked, true, "--mute-failures")
	taskPolicy(blocked, true)
	reopened, err := host.Bootstrap(ctx)
	must(t, err)
	currentPolicy, err := reopened.TaskNotificationPolicy(ctx, blocked, nil)
	must(t, err)
	must(t, reopened.Close())
	if currentPolicy["task_failure_muted"] != true {
		t.Fatal("restart lost muted failure policy")
	}
	taskPolicy(routed, false)
	taskPolicy(blocked, false, "--unmute-failures")
	policyPath := filepath.Join(s.Layout.StateRoot, "settings.json")
	cfgDoc := map[string]any{}
	original, err := os.ReadFile(policyPath)
	if !os.IsNotExist(err) {
		must(t, err)
		must(t, json.Unmarshal(original, &cfgDoc))
	}
	cfgDoc["muted_repos"] = []string{repo}
	must(t, os.WriteFile(policyPath, []byte(jsonText(t, cfgDoc)), 0600))
	mutedRows, err := sender.Pending(ctx, auth.LocalCaller(), contract.SubmissionRouteID(routed))
	must(t, err)
	if len(mutedRows) != 0 {
		t.Fatal("repository mute allowed an origin push")
	}
	if original == nil {
		must(t, os.Remove(policyPath))
	} else {
		must(t, os.WriteFile(policyPath, original, 0600))
	}
	notifyDecisionOrigin(t, ctx, sender, auth.LocalCaller(), routed)
	detail := string(f.ok(f.cli("status", string(routed))))
	v := decode[struct {
		Notice     *ports.InterventionNotice    `json:"intervention_notice"`
		Deliveries []ports.InterventionDelivery `json:"delivery"`
		History    []struct {
			Run     ports.RunID                  `json:"run_id"`
			Notices []ports.InterventionDelivery `json:"failure_notices"`
		} `json:"run_history"`
	}](t, []byte(detail))
	if v.Notice == nil || len(v.Notice.Deliveries) != 1 || v.Notice.Deliveries[0].Destination != "origin_codex" || v.Notice.Deliveries[0].State != ports.NoticeSent || strings.Contains(detail, fixtureNotificationCodex) {
		t.Fatalf("CLI did not return verified delivery: %+v", v.Notice)
	}
	if strings.Contains(detail, "NO_ORIGIN_DESTINATION") || strings.Contains(detail, "DELIVERY_FAILED") {
		t.Fatalf("node notice contradicted the verified receipt: %+v", v)
	}
	must(t, os.Remove(filepath.Join(root, "request-input")))
	failedFlag := filepath.Join(root, "offline-failure")
	worker := spec["worker_contract"].(map[string]any)
	worker["max_attempts"] = 1
	must(t, os.WriteFile(path, []byte(jsonText(t, spec)), 0600))
	must(t, os.WriteFile(failedFlag, nil, 0600))
	failed, _ := submit("queued-failure")
	routeID := contract.SubmissionRouteID(failed)
	failures, err := sender.Pending(ctx, auth.LocalCaller(), routeID)
	must(t, err)
	if len(failures) != 1 || failures[0].Kind != ports.BoardNoticeBlocked || failures[0].Reason != "WORKER_FAILED" {
		row, err := s.Controller.ClusterTask(ctx, failed)
		must(t, err)
		t.Fatalf("offline fixture did not queue a failure: state=%s, events=%+v", row.Status, failures)
	}
	taskPolicy(failed, true, "--mute-failures")
	_, err = sender.Begin(ctx, auth.LocalCaller(), ports.ChannelCodex, routeID, failures[0].ID)
	requireCode(t, err, ports.ErrRequestConflict)
	taskPolicy(failed, false, "--unmute-failures")
	mutedFailure, err := sender.Receipt(ctx, auth.LocalCaller(), routeID, failures[0].ID)
	must(t, err)
	if mutedFailure.State != ports.BoardNoticeCancelled || mutedFailure.DeliveryIssue != ports.TaskFailureMuted || mutedFailure.Attempt != "" {
		t.Fatalf("unmute changed the disposed failure: %+v", mutedFailure)
	}
	if late, err := sender.Pending(ctx, auth.LocalCaller(), routeID); err != nil || len(late) != 0 {
		t.Fatalf("old failure requeued: %+v %v", late, err)
	}
	failed, _ = submit("unsampled-failure")
	taskPolicy(failed, true, "--mute-failures")
	taskPolicy(failed, false, "--unmute-failures")
	if freshFailures, err := sender.Pending(ctx, auth.LocalCaller(), contract.SubmissionRouteID(failed)); err != nil || len(freshFailures) != 0 {
		t.Fatalf("observer restart re-created a muted failure: %+v %v", freshFailures, err)
	}
	must(t, os.Remove(failedFlag))
	delete(worker, "max_attempts")
	must(t, os.WriteFile(path, []byte(jsonText(t, spec)), 0600))
	must(t, os.WriteFile(filepath.Join(root, "question-standalone"), nil, 0600))
	id, reply := submit("ask-host")
	if strings.Contains(reply, fixtureNotificationCodex) {
		t.Fatal("private destination in submission receipt")
	}
	rawPage := f.ok(f.cli("inbox"))
	page := decode[struct {
		Requests []struct {
			ID   ports.RequestID `json:"request_id"`
			Task ports.TaskID    `json:"task_id"`
		} `json:"requests"`
	}](t, rawPage)
	if len(page.Requests) != 1 || page.Requests[0].Task != id {
		t.Fatalf("ordinary CLI inbox: %s", rawPage)
	}
	question := string(page.Requests[0].ID)
	if a := string(f.ok(f.cli("inbox", "--aggregate"))); !strings.Contains(a, question) {
		t.Fatalf("aggregate CLI omitted %s: %s", question, a)
	}
	// Let both the local node and the authority question sample expire after
	// the one-task driver has exited. The ordinary Observer poll must recover
	// the same instance without calling a scheduler or a remote execution site.
	ageDesktop := func() {
		t.Helper()
		db, err := sql.Open("sqlite", s.Controller.Path)
		must(t, err)
		defer db.Close()
		aged := time.Now().Add(-100 * time.Second).UnixNano()
		_, err = db.ExecContext(ctx, "UPDATE nodes SET receipt=? WHERE id='local'", aged)
		must(t, err)
		_, err = db.ExecContext(ctx, "UPDATE controller_board SET received_ns=? WHERE task=?", aged, id)
		must(t, err)
	}
	ageDesktop()
	interrupted, err := sender.Pending(ctx, auth.LocalCaller(), contract.SubmissionRouteID(id))
	must(t, err)
	if len(interrupted) != 0 {
		t.Fatalf("aged question still current: %+v", interrupted)
	}
	sampleDesktop := func(whileRunning func()) {
		t.Helper()
		observerHost, err := host.Bootstrap(ctx)
		must(t, err)
		observeCtx, shutdown := context.WithCancel(ctx)
		defer shutdown()
		sampled := make(chan struct{}, 1)
		done := make(chan error, 1)
		go func() {
			done <- observerHost.ServeObserverWithNotifications(observeCtx, func(context.Context) {
				select {
				case sampled <- struct{}{}:
				default:
				}
			})
		}()
		select {
		case <-sampled:
			if whileRunning != nil {
				whileRunning()
			}
			shutdown()
			must(t, <-done)
		case err := <-done:
			t.Fatalf("observer stopped before sampling: %v", err)
		case <-ctx.Done():
			t.Fatal("observer failed to refresh desktop")
		}
		must(t, observerHost.Close())
	}
	sampleDesktop(nil)
	fresh, err := sender.Pending(ctx, auth.LocalCaller(), contract.SubmissionRouteID(id))
	must(t, err)
	if len(fresh) != 1 || fresh[0].Kind != ports.BoardNoticeQuestion || fresh[0].OccurrenceID == "" {
		t.Fatalf("observer did not refresh the desktop question: %+v", fresh)
	}
	// The default listener must bind the board to the current caller's
	// repositories, even for a task created by a separate CLI session.
	stored, err := s.Controller.ClusterTask(ctx, id)
	must(t, err)
	principal := auth.Principal{Name: "reviewer", Authority: ports.LocalAuthority, Personal: true, Scopes: map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeHuman: true}, Repos: map[ports.RepoAlias]bool{"demo": true}}
	remote := auth.NetworkCaller(principal, ports.OriginREST, ports.LocalAuthority)
	cfg := auth.Config{Repositories: map[ports.RepoAlias]ports.Repository{"demo": stored.Task.Repository}}
	request := auth.WithPrincipal(auth.WithConfig(ctx, cfg), principal)
	view := s.Gateway.CallBoard(request, remote, ports.OpExecutionBoard, map[string]any{})
	if body := string(f.ok(view)); !strings.Contains(body, string(id)) || !strings.Contains(body, question) || strings.Contains(body, fixtureNotificationCodex) {
		t.Fatalf("listener did not project the controller question: %s", body)
	}
	// A human may answer a question without submit rights. Remove only
	// this human grant after admission, keeping the CLI owner's execution
	// rights intact. The queued operation may not acquire the writer's grant.
	policy := cfg
	policy.Principals = map[ports.PrincipalID]auth.Principal{principal.Name: principal}
	must(t, s.PublishExecutionGrants(ctx, policy))
	cp, err := s.OpenLocalController(ctx)
	must(t, err)
	actor := auth.NetworkCaller(principal, ports.OriginREST, ports.ClusterAuthority)
	svc := cp.Service
	svc.Wake = nil
	svc.Auth = cluster.Grants{Authority: cp.Store, Principals: map[ports.PrincipalID]cluster.PrincipalGrant{principal.Name: {
		Scopes: principal.Scopes, Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{"local": {stored.Placement.Repo: true}}}}}
	delayed := ports.AnswerRequest{Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: id}, Key: new(ports.RequestKey("withdrawn-operator"))},
		QuestionID: ports.RequestID(question), Answer: "must not apply"}
	queued, err := svc.Answer(request, actor, delayed)
	must(t, err)
	prior := principal
	principal.Scopes = map[ports.Scope]bool{ports.ScopeRead: true}
	policy.Principals[principal.Name] = principal
	must(t, s.PublishExecutionGrants(ctx, policy))
	_, err = cp.Scheduler.TickTask(ctx, id)
	must(t, err)
	commands, err := s.Controller.CommandHistory(ctx, id, ports.InputPage{})
	must(t, err)
	if len(commands.Items) != 2 || queued.Command == nil || commands.Items[1].ID != *queued.Command ||
		commands.Items[1].State != ports.CommandFailed || !strings.Contains(string(commands.Items[1].Result), string(ports.ErrForbidden)) {
		t.Fatalf("revoked actor dispatched: %+v", commands)
	}
	policy.Principals[principal.Name] = prior
	must(t, s.PublishExecutionGrants(ctx, policy))
	must(t, cp.Close())
	principal = prior
	principal.Repos = nil
	hidden := s.Gateway.CallBoard(auth.WithPrincipal(request, principal), remote, ports.OpExecutionBoard, map[string]any{})
	if body := string(f.ok(hidden)); strings.Contains(body, string(id)) || strings.Contains(body, question) {
		t.Fatal("revoked listener disclosed a question")
	}
	ageDesktop()
	_, err = sender.Begin(ctx, auth.LocalCaller(), ports.ChannelCodex, contract.SubmissionRouteID(id), fresh[0].ID)
	requireCode(t, err, ports.ErrStaleRequest)
	// Keep the repository and human scopes while withdrawing just project
	// membership. Existing routes, receipts and the page must use the same
	// current membership lookup on an already open desktop.
	principal = prior
	principal.NotificationTargets = map[ports.NotificationChannel][]string{ports.ChannelFeishu: {"fixture/cli_fixture/oc_fixture"}}
	policy.Principals[principal.Name] = principal
	relay := principal
	relay.Name, relay.Personal, relay.FeishuOperator = "feishu-relay", false, principal.Name
	relay.Scopes = map[ports.Scope]bool{ports.ScopeRead: true}
	policy.Principals[relay.Name] = relay
	listener, err := host.Bootstrap(ctx)
	must(t, err)
	defer listener.Close()
	project, err := s.MigrateProjects(ctx, policy)
	must(t, err)
	member := ports.ProjectMembership{Project: project.ID, Principal: principal.Name, Role: ports.ProjectMember, Active: true}
	_, err = s.Projects.SetProjectMember(ctx, auth.LocalCaller(), "enroll-question-reader", member)
	must(t, err)
	relayMember := member
	relayMember.Principal = relay.Name
	_, err = s.Projects.SetProjectMember(ctx, auth.LocalCaller(), "enroll-feishu-relay", relayMember)
	must(t, err)
	issue, err := s.Projects.CreateIssue(ctx, auth.LocalCaller(), ports.CreateIssue{Project: project.ID, Key: "link-question-issue", Title: "Check offline decision", Objective: "Inspect the fixture"})
	must(t, err)
	_, err = s.Projects.LinkIssueTask(ctx, auth.LocalCaller(), ports.LinkIssueTask{
		IssueMutation: ports.IssueMutation{Issue: issue.ID, Key: "link-question-task", Expected: 1},
		Root:          id, Primary: true, Purpose: "inspect offline work",
	})
	must(t, err)
	read := auth.WithPrincipal(auth.WithConfig(ctx, policy), principal)
	// Keep the Observer running while delivery is muted and the samples expire.
	// Its next background pass must refresh the same open question.
	cfgDoc["muted_repos"] = []string{repo}
	must(t, os.WriteFile(policyPath, []byte(jsonText(t, cfgDoc)), 0600))
	sampleDesktop(func() {
		ageDesktop()
		wait, stop := context.WithTimeout(ctx, 35*time.Second)
		defer stop()
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			group, err := s.Gateway.Backend.Board.Group(wait, auth.LocalCaller(), id)
			must(t, err)
			if len(group.Root.Questions) == 1 && string(group.Root.Questions[0].QuestionID) == question {
				break
			}
			select {
			case <-wait.Done():
				t.Fatal("running observer did not renew the muted question")
			case <-tick.C:
			}
		}
		muted, err := sender.Pending(wait, auth.LocalCaller(), contract.SubmissionRouteID(id))
		must(t, err)
		if len(muted) != 0 {
			t.Fatal("repository mute released a refreshed question")
		}
	})
	if original == nil {
		must(t, os.Remove(policyPath))
	} else {
		must(t, os.WriteFile(policyPath, original, 0600))
	}
	restored, err := sender.Pending(ctx, auth.LocalCaller(), contract.SubmissionRouteID(id))
	must(t, err)
	if len(restored) != 1 || restored[0].ID != fresh[0].ID {
		t.Fatal("queue delay replaced the original open occurrence")
	}
	// This listener was open before migration in another host process.
	store := listener.Gateway.Backend.Notification.(application.BoardNotifications)
	group, err := store.Board.Group(read, remote, id)
	must(t, err)
	if !ports.Equal(group.ProjectID, &project.ID) {
		t.Fatalf("desktop lost active project %v", group.ProjectID)
	}
	sub, err := store.Subscribe(read, remote, "project-question", ports.NotificationRoute{
		Task: id, Channel: ports.ChannelFeishu, Target: principal.NotificationTargets[ports.ChannelFeishu][0],
		Events: []ports.BoardNoticeKind{ports.BoardNoticeQuestion}})
	must(t, err)
	pending, err := store.Pending(read, remote, sub.ID)
	must(t, err)
	if len(pending) != 1 {
		t.Fatalf("project question not routed: %+v", pending)
	}
	begun, err := store.Begin(read, remote, sub.Channel, sub.ID, pending[0].ID)
	must(t, err)
	member.Active = false
	_, err = s.Projects.SetProjectMember(ctx, auth.LocalCaller(), "withdraw-question-reader", member)
	must(t, err)
	_, err = store.Board.Group(read, remote, id)
	requireCode(t, err, ports.ErrNotFound)
	_, err = store.Receipt(read, remote, sub.ID, begun.ID)
	requireCode(t, err, ports.ErrNotFound)
	_, err = store.VerifyAttempt(read, remote, sub.Channel, sub.ID, begun.ID, begun.Attempt)
	requireCode(t, err, ports.ErrNotFound)
	card, err := s.Gateway.Backend.Board.Group(ctx, auth.LocalCaller(), id)
	must(t, err)
	if card.Root.Responsible != ports.ResponsibleHuman || len(card.Root.Questions) != 1 || string(card.Root.Questions[0].QuestionID) != question {
		t.Fatalf("host did not checkpoint the worker question: %+v", card.Root)
	}
	notifyDecisionOrigin(t, ctx, sender, auth.LocalCaller(), id)
	// A revoked member keeps repository access but cannot claim a queued
	// notice again after a listener policy refresh.
	_, err = store.Receipts(read, remote, sub.ID, ports.BoardNoticeUncertain, "")
	requireCode(t, err, ports.ErrNotFound)
	must(t, os.Remove(filepath.Join(root, "question-standalone")))
	args := []string{"answer", question, "--answer", "inspect offline output", "--request-id", "answer-host"}
	f.ok(f.cli(args...))
	drain(id)
	f.ok(f.cli(args...))
	drain(id)
	history, err := s.Controller.CommandHistory(ctx, id, ports.InputPage{})
	must(t, err)
	if len(history.Items) != 3 || history.Items[1].State != ports.CommandFailed || history.Items[2].State != ports.CommandAcknowledged {
		t.Fatalf("CLI applied answer more than once: %+v", history)
	}
	if v := string(f.ok(f.cli("inbox"))); strings.Contains(v, question) {
		t.Fatal("settled question still actionable")
	}
	current, err := s.Controller.ClusterTask(ctx, id)
	must(t, err)
	if current.Status != "completed" {
		f.ok(f.cli("resume", string(id), "--request-id", "after-host-answer"))
		drain(id)
	}
	current, err = s.Controller.ClusterTask(ctx, id)
	must(t, err)
	physical := current.Placement.LocalTaskID
	row, err := s.Local.Task(ctx, physical)
	must(t, err)
	if current.Status != "completed" || row.Product == nil || row.Acceptance != nil {
		t.Fatalf("desktop did not await the current product: %s", current.Status)
	}
	// A service account retaining project access cannot deliver an acceptance
	// on behalf of an operator whose membership has since been withdrawn.
	member.Active = true
	_, err = s.Projects.SetProjectMember(ctx, auth.LocalCaller(), "restore-approval-reader", member)
	must(t, err)
	relayCaller := auth.NetworkCaller(relay, ports.OriginREST, ports.LocalAuthority)
	relayCtx := auth.WithPrincipal(auth.WithConfig(ctx, policy), relay)
	approvalRoute, err := store.Subscribe(relayCtx, relayCaller, "delegated-approval", ports.NotificationRoute{
		Task: id, Channel: ports.ChannelFeishu, Target: relay.NotificationTargets[ports.ChannelFeishu][0],
		Events: []ports.BoardNoticeKind{ports.BoardNoticeAcceptance}})
	must(t, err)
	pending, err = store.Pending(relayCtx, relayCaller, approvalRoute.ID)
	must(t, err)
	if len(pending) != 1 || pending[0].Kind != ports.BoardNoticeAcceptance {
		t.Fatalf("authorized delegated approval missing: %+v", pending)
	}
	approvalAttempt, err := store.Begin(relayCtx, relayCaller, approvalRoute.Channel, approvalRoute.ID, pending[0].ID)
	must(t, err)
	member.Active = false
	_, err = s.Projects.SetProjectMember(ctx, auth.LocalCaller(), "withdraw-approval-reader", member)
	must(t, err)
	_, err = store.Board.Group(relayCtx, relayCaller, id)
	must(t, err)
	_, err = store.Receipt(relayCtx, relayCaller, approvalRoute.ID, approvalAttempt.ID)
	requireCode(t, err, ports.ErrNotFound)
	_, err = store.VerifyAttempt(relayCtx, relayCaller, approvalRoute.Channel, approvalRoute.ID, approvalAttempt.ID, approvalAttempt.Attempt)
	requireCode(t, err, ports.ErrNotFound)

	// A relay retaining its own project membership cannot read a private
	// terminal event for a withdrawn operator, even without decision events.
	member.Active = true
	_, err = s.Projects.SetProjectMember(ctx, auth.LocalCaller(), "restore-passive-reader", member)
	must(t, err)
	passiveIssue, err := s.Projects.CreateIssue(ctx, auth.LocalCaller(), ports.CreateIssue{Project: project.ID, Key: "passive-issue", Title: "Check blocked task", Objective: "Inspect offline blocker"})
	must(t, err)
	_, err = s.Projects.LinkIssueTask(ctx, auth.LocalCaller(), ports.LinkIssueTask{
		IssueMutation: ports.IssueMutation{Issue: passiveIssue.ID, Key: "link-passive-task", Expected: 1},
		Root:          routed, Primary: true, Purpose: "inspect blocked work",
	})
	must(t, err)
	passive, err := store.Subscribe(relayCtx, relayCaller, "delegated-blocker", ports.NotificationRoute{
		Task: routed, Channel: ports.ChannelFeishu, Target: relay.NotificationTargets[ports.ChannelFeishu][0],
		Events: []ports.BoardNoticeKind{ports.BoardNoticeBlocked}})
	must(t, err)
	passiveRows, err := store.Pending(relayCtx, relayCaller, passive.ID)
	must(t, err)
	if len(passiveRows) != 1 || passiveRows[0].Kind != ports.BoardNoticeBlocked {
		t.Fatalf("delegated blocker missing %+v", passiveRows)
	}
	member.Active = false
	_, err = s.Projects.SetProjectMember(ctx, auth.LocalCaller(), "withdraw-passive-reader", member)
	must(t, err)
	_, err = store.Begin(relayCtx, relayCaller, passive.Channel, passive.ID, passiveRows[0].ID)
	requireCode(t, err, ports.ErrNotFound)
	member.Active = true
	_, err = s.Projects.SetProjectMember(ctx, auth.LocalCaller(), "restore-passive-attempt", member)
	must(t, err)
	passiveIntent, err := store.Begin(relayCtx, relayCaller, passive.Channel, passive.ID, passiveRows[0].ID)
	must(t, err)
	member.Active = false
	_, err = s.Projects.SetProjectMember(ctx, auth.LocalCaller(), "withdraw-passive-attempt", member)
	must(t, err)
	_, err = store.Pending(relayCtx, relayCaller, passive.ID)
	requireCode(t, err, ports.ErrNotFound)
	activeRoutes, err := store.Routes(relayCtx, relayCaller, passive.Channel, "")
	must(t, err)
	if slices.ContainsFunc(activeRoutes.Routes, func(r ports.NotificationRoute) bool { return r.ID == passive.ID }) {
		t.Fatal("route listing disclosed a revoked operator's task")
	}
	_, err = store.VerifyAttempt(relayCtx, relayCaller, passive.Channel, passive.ID, passiveIntent.ID, passiveIntent.Attempt)
	requireCode(t, err, ports.ErrNotFound)
	_, err = store.Receipt(relayCtx, relayCaller, passive.ID, passiveIntent.ID)
	requireCode(t, err, ports.ErrNotFound)
	pageAfterWithdrawal, err := store.Receipts(relayCtx, relayCaller, passive.ID, ports.BoardNoticeUncertain, "")
	requireCode(t, err, ports.ErrNotFound)
	if len(pageAfterWithdrawal.Deliveries) != 0 || pageAfterWithdrawal.Next != "" {
		t.Fatal("delegated receipt page leaked after withdrawal")
	}
	note := []byte("inspected offline desktop result\n")
	proof := filepath.Join(root, "approval.txt")
	must(t, os.WriteFile(proof, note, 0600))
	product, run := row.Product.ID, row.Product.Run.RunID
	var approvals []ports.TaskID
	for _, form := range []string{"bound", "ordinary"} {
		if form == "ordinary" {
			id, _ = submit("plain-approval")
			current, err = s.Controller.ClusterTask(ctx, id)
			must(t, err)
			physical = current.Placement.LocalTaskID
			row, err = s.Local.Task(ctx, physical)
			must(t, err)
			if row.Product == nil || row.Acceptance != nil {
				t.Fatal("missing plain CLI product")
			}
			product, run = row.Product.ID, row.Product.Run.RunID
		}
		args := []string{"accept", string(id), "--evidence", proof, "--request-id", "approve-" + form}
		if form == "bound" {
			args = append(args, "--product-id", string(product), "--run-id", string(run))
		}
		f.ok(f.cli(args...))
		drain(id)
		f.ok(f.cli(args...))
		drain(id)
		row, err = s.Local.Task(ctx, physical)
		must(t, err)
		if row.Acceptance == nil || !ports.Equal(row.Acceptance.RunID, &run) {
			t.Fatalf("%s CLI accept missing settled run %+v", form, row.Acceptance)
		}
		var saved struct {
			Attachment ports.SHA256    `json:"attachment_sha256"`
			Product    ports.ProductID `json:"product_id"`
		}
		must(t, json.Unmarshal(row.Acceptance.Detail, &saved))
		if saved.Product != product || saved.Attachment != contract.SHA256(note) {
			t.Fatalf("%s CLI acceptance lost its evidence or product %+v", form, saved)
		}
		history, err := s.Controller.CommandHistory(ctx, id, ports.InputPage{})
		must(t, err)
		approved := 0
		for _, cmd := range history.Items {
			if cmd.Kind != ports.CommandAccept {
				continue
			}
			approved++
			if cmd.State != ports.CommandAcknowledged || !strings.Contains(string(cmd.Payload), string(product)) ||
				!strings.Contains(string(cmd.Payload), string(run)) {
				t.Fatalf("unbound CLI command %+v", cmd)
			}
		}
		if approved != 1 {
			t.Fatalf("%d decisions for %s CLI replay", approved, form)
		}
		approvals = append(approvals, id)
	}

	// Exercise expiration across an observer restart and a settings reload.
	// Age only the two pending completion rows in this disposable ledger.
	sources := map[ports.TaskID]string{}
	for index, task := range approvals {
		route := contract.SubmissionRouteID(task)
		pending, err := sender.Pending(ctx, auth.LocalCaller(), route)
		must(t, err)
		if len(pending) != 1 || pending[0].Kind != ports.BoardNoticeCompleted {
			t.Fatalf("missing CLI terminal delivery: %+v", pending)
		}
		sources[task] = pending[0].ID
		age := pending[0]
		age.UpdatedAt = new(time.Now().UTC().Add(-time.Duration(2+index) * time.Hour))
		applied, err := sender.Store.AdvanceBoardNotice(ctx, pending[0], age)
		must(t, err)
		if !applied {
			t.Fatal("pending completion was replaced")
		}
	}
	cfgDoc["muted_repos"] = []string{}
	cfgDoc["completion_notification_ttl_hours"] = 1
	cfgDoc["notifications_enabled"] = false
	must(t, os.WriteFile(policyPath, []byte(jsonText(t, cfgDoc)), 0600))
	inbox := decisionReceiver{root: t.TempDir()}
	deliver := func() {
		t.Helper()
		must(t, observer.DeliverBoardCodex(ctx, sender, auth.LocalCaller(), func(ctx context.Context) context.Context { return ctx }, inbox))
	}
	deliver()
	for _, task := range approvals {
		changes, err := sender.Store.BoardNoticeReceipts(ctx, contract.SubmissionRouteID(task), ports.BoardNoticePending, "", 10)
		must(t, err)
		if !slices.ContainsFunc(changes, func(n ports.BoardNotice) bool {
			return n.Kind == ports.BoardNoticeCompleted && n.DeliveryIssue == ports.CompletionExpired && n.SummaryOf == sources[task] && n.ID != n.SummaryOf
		}) {
			t.Fatalf("muted queue extended completion lifetime: %+v", changes)
		}
	}
	summaryStatus := func() {
		t.Helper()
		report := decode[struct {
			Expired int64 `json:"expired_completion_notifications"`
		}](t, f.ok(f.cli("system", "status")))
		if report.Expired != int64(len(approvals)) {
			t.Fatalf("wrong control expiration count: %+v", report)
		}
		for _, task := range approvals {
			expired, err := sender.Store.BoardNotice(ctx, contract.SubmissionRouteID(task), sources[task])
			must(t, err)
			if expired.State != ports.BoardNoticeCancelled || expired.DeliveryIssue != ports.CompletionExpired || expired.Attempt != "" || expired.Receipt != "" {
				t.Fatalf("expiry history attributed an external send to a skipped completion: %+v", expired)
			}
		}
	}
	summaryStatus()
	cfgDoc["notifications_enabled"] = true
	cfgDoc["completion_notification_ttl_hours"] = 24
	must(t, os.WriteFile(policyPath, []byte(jsonText(t, cfgDoc)), 0600))
	deliver()
	deliver()
	messages, err := os.ReadDir(inbox.root)
	must(t, err)
	if len(messages) != 1 {
		t.Fatalf("expired summary sent %d messages", len(messages))
	}
	rawSummary, err := os.ReadFile(filepath.Join(inbox.root, messages[0].Name()))
	must(t, err)
	summaryStatus()
	for _, task := range approvals {
		queued, err := sender.Store.BoardNotice(ctx, contract.SubmissionRouteID(task), contract.ExpirySummaryID(sources[task]))
		must(t, err)
		if queued.State != ports.BoardNoticeSent || queued.Attempt == "" || queued.Receipt == "" || queued.SummaryOf != sources[task] {
			t.Fatalf("summary lacks a separate, verified receipt %+v", queued)
		}
	}
	if !strings.Contains(string(rawSummary), "2 条过期的完成通知") {
		t.Fatal("individual completions replayed after expiration")
	}
}
