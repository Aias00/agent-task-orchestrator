package integrationtests

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/postgres"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestSingleControlScheduler(t *testing.T) {
	t.Setenv("ATO_INTEGRATION_GIT", "1")
	t.Run("sqlite", func(t *testing.T) { singleScheduler(t, false) })
	t.Run("sqlite-host-dispatch", func(t *testing.T) {
		testClusterHostCheckPlacementWithProbe(t, "sqlite", nil)
	})
	if os.Getenv("ATO_INTEGRATION_POSTGRES") == "1" {
		t.Run("postgres", func(t *testing.T) { singleScheduler(t, true) })
	}
}

type deploymentStore interface {
	dagController
	cluster.HeartbeatAuthority
	ports.ControllerAuthority
}

func singleScheduler(t *testing.T, shared bool) {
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
	grants := map[ports.NodeID][]ports.RepoAlias{}
	for id, token := range tokens {
		grants[id] = []ports.RepoAlias{alias}
		configs[id] = record.ClusterNodeConfig{Capacity: 1, Repositories: grants[id], TokenSHA: contract.SHA256([]byte(token))}
	}
	var controller controllerFixture
	var authority, second deploymentStore
	var db *sqlite.Controller
	var backend cluster.NodeAuthorityBackend
	var reload func()
	if shared {
		doc := map[string]any{
			"nodes": configs,
			"principals": map[string]any{
				"codex": map[string]any{"grants": grants, "scopes": []ports.Scope{ports.ScopeControl, ports.ScopeRead, ports.ScopeHuman}},
			},
		}
		policy, e := (contract.Codec{}).CanonicalJSON(ports.JSONDocument(jsonText(t, doc)))
		must(t, e)
		pool, dbctx := privatePostgres(t)
		controller.Socket = pool.Config().ConnString()
		controller.Policy = policy
		store := initPostgresController(t, dbctx, pool, b.Cluster, configs, policy)
		must(t, store.EnsureLifecycle(dbctx))
		peerPool, err := pgxpool.NewWithConfig(dbctx, pool.Config())
		must(t, err)
		t.Cleanup(peerPool.Close)
		otherStore := &postgres.Store{Pool: peerPool, Cluster: b.Cluster, Policy: policy, PolicySHA: contract.SHA256(policy), Nodes: configs, Codec: contract.Codec{}}
		must(t, otherStore.EnsureLifecycle(dbctx))
		authority, second = store, otherStore
		backend = host.WrapPostgresNodeAuthority(store)
		reload = func() { pool.Reset(); peerPool.Reset() }
	} else {
		path := filepath.Join(t.TempDir(), "control.db")
		reload = func() {
			if db != nil {
				must(t, db.Close())
			}
			var err error
			db, err = sqlite.EmbeddedController(path, contract.Codec{}, configs[b.Node].TokenSHA, 1)
			must(t, err)
			must(t, db.Open(ctx))
			authority, second, backend = db, db, db
		}
		init, err := sqlite.EmbeddedController(path, contract.Codec{}, configs[b.Node].TokenSHA, 1)
		must(t, err)
		_, err = init.Initialize(ctx)
		must(t, err)
		reload()
		t.Cleanup(func() { must(t, db.Close()) })
		_, err = db.EmbeddedRepositories(ctx, b, &edge.repo)
		must(t, err)
	}
	var down, drop, interrupt atomic.Bool
	committed := make(chan ports.ClusterSettlement, 1)
	freed := make(chan struct{})
	var unfreeze sync.Once
	defer unfreeze.Do(func() { close(freed) })
	rpc := cluster.RPCClient{Cluster: b.Cluster, Local: edge.node}
	independent := make(chan struct{}, 1)
	launches := map[ports.NodeID][]ports.RunPreparation{}
	var launchMu sync.Mutex
	started := func(id ports.NodeID) []ports.RunPreparation {
		launchMu.Lock()
		defer launchMu.Unlock()
		return slices.Clone(launches[id])
	}
	resetHandles := func(ids ...ports.NodeID) {
		launchMu.Lock()
		defer launchMu.Unlock()
		for _, id := range ids {
			delete(launches, id)
		}
	}

	bind := func(f *maintenanceFixture, client cluster.NodeAuthorityBackend) {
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
		must(t, client.BindNodeHeartbeat(ctx, obs, []ports.Repository{f.repo}, configs[node.Node].TokenSHA))
		f.node.Authority = client
		codec := contract.Codec{Exec: platform.Executor{}, ATOHome: filepath.Join(f.root, "ato")}
		f.node.Codec = codec
		h := &host.RuntimeHost{App: f.app, Queries: f.queries, Node: &node}
		env := schedulerRuntime(t, f.localFixture, codec)
		f.app.Worktrees, f.app.Products, f.queries.Git = env.repository, env.repository, env.repository
		binary, err := os.Executable()
		must(t, err)
		executable := filepath.Join(f.root, "runner")
		must(t, os.WriteFile(executable, []byte("#!/bin/sh\nexec '"+strings.ReplaceAll(binary, "'", "'\\''")+"' -test.run='^TestSchedulerExecutor$' -- \"$@\"\n"), 0700))
		identity, e := (platform.Inspector{}).Identify(ctx, os.Getpid())
		must(t, e)
		f.process.self = &identity
		f.process.children = platform.Inspector{}
		actual := &runtime.Launcher{Rows: f.store, Runs: f.store, Inspector: platform.Inspector{}, Locks: platform.Locks{}, RuntimeRoot: filepath.Join(f.root, "runtime"), Executable: executable, Environment: []string{"HOME=" + f.root, "PATH=/usr/bin:/bin:/opt/homebrew/bin"}}
		launcher := launchFunc{launch: func(c context.Context, prep ports.RunPreparation) (ports.LaunchReceipt, error) {
			receipt, err := actual.Launch(c, prep)
			if err != nil {
				t.Errorf("launch: %+v %v", receipt, err)
				return receipt, err
			}
			launchMu.Lock()
			launches[node.Node] = append(launches[node.Node], prep)
			localNext := node == b && len(launches[node.Node]) >= 2
			launchMu.Unlock()
			if localNext {
				select {
				case independent <- struct{}{}:
				default:
				}
			}
			return receipt, nil
		}}
		local := cluster.LocalNodeRuntime{Store: f.store, Journal: f.node.Journal, Git: env.repository, Host: h, Launcher: launcher, GitAuthority: client}
		f.node.Runtime = local
		f.node.Parent = &cluster.ParentNode{Authority: client, Mirror: env.authority,
			Backend:     parent.LocalBackend{Store: f.store, Git: env.repository, Launcher: launcher, Runtime: h, Live: h.SyncMemberLive},
			Integration: parent.GitIntegration{Git: env.repository}, Bundles: cluster.Bundles{Directory: filepath.Join(f.root, "bundles"), Locks: platform.Locks{}}, Runtime: local}

		f.app.Locks = platform.Locks{}
	}
	makeContract := func(name string, manual bool) map[string]any {
		argv := []string{"/usr/bin/true"}
		check := map[string]any{"id": "fixture", "description": "fixture outcome", "kind": "command", "checks": [][]string{argv}}
		if manual {
			check = map[string]any{"id": "fixture", "kind": "manual", "description": "inspect fixture artifact"}
		}
		return map[string]any{"objective": name, "scope": "temporary worktree", "authorization": "fixture", "acceptance": []map[string]any{check}}
	}

	spec := map[string]any{"schema_version": 1, "repo": edge.repo.Alias, "base_ref": edge.spec.Base, "max_parallel": 1,
		"integration_node_id": "west", "final_node_id": "west", "worker_contract": makeContract("integrate", true),
		"children": []any{
			map[string]any{"child_key": "build", "execution_node_id": string(b.Node), "depends_on": []string{}, "worker_contract": makeContract("build", false)},
			map[string]any{"child_key": "package", "execution_node_id": "west", "depends_on": []string{"build"}, "worker_contract": makeContract("package", false)},
		}}

	caller := auth.LocalCaller()
	caller.Authority = ports.ClusterAuthority
	if shared {
		caller.Principal = "codex"
	}
	var service cluster.Service
	var scheduler, competitor cluster.Scheduler
	var client *cluster.NodeProxyClient
	attachPeer := func(proxy *cluster.NodeProxyClient) {
		peer.node.Authority = proxy
		rt := peer.node.Runtime.(cluster.LocalNodeRuntime)
		rt.GitAuthority = proxy
		peer.node.Runtime = rt
		peer.node.Parent.Runtime = rt
		peer.node.Parent.Authority = proxy
	}
	connect := func() {
		t.Helper()
		proxyServer := httptest.NewUnstartedServer(nil)
		hosts := map[string]bool{proxyServer.Listener.Addr().String(): true}
		var proxy *cluster.NodeProxyHandler
		var err error
		if shared {
			proxy, err = cluster.NewNodeProxyHandler(cluster.NodeProxyHandlerConfig{Backend: backend, AllowedHosts: hosts, NodeTokens: map[ports.NodeID]string{other.Node: tokens[other.Node]}})
		} else {
			proxy, err = (&host.Services{Controller: db}).EmbeddedProxy(hosts)
		}
		must(t, err)
		proxyServer.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if interrupt.Load() {
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					panic(http.ErrAbortHandler)
				}
				r.Body = io.NopCloser(bytes.NewReader(raw))
				var msg struct {
					Operation string
					Arguments ports.ClusterSettlement
				}
				if json.Unmarshal(raw, &msg) == nil && msg.Operation == "settle_command" && msg.Arguments.Command != nil && interrupt.CompareAndSwap(true, false) {
					// Node.finish has durably finished its journal. The controller
					// has not yet received a byte of the settlement.
					committed <- msg.Arguments
					<-freed
					panic(http.ErrAbortHandler)
				}
			}
			proxy.ServeHTTP(w, r)
		})
		proxyServer.Start()
		t.Cleanup(func() { proxyServer.Close(); must(t, proxy.Close()) })
		client, err = cluster.NewNodeProxyClient(cluster.NodeProxyClientConfig{Cluster: b.Cluster, Node: other.Node, ControllerURL: proxyServer.URL, AllowHTTP: true, Token: tokens[other.Node]})
		must(t, err)
		issued := client
		t.Cleanup(func() { must(t, issued.Close()) })
	}
	configure := func() {
		t.Helper()
		var e error
		var transport ports.NodeRPC = rpc
		var permissions map[ports.PrincipalID]cluster.PrincipalGrant
		if shared {
			principal := cluster.PrincipalGrant{
				Scopes:       map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeControl: true, ports.ScopeHuman: true},
				Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{b.Node: {alias: true}, other.Node: {alias: true}},
			}
			permissions = map[ports.PrincipalID]cluster.PrincipalGrant{caller.Principal: principal}
		} else {
			transport, permissions, e = (&host.Services{Controller: db}).EmbeddedPlacement(edge.node)
			must(t, e)
			if mixed, ok := transport.(cluster.RPCClient); ok {
				// Trust only the loopback fixture's ephemeral TLS certificate.
				mixed.HTTP = rpc.HTTP
				transport = mixed
			}
		}
		service, scheduler, e = cluster.NewController(authority, authority, authority, transport, permissions, "scheduler-a", time.Minute, 30*time.Second)
		must(t, e)
		_, competitor, e = cluster.NewController(second, second, second, transport, permissions, "scheduler-b", time.Minute, 30*time.Second)
		must(t, e)
	}
	bind(edge, backend)
	configure()
	submit := func(id ports.NodeID, key ports.RequestKey) ports.SubmissionReceipt {
		t.Helper()
		raw := ports.JSONDocument(jsonText(t, map[string]any{"schema_version": 1, "repo": alias, "base_ref": edge.spec.Base, "worker_contract": makeContract(string(key), false)}))
		q := ports.SubmitRequest{Key: &key, SpecSource: ports.SpecSource{RawSpec: raw, RepoAlias: alias}}
		if id == b.Node {
			q.LocalRepoPath = edge.repo.Root
			r, e := service.SubmitLocal(ctx, caller, q, edge.node)
			must(t, e)
			return r
		}
		q.Node = &id
		r, e := service.Submit(ctx, caller, q)
		must(t, e)
		return r
	}
	tick := func(s *cluster.Scheduler) {
		t.Helper()
		worked, e := s.Tick(ctx)
		must(t, e)
		if !worked {
			t.Fatal("lost pending task")
		}
	}
	var first ports.SubmissionReceipt
	run := func(id ports.NodeID) {
		t.Helper()
		queue := started(id)
		if len(queue) == 0 {
			row, _ := authority.ClusterTask(ctx, first.Task.ID)
			t.Fatal("missing execution", id, row.Status, row.Fault)
		}
		site := edge
		if id == other.Node {
			site = peer
		}
		pr := queue[len(queue)-1]
		until := time.Now().Add(25 * time.Second)
		for time.Now().Before(until) {
			r, e := site.store.Run(ctx, pr.RunID)
			must(t, e)
			if r.State == ports.RunSettled && r.Launch != nil && r.Launch.Claimed && r.Executor != nil {
				// Settlement precedes process teardown. The next DAG checkpoint
				// needs an idle execution site as well as a durable run result.
				observation, e := (platform.Inspector{}).Inspect(ctx, *r.Executor)
				if e == nil && (observation.Disposition == ports.ProcessAbsent || observation.Disposition == ports.ProcessExited ||
					observation.Disposition == ports.ProcessOther || observation.Zombie) {
					return
				}
			}
			time.Sleep(50 * time.Millisecond)
		}
		log, _ := os.ReadFile(filepath.Join(site.root, "runtime", string(pr.Task.ID), string(pr.RunID), "runner.log"))
		t.Fatalf("executor did not settle %s %s", pr.RunID, log)
	}
	// PostgreSQL stores command results as jsonb. Compare all receipt
	// fields independently of whitespace and key order on either store.
	canonical := func(doc ports.JSONDocument) []byte {
		t.Helper()
		encoded, err := contract.CanonicalJSON(doc)
		must(t, err)
		return encoded
	}
	receipts := map[ports.TaskID]string{}
	completed := func(q ports.SubmissionReceipt) ports.CommandRecord {
		t.Helper()
		row, e := authority.ClusterTask(ctx, q.Task.ID)
		must(t, e)
		if row.Status != "completed" || row.Placement.Reserved || row.Snapshot == nil {
			t.Fatalf("not completed: %s reserved=%v fault=%v", row.Status, row.Placement.Reserved, row.Fault)
		}
		journal, e := authority.CommandHistory(ctx, q.Task.ID, ports.InputPage{})
		must(t, e)
		if len(journal.Items) != 1 || q.Command == nil || journal.Items[0].ID != *q.Command || journal.Items[0].State != ports.CommandAcknowledged {
			t.Fatal("missing unique launch receipt")
		}
		var out struct {
			Data struct {
				Run ports.RunID `json:"run_id"`
			} `json:"data"`
		}
		cmd := journal.Items[0]
		must(t, json.Unmarshal(cmd.Result, &out))
		snapshot := decode[record.ClusterObservation](t, row.Snapshot.Document)
		if row.Task.ID != q.Task.ID || row.Task.ControlEpoch == nil || cmd.TaskID != q.Task.ID || cmd.Kind != ports.CommandSubmit ||
			out.Data.Run == "" || !snapshot.CompletedRun() || !ports.Equal(snapshot.Execution.Run, &out.Data.Run) {
			t.Fatal("controller snapshot and command disagree on task or run")
		}
		site := edge
		if row.Placement.Node == other {
			site = peer
		}
		// The command journal is separate from both the controller history
		// and the runtime ledger. Read the effect under the recovered fence.
		entry, e := site.node.Journal.ReadCommand(ctx, ports.NodeFence{
			Binding: row.Placement.Node, TaskID: q.Task.ID, Epoch: *row.Task.ControlEpoch, Version: cmd.Version,
		}, cmd)
		must(t, e)
		if entry == nil || entry.State != ports.EffectApplied || !ports.Equal(entry.RunID, &out.Data.Run) ||
			!bytes.Equal(canonical(entry.Receipt), canonical(cmd.Result)) {
			t.Fatalf("execution journal disagrees with command %s for %s run %s", cmd.ID, q.Task.ID, out.Data.Run)
		}
		runs, e := site.store.Runs(ctx, row.Placement.LocalTaskID)
		must(t, e)
		if len(runs) != 1 || runs[0].Binding.RunID != out.Data.Run {
			t.Fatalf("expected exactly one execution for %s matching %s, got %d", q.Task.ID, out.Data.Run, len(runs))
		}
		run, e := site.store.Run(ctx, out.Data.Run)
		must(t, e)
		if run.Binding.Task.ID != q.Task.ID || run.Launch == nil || !run.Launch.Claimed || run.Executor == nil || run.State != ports.RunSettled {
			t.Fatal("execution ledger does not match the control command")
		}
		checks, e := site.store.CurrentChecks(ctx, row.Placement.LocalTaskID, &out.Data.Run)
		must(t, e)
		if len(checks) != 1 || checks[0].Criterion != "fixture" || checks[0].State != "passed" ||
			len(checks[0].Invocations) != 1 || !checks[0].Invocations[0].Passed || checks[0].Invocations[0].ExitCode != 0 {
			t.Fatal("missing passing host check for the claimed run")
		}
		proof := checks[0].Proof
		if proof.ReceiptID == "" || proof.Binding.RunID == nil || *proof.Binding.RunID != out.Data.Run ||
			proof.Binding.TaskID != row.Placement.LocalTaskID {
			t.Fatal("host check does not bind the settled run")
		}
		if prior, ok := receipts[q.Task.ID]; ok && prior != proof.ReceiptID {
			t.Fatal("recovery replaced the host check receipt")
		}
		receipts[q.Task.ID] = proof.ReceiptID
		t.Logf("completed %s on %s, command %s journal %s, run %s, receipt %s",
			q.Task.ID, row.Placement.Node.Node, cmd.ID, entry.State, out.Data.Run, proof.ReceiptID)
		return cmd
	}
	first = submit(b.Node, "first")
	if shared {
		// Each scheduler owns a different Store and transaction. A controller
		// arriving after release may observe the run but must never reissue it.
		// Keep the worker live until both claims return so the settlement
		// tick below always observes the same boundary.
		hold := filepath.Join(edge.root, "hold")
		must(t, os.WriteFile(hold, nil, 0600))
		start := make(chan struct{})
		var group sync.WaitGroup
		for _, owner := range []*cluster.Scheduler{&scheduler, &competitor} {
			group.Go(func() {
				<-start
				if _, e := owner.Tick(ctx); e != nil {
					t.Error(e)
				}
			})
		}
		close(start)
		group.Wait()
		must(t, os.Remove(hold))
		if len(started(b.Node)) != 1 {
			t.Fatalf("concurrent dispatch count %d", len(started(b.Node)))
		}
	} else {
		tick(&scheduler)
	}
	run(b.Node)
	tick(&scheduler)
	completed(first)
	initial, e := authority.ClusterTask(ctx, first.Task.ID)
	must(t, e)
	completedSnapshot := initial.Snapshot
	var stalled atomic.Bool
	waiting, release := make(chan struct{}), make(chan struct{})
	// Delay an authentic workflow_query reply across a generation change.
	// Both requests must pass the live node's identity and member fences.
	type memberQuery struct {
		run      ports.RunID
		replay   []byte
		observed chan []byte
	}
	var intercept atomic.Pointer[memberQuery]
	listener := httptest.NewUnstartedServer(nil)
	serve := cluster.RPCHandler{Node: peer.node, ControllerToken: tokens[other.Node], AllowedHosts: map[string]bool{listener.Listener.Addr().String(): true}}
	listener.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			if stalled.CompareAndSwap(true, false) {
				close(waiting)
				select {
				case <-release:
				case <-r.Context().Done():
				}
			}
			panic(http.ErrAbortHandler)
		}
		if drop.Load() {
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				panic(err)
			}
			r.Body = io.NopCloser(bytes.NewReader(raw))
			var q struct{ Operation string }
			if json.Unmarshal(raw, &q) == nil && q.Operation == "apply" && drop.CompareAndSwap(true, false) {
				serve.ServeHTTP(httptest.NewRecorder(), r)
				down.Store(true)
				panic(http.ErrAbortHandler)
			}
		}
		if r.Body != nil {
			raw, e := io.ReadAll(r.Body)
			if e != nil {
				panic(http.ErrAbortHandler)
			}
			r.Body = io.NopCloser(bytes.NewReader(raw))
			var request struct {
				Operation string
				Arguments json.RawMessage
			}
			if json.Unmarshal(raw, &request) != nil {
				panic(http.ErrAbortHandler)
			}
			if request.Operation == "workflow_validate" {
				var spec ports.SpecSource
				if json.Unmarshal(request.Arguments, &spec) != nil || spec.SpecDirectory != "" || spec.LocalRepoPath != "" || bytes.Contains(request.Arguments, []byte(edge.repo.Root)) {
					t.Error("host path reached remote validation")
					panic(http.ErrAbortHandler)
				}
			}
			if q := intercept.Load(); q != nil && request.Operation == "workflow_query" {
				var f ports.ParentFence
				if json.Unmarshal(request.Arguments, &f) == nil && ports.Equal(f.RunID, &q.run) && intercept.CompareAndSwap(q, nil) {
					live := httptest.NewRecorder()
					serve.ServeHTTP(live, r)
					response := live.Body.Bytes()
					q.observed <- response
					if live.Code == http.StatusOK && q.replay != nil {
						response = q.replay
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(live.Code)
					_, _ = w.Write(response)
					return
				}
			}
		}
		serve.ServeHTTP(w, r)
	})
	listener.StartTLS()
	t.Cleanup(listener.Close)
	rpc.HTTP = listener.Client()
	rpc.Endpoints = map[ports.NodeID]cluster.NodeEndpoint{other.Node: {URL: listener.URL, Token: tokens[other.Node]}}
	if !shared {
		sites, err := db.NodeInventory(ctx)
		must(t, err)
		if len(sites) != 1 || sites[0].Binding != b {
			t.Fatal("expected only local enrollment")
		}
		t.Setenv("ATO_CLUSTER_TEST_PEER", tokens[other.Node])
		peers := map[ports.NodeID]sqlite.EmbeddedPeer{other.Node: {ClusterNodeConfig: configs[other.Node], URL: listener.URL, TokenEnv: "ATO_CLUSTER_TEST_PEER", Grants: []ports.RepoAlias{alias}}}
		local := host.Services{Controller: db}
		basePolicy := db.EmbeddedPolicyDigest()
		denied := peers[other.Node]
		denied.Grants = []ports.RepoAlias{"unregistered"}
		requireCode(t, local.ConfigureExecutionNodes(ctx, basePolicy, map[ports.NodeID]sqlite.EmbeddedPeer{other.Node: denied}), ports.ErrForbidden)
		must(t, local.ConfigureExecutionNodes(ctx, db.EmbeddedPolicyDigest(), peers))
		_, err = db.ClusterTask(ctx, first.Task.ID)
		requireCode(t, err, ports.ErrBindingChanged)
		reload()
		requireCode(t, db.ConfigureEmbeddedPeers(ctx, basePolicy, nil), ports.ErrBindingChanged)
		if len(db.EmbeddedPeers()) != 1 {
			t.Fatal("lost enrollment")
		}
		edge.node.Authority = db
		rt := edge.node.Runtime.(cluster.LocalNodeRuntime)
		rt.GitAuthority = db
		edge.node.Runtime = rt
		edge.node.Parent.Authority = db
		edge.node.Parent.Runtime = rt
		configure()
		completed(first)
	}
	connect()
	bind(peer, client)
	configure()
	// Stop a control process exactly between node commit and settlement.
	// Only the node and the authority persist across takeover.
	if db != nil {
		controller.Database = db.Path
	}
	controller.Configs = configs
	controller.Endpoint = rpc.Endpoints[other.Node]
	controller.Certificate = listener.Certificate().Raw
	must(t, os.WriteFile(filepath.Join(peer.root, "hold"), nil, 0600))
	crash := submit(other.Node, "crash")
	interrupt.Store(true)
	startOwner := func() *exec.Cmd {
		t.Helper()
		exe, err := os.Executable()
		must(t, err)
		cmd := exec.CommandContext(ctx, exe, "-test.run=^TestSchedulerOwner$")
		cmd.Env = []string{"HOME=" + edge.root, "PATH=/usr/bin:/bin", "SCHEDULER_TEST=" + base64.StdEncoding.EncodeToString([]byte(jsonText(t, controller)))}
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		must(t, cmd.Start())
		return cmd
	}
	owner := startOwner()
	var interrupted ports.ClusterSettlement
	select {
	case interrupted = <-committed:
	case <-time.After(12 * time.Second):
		owner.Process.Kill()
		owner.Wait()
		t.Fatal("journal commit not observed")
	}
	issued := started(other.Node)
	if len(issued) != 1 || interrupted.Command == nil || interrupted.Command.ID != *crash.Command {
		t.Fatal("interrupted settlement did not identify a unique dispatch")
	}
	original := issued[0]
	// Read the execution site's journal itself, while the settlement RPC is
	// still blocked. Neither a launch reply nor its intercepted payload alone
	// proves that a new owner can recover this receipt.
	checkJournal := func(epoch ports.Epoch) {
		t.Helper()
		cmd := *interrupted.Command
		entry, err := peer.node.Journal.ReadCommand(ctx, ports.NodeFence{
			Binding: other, TaskID: crash.Task.ID, Epoch: epoch, Version: cmd.Version,
		}, cmd)
		must(t, err)
		if entry == nil || entry.State != ports.EffectApplied || entry.RunID == nil ||
			*entry.RunID != original.RunID || !bytes.Equal(entry.Receipt, cmd.Result) {
			t.Fatal("execution journal lost the original command, run or receipt")
		}
	}
	checkJournal(interrupted.Lease.Epoch)
	for until := time.Now().Add(5 * time.Second); ; {
		if _, err := os.Stat(filepath.Join(peer.root, "claimed-"+string(original.RunID))); err == nil {
			break
		}
		if time.Now().After(until) {
			t.Fatal("worker did not enter offline adapter")
		}
		time.Sleep(25 * time.Millisecond)
	}
	live, e := peer.store.Run(ctx, original.RunID)
	must(t, e)
	if live.State != ports.RunRunning || live.Executor == nil || live.Launch == nil || !live.Launch.Claimed {
		t.Fatal("missing executor claim")
	}
	must(t, owner.Process.Kill())
	if owner.Wait() == nil {
		t.Fatal("scheduler unexpectedly survived termination")
	}
	down.Store(true)
	unfreeze.Do(func() { close(freed) })
	pending, e := authority.PendingCommand(ctx, crash.Task.ID)
	must(t, e)
	if pending == nil || pending.State != ports.CommandUnknown || pending.ID != *crash.Command {
		t.Fatal("dispatch not unknown")
	}
	independentRun := submit(b.Node, "during-crash")
	tick(&scheduler)
	run(b.Node)
	for range 4 {
		tick(&scheduler)
		settled, e := authority.ClusterTask(ctx, independentRun.Task.ID)
		must(t, e)
		if !settled.Placement.Reserved {
			break
		}
	}
	completed(independentRun)
	must(t, os.Remove(filepath.Join(peer.root, "hold")))
	run(other.Node)
	if wait := time.Until(interrupted.Lease.Until); wait > 0 {
		time.Sleep(wait + 50*time.Millisecond)
	}
	down.Store(false)
	must(t, startOwner().Wait())
	recovered, e := authority.ClusterTask(ctx, crash.Task.ID)
	must(t, e)
	if recovered.Task.ControlEpoch == nil || *recovered.Task.ControlEpoch <= interrupted.Lease.Epoch || recovered.Lease != nil {
		t.Fatal("takeover did not acquire and release a higher lease epoch")
	}
	checkJournal(*recovered.Task.ControlEpoch)
	requireCode(t, authority.SettleCommand(ctx, interrupted), ports.ErrLeaseLost)
	completed(crash)
	if len(started(other.Node)) != 1 {
		t.Fatal("recovery repeated launch")
	}
	journal, e := authority.CommandHistory(ctx, crash.Task.ID, ports.InputPage{})
	must(t, e)
	if len(journal.Items) != 1 || journal.Items[0].ID != interrupted.Command.ID {
		t.Fatal("recovered command identity changed")
	}
	if !bytes.Equal(canonical(journal.Items[0].Result), canonical(interrupted.Command.Result)) {
		t.Fatal("recovered receipt differs from durable journal")
	}
	resetHandles(other.Node)
	select {
	case <-independent:
	default:
	}
	must(t, os.WriteFile(filepath.Join(peer.root, "hold"), nil, 0600))
	remote := submit(other.Node, "remote")
	// A full placement must never fall through to the idle local node.
	overloaded := ports.SubmitRequest{Key: new(ports.RequestKey("full")), SpecSource: ports.SpecSource{
		RepoAlias: alias, Node: &other.Node, RawSpec: ports.JSONDocument(jsonText(t, map[string]any{
			"schema_version": 1, "repo": alias, "base_ref": edge.spec.Base, "worker_contract": makeContract("second", false),
		})),
	}}
	_, e = service.Submit(ctx, caller, overloaded)
	requireCode(t, e, ports.ErrNodeCapacity)
	stale, e := authority.ClaimTask(ctx, "abandoned", time.Minute)
	must(t, e)
	if stale == nil || stale.TaskID != remote.Task.ID {
		t.Fatal("no reservation")
	}
	worked, e := competitor.Tick(ctx)
	must(t, e)
	if worked {
		t.Fatal("competing dispatch under live lease")
	}
	if !shared {
		// Pause inside the actual authenticated begin/finish callbacks. Each
		// independent submission and settlement needs the SQLite writer.
		cmd, e := authority.PendingCommand(ctx, remote.Task.ID)
		must(t, e)
		request := ports.LeaseCommand{Lease: *stale, Command: cmd.ID, Node: other, Version: cmd.Version}
		calls := []func(func() error) error{
			func(wait func() error) error {
				return client.WithTaskCommandFence(ctx, request, func(context.Context, ports.ClusterTask, ports.CommandRecord) error { return wait() })
			},
			func(wait func() error) error {
				return client.WithTaskCommandInputs(ctx, request, func(context.Context, ports.ClusterTask, ports.CommandRecord, []ports.InputRecord) error {
					return wait()
				})
			},
			func(wait func() error) error {
				return client.WithStandaloneInputs(ctx, *stale, other, func(context.Context, ports.ClusterTask, []ports.InputRecord) error { return wait() })
			},
		}
		// One slot, no finish message until the server has expired the
		// session. The immediately following command must acquire it.
		deadlineServer := httptest.NewUnstartedServer(nil)
		defer deadlineServer.Close()
		limited, e := cluster.NewNodeProxyHandler(cluster.NodeProxyHandlerConfig{Backend: db, AllowedHosts: map[string]bool{deadlineServer.Listener.Addr().String(): true}, NodeTokens: map[ports.NodeID]string{other.Node: tokens[other.Node]}, FenceTimeout: 350 * time.Millisecond, MaxActiveFencesPerNode: 1})
		must(t, e)
		defer limited.Close()
		deadlineServer.Config.Handler = limited
		deadlineServer.Start()
		expired, e := cluster.NewNodeProxyClient(cluster.NodeProxyClientConfig{Cluster: b.Cluster, Node: other.Node, ControllerURL: deadlineServer.URL, AllowHTTP: true, Token: tokens[other.Node]})
		must(t, e)
		defer expired.Close()
		err := expired.WithTaskCommandFence(ctx, request, func(c context.Context, _ ports.ClusterTask, _ ports.CommandRecord) error {
			<-c.Done()
			time.Sleep(150 * time.Millisecond)
			return c.Err()
		})
		if err == nil {
			t.Fatal("late completion crossed timeout")
		}
		must(t, expired.WithTaskCommandFence(ctx, request, func(context.Context, ports.ClusterTask, ports.CommandRecord) error { return nil }))
		must(t, os.WriteFile(filepath.Join(edge.root, "hold"), nil, 0600))
		var local ports.SubmissionReceipt
		var successor *ports.TaskLease
		for i, call := range calls {
			reached := false
			err := call(func() error {
				reached = true
				switch i {
				case 0:
					local = submit(b.Node, "under-fence")
				case 1:
					tick(&scheduler)
				case 2:
					must(t, os.Remove(filepath.Join(edge.root, "hold")))
					run(b.Node)
					tick(&scheduler)
					completed(local)
					must(t, authority.ReleaseLease(ctx, *stale))
					successor, e = db.ClaimTaskByID(ctx, remote.Task.ID, "successor", time.Minute)
					must(t, e)
					if successor == nil || successor.Epoch <= stale.Epoch {
						t.Fatal("no new lease before late finish")
					}
				}
				return nil
			})
			if !reached {
				t.Fatalf("fence %d: %v", i, err)
			}
			if i == 2 {
				requireCode(t, err, ports.ErrLeaseLost)
			} else {
				must(t, err)
			}
		}
		must(t, db.ReleaseLease(ctx, *stale))
		must(t, client.WithTaskCommandFence(ctx, ports.LeaseCommand{Lease: *successor, Node: other, Command: cmd.ID, Version: cmd.Version},
			func(_ context.Context, _ ports.ClusterTask, current ports.CommandRecord) error {
				if current.ID != cmd.ID || current.State != cmd.State {
					t.Fatal("old finish modified the pending command")
				}
				return nil
			}))
		must(t, db.ReleaseLease(ctx, *successor))
		must(t, os.WriteFile(filepath.Join(edge.root, "hold"), nil, 0600))
		select {
		case <-independent:
		default:
		}
	} else {
		must(t, authority.ReleaseLease(ctx, *stale))
	}
	drop.Store(true)
	tick(&competitor)
	if !down.Load() || len(started(other.Node)) != 1 {
		t.Fatal("expected lost reply after journal commit")
	}
	history, e := authority.CommandHistory(ctx, remote.Task.ID, ports.InputPage{})
	must(t, e)
	if len(history.Items) != 1 || history.Items[0].State != ports.CommandAcknowledged {
		t.Fatalf("lost command: %+v", history)
	}
	receipt := history.Items[0]
	newer, e := authority.ClaimTask(ctx, "replay", time.Minute)
	must(t, e)
	if newer == nil || newer.Epoch <= stale.Epoch {
		t.Fatal("epoch did not advance")
	}
	if !shared {
		p := started(other.Node)[0]
		task, e := authority.ClusterTask(ctx, remote.Task.ID)
		must(t, e)
		rb := ports.RunBinding{Task: task.Task, RunID: p.RunID}
		inputs := ports.InputSnapshot{Digest: contract.SHA256([]byte("[]"))}
		must(t, client.BeginInputPublication(ctx, *newer, rb, inputs))
		_, e = client.WithInputPublication(ctx, *newer, rb, func(context.Context) (ports.GitPublication, error) {
			// Exercise the real publication callback, aborting before Git.
			// The local mutation must commit while the session is live.
			if _, err := service.Recheck(ctx, caller, ports.RecheckRequest{TaskID: independentRun.Task.ID, Key: new(ports.RequestKey("publication-check"))}); err != nil {
				return ports.GitPublication{}, err
			}
			if ok, err := scheduler.TickTask(ctx, independentRun.Task.ID); err != nil || !ok {
				return ports.GitPublication{}, fmt.Errorf("local recheck blocked by publication %v", err)
			}
			if err := db.ConfigureEmbeddedPeers(ctx, db.EmbeddedPolicyDigest(), db.EmbeddedPeers()); err != nil {
				return ports.GitPublication{}, err
			}
			return ports.GitPublication{}, contract.Error(ports.ErrStopped, nil)
		})
		requireCode(t, e, ports.ErrStopped)
		run(b.Node)
		if _, e = scheduler.TickTask(ctx, independentRun.Task.ID); e != nil {
			t.Fatal(e)
		}
	}
	must(t, authority.SettleCommand(ctx, ports.ClusterSettlement{Lease: *newer, Command: &receipt}))
	conflict := receipt
	conflict.Result = ports.JSONDocument(`{"different":true}`)
	requireCode(t, authority.SettleCommand(ctx, ports.ClusterSettlement{Lease: *newer, Command: &conflict}), ports.ErrRequestConflict)
	requireCode(t, authority.SettleCommand(ctx, ports.ClusterSettlement{Lease: *stale, Command: &receipt}), ports.ErrLeaseLost)
	must(t, authority.ReleaseLease(ctx, *newer))
	beforePartition := len(started(b.Node))
	select {
	case <-independent:
	default:
	}
	var next ports.SubmissionReceipt
	if shared {
		next = submit(b.Node, "independent")
		for i := 0; i < 4 && len(started(b.Node)) == beforePartition; i++ {
			tick(&scheduler)
		}
	} else {
		// Keep the remote request in flight while dispatching locally.
		// A serial loop would wait for the entire remote RPC deadline.
		func() {
			stalled.Store(true)
			runCtx, cancel := context.WithCancel(ctx)
			done := make(chan error, 1)
			go func() {
				done <- scheduler.Run(runCtx, 50*time.Millisecond, func(err error) { t.Logf("partition: %v", err) })
			}()
			defer func() {
				cancel()
				close(release)
				if err := <-done; err != context.Canceled {
					t.Errorf("shutdown: %v", err)
				}
			}()
			select {
			case <-waiting:
			case <-time.After(3 * time.Second):
				t.Fatal("remote reconciliation did not start")
			}
			next = submit(b.Node, "independent")
			select {
			case <-independent:
			case <-time.After(3 * time.Second):
				t.Fatal("site timeout blocked local dispatch")
			}
		}()
	}
	expectLocal := beforePartition + 1
	if len(started(b.Node)) != expectLocal {
		t.Fatal("partition starved local submission")
	}
	if !shared {
		must(t, os.Remove(filepath.Join(edge.root, "hold")))
	}
	run(b.Node)
	for range 4 {
		tick(&scheduler)
		row, e := authority.ClusterTask(ctx, next.Task.ID)
		must(t, e)
		if !row.Placement.Reserved {
			break
		}
	}
	completed(next)
	remoteRow, e := authority.ClusterTask(ctx, remote.Task.ID)
	must(t, e)
	if !remoteRow.Placement.Reserved || remoteRow.Fault == nil {
		t.Fatal("lost offline reservation")
	}
	if !shared {
		requireCode(t, db.ConfigureEmbeddedPeers(ctx, db.EmbeddedPolicyDigest(), nil), ports.ErrBusy)
		must(t, db.Close())
		must(t, os.Rename(db.Path, db.Path+".offline"))
		if e = db.Open(ctx); e == nil {
			t.Fatal("missing authority opened")
		}
		if _, e = scheduler.Tick(ctx); e == nil {
			t.Fatal("scheduler bypassed authority loss")
		}
		if _, e = os.Lstat(db.Path); !os.IsNotExist(e) {
			t.Fatal("replacement controller created")
		}
		must(t, os.Rename(db.Path+".offline", db.Path))
		must(t, db.Open(ctx))
		if _, err := client.ClusterTask(ctx, remote.Task.ID); err == nil {
			t.Fatal("old authorization session survived Close/Open")
		}
		connect()
		attachPeer(client)
	} else {
		reload()
	}
	configure()
	down.Store(false)
	if submit(other.Node, "remote").Task.ID != remote.Task.ID {
		t.Fatal("duplicate admission")
	}
	tick(&competitor)
	if len(started(other.Node)) != 1 {
		t.Fatal("duplicate remote dispatch")
	}
	must(t, os.Remove(filepath.Join(peer.root, "hold")))
	run(other.Node)
	tick(&scheduler)
	restored := completed(remote)
	if restored.ID != receipt.ID || restored.Digest != receipt.Digest || !bytes.Equal(canonical(restored.Result), canonical(receipt.Result)) {
		t.Fatal("reopening the controller replaced the acknowledged remote command or receipt")
	}
	completed(first)
	if !shared {
		// Replaying the old launch command after a new run was admitted
		// must not replace the new run snapshot, even with a current lease.
		workerBefore := started(b.Node)[0]
		history, e := authority.CommandHistory(ctx, first.Task.ID, ports.InputPage{})
		must(t, e)
		prior := history.Items[0]
		_, e = service.Recheck(ctx, caller, ports.RecheckRequest{TaskID: first.Task.ID, Key: new(ports.RequestKey("replace-first"))})
		must(t, e)
		tick(&scheduler)
		run(b.Node)
		lease, e := db.ClaimTaskByID(ctx, first.Task.ID, "late-run", time.Minute)
		must(t, e)
		if lease == nil {
			t.Fatal("new run never reserved")
		}
		before, e := authority.ClusterTask(ctx, first.Task.ID)
		must(t, e)
		must(t, authority.SettleCommand(ctx, ports.ClusterSettlement{Lease: *lease, Command: &prior, Snapshot: completedSnapshot}))
		after, e := authority.ClusterTask(ctx, first.Task.ID)
		must(t, e)
		if !bytes.Equal(before.Snapshot.Document, after.Snapshot.Document) || before.Version != after.Version || before.Status != after.Status {
			t.Fatal("old run replay changed placement")
		}
		must(t, authority.ReleaseLease(ctx, *lease))
		tick(&scheduler)
		after, e = authority.ClusterTask(ctx, first.Task.ID)
		must(t, e)
		replacement := started(b.Node)[len(started(b.Node))-1]
		if after.Status != "completed" || after.Placement.Reserved || workerBefore.RunID == replacement.RunID {
			t.Fatalf("no replacement run %s", after.Status)
		}
		observation := decode[record.ClusterObservation](t, after.Snapshot.Document)
		if !ports.Equal(observation.Execution.Run, &replacement.RunID) {
			t.Fatal("old receipt won")
		}
	}
	resetHandles(b.Node, other.Node)

	dag := ports.SubmitRequest{Key: new(ports.RequestKey("graph")), SpecSource: ports.SpecSource{RepoAlias: alias, RawSpec: ports.JSONDocument(jsonText(t, spec))}}
	graph, err := service.Submit(ctx, caller, dag)
	must(t, err)
	id := graph.Task.ID
	advance := func() ports.ParentSnapshot {
		t.Helper()
		var worked bool
		var e error
		if shared {
			worked, e = scheduler.Parents.Tick(ctx)
		} else {
			worked, e = scheduler.Parents.TickParent(ctx, id)
		}
		must(t, e)
		if !worked {
			t.Fatal("no active workflow")
		}
		p, e := authority.Parent(ctx, id)
		must(t, e)
		return p
	}
	advance()
	// The child already holds the only local slot. A standalone
	// submission races the live member through normal admission.
	crowded := overloaded
	crowded.Key = new(ports.RequestKey("standalone-vs-member"))
	crowded.Node = nil
	crowded.LocalRepoPath = edge.repo.Root
	_, err = service.SubmitLocal(ctx, caller, crowded, edge.node)
	requireCode(t, err, ports.ErrNodeCapacity)
	run(b.Node)
	advance()
	run(other.Node)
	advance()
	run(other.Node)
	view := advance()
	gate := view.Final
	if gate.State != "awaiting_acceptance" || gate.Artifact == nil || gate.Manifest == nil || gate.RunID == nil || view.Status == "completed" {
		t.Fatalf("missing final gate: %s", view.Document)
	}
	bound := ports.AcceptanceBinding{ProductID: gate.Artifact.ProductID, RunID: *gate.RunID, Generation: gate.Generation, InputSHA256: gate.Manifest.Digest}
	q := ports.AcceptRequest{Mutation: ports.Mutation{Key: new(ports.RequestKey("approve")), Target: ports.TaskTarget{TaskID: id, ChildTaskID: &gate.Task.ID}}, Binding: &bound, Note: []byte("verified synthetic products")}
	if !shared {
		lease, e := db.ClaimGraphRepair(ctx, id, "old-member", time.Minute)
		must(t, e)
		queryMember := func(member ports.ChildSnapshot, replay []byte, drive func()) []byte {
			t.Helper()
			q := &memberQuery{run: *member.RunID, replay: replay, observed: make(chan []byte, 1)}
			intercept.Store(q)
			drive()
			select {
			case wire := <-q.observed:
				report := decode[struct{ Data ports.ChildReport }](t, wire).Data
				if report.State != "verified" || report.Run == nil || report.Product == nil ||
					report.Run.Binding.Task.ID != member.Task.ID || !ports.Equal(report.Run.Binding.Task.Generation, &member.Generation) ||
					report.Run.Binding.RunID != q.run || report.Product.ID != member.Artifact.ProductID {
					t.Fatalf("node did not verify the expected member generation %d run %s", member.Generation, q.run)
				}
				return wire
			default:
				t.Fatal("scheduler did not query the expected member")
				return nil
			}
		}
		oldReply := queryMember(gate, nil, func() {
			ex, err := parent.Execution(view, gate.Task.ChildName, &lease)
			must(t, err)
			_, err = scheduler.Parents.Backend.QueryChild(ctx, ex)
			must(t, err)
		})
		fence := ports.ParentFence{ParentID: id, Owner: lease.Owner, Fence: lease.Epoch, ControlEpoch: view.Epoch, ChildName: gate.Task.ChildName, Generation: gate.Generation, RunID: gate.RunID}
		requireCode(t, client.WithParentFence(ctx, fence, other, false, func(_ context.Context, _ ports.ParentSnapshot) error {
			localSource := bytes.ReplaceAll(dag.RawSpec, []byte(`"west"`), []byte(`"local"`))
			key := ports.RequestKey("concurrent-graph")
			request := ports.SubmitRequest{Key: &key, SpecSource: ports.SpecSource{RawSpec: localSource, RepoAlias: alias}}
			independent, e := service.Submit(ctx, caller, request)
			if e != nil {
				return e
			}
			active, e := scheduler.Parents.TickParent(ctx, independent.Task.ID)
			if e != nil {
				return e
			}
			if !active {
				t.Fatal("local graph failed to start while peer absent")
			}
			run(b.Node)
			// STOP fences an outstanding checkpoint; the next pass
			// consumes it and releases the member reservation.
			prev, e := db.Parent(ctx, independent.Task.ID)
			if e != nil {
				return e
			}
			staleParent, e := db.ClaimGraphRepair(ctx, independent.Task.ID, "prior-parent", time.Minute)
			if e != nil {
				return e
			}
			_, e = service.Stop(ctx, caller, ports.Mutation{Key: new(ports.RequestKey("concurrent-stop")), Target: ports.TaskTarget{TaskID: independent.Task.ID}})
			if e != nil {
				return e
			}
			requireCode(t, db.SaveTransition(ctx, ports.ParentTransition{Before: prev, After: prev, Lease: &staleParent}), ports.ErrStaleRequest)
			if e = db.ReleaseParent(ctx, staleParent); e != nil {
				return e
			}
			for range 6 {
				active, e = scheduler.Parents.TickParent(ctx, independent.Task.ID)
				if e != nil {
					return e
				}
				if !active {
					break
				}
			}
			stopped, e := db.Parent(ctx, independent.Task.ID)
			if e != nil {
				return e
			}
			if stopped.Status != "stopped" || !stopped.Stop || stopped.Epoch <= prev.Epoch {
				t.Fatalf("STOP lost %s", stopped.Status)
			}
			requireCode(t, db.ConfigureEmbeddedPeers(ctx, db.EmbeddedPolicyDigest(), nil), ports.ErrBusy)
			return db.ReleaseParent(ctx, lease)
		}), ports.ErrLeaseLost)
		old := view
		_, e = service.Resume(ctx, caller, ports.ResumeRequest{Mutation: ports.Mutation{Key: new(ports.RequestKey("new-final")), Target: ports.TaskTarget{TaskID: gate.Task.ID}}})
		must(t, e)
		view = advance()
		if view.Final.Generation <= gate.Generation {
			t.Fatalf("final generation did not advance %s", view.Document)
		}
		_, e = service.InputAdd(ctx, caller, ports.InputAddRequest{Mutation: ports.Mutation{Target: q.Target, Key: new(ports.RequestKey("extra-input"))}, Text: "updated offline acceptance evidence"})
		must(t, e)
		for range 6 {
			if len(started(other.Node)) == 3 {
				break
			}
			view = advance()
		}
		if len(started(other.Node)) != 3 {
			t.Fatalf("generation did not relaunch %s", view.Document)
		}
		run(other.Node)
		view = advance()
		if view.Final.State == "blocked" && bytes.Contains(view.Final.Document, []byte(ports.ErrInputPending)) {
			_, e = service.Resume(ctx, caller, ports.ResumeRequest{Mutation: ports.Mutation{Key: new(ports.RequestKey("consume-material")), Target: ports.TaskTarget{TaskID: gate.Task.ID}}})
			must(t, e)
			for range 6 {
				view = advance()
				if len(started(other.Node)) == 4 {
					break
				}
			}
			run(other.Node)
			view = advance()
		}
		if view.Final.State != "awaiting_acceptance" || view.Final.RunID == nil || *view.Final.RunID == bound.RunID || view.Final.Artifact == nil || view.Final.Manifest == nil {
			t.Fatalf("replacement gate missing %s %s", view.Status, view.Final.State)
		}
		current := ports.AcceptanceBinding{ProductID: view.Final.Artifact.ProductID, RunID: *view.Final.RunID, Generation: view.Final.Generation, InputSHA256: view.Final.Manifest.Digest}
		if current.InputSHA256 == bound.InputSHA256 || current.ProductID == bound.ProductID {
			t.Fatal("material or product did not change")
		}
		for i, prior := range []ports.AcceptanceBinding{bound, current, current} {
			if i == 1 {
				prior.InputSHA256 = bound.InputSHA256
			}
			if i == 2 {
				prior.ProductID = bound.ProductID
			}
			attempt := q
			attempt.Key = new(ports.RequestKey(fmt.Sprintf("stale-%d", i)))
			attempt.Binding = &prior
			receipt, e := service.Accept(ctx, caller, attempt)
			if e == nil {
				view = advance()
				decision, err := db.ParentCommand(ctx, id, *receipt.Command)
				must(t, err)
				if decision.State != ports.CommandFailed || !bytes.Contains(decision.Result, []byte(ports.ErrProductChanged)) {
					t.Fatalf("stale decision %d %s %s", i, decision.State, decision.Result)
				}
			} else {
				requireCode(t, e, ports.ErrProductChanged)
			}
		}
		next, e := db.ClaimGraphRepair(ctx, id, "new-member", time.Minute)
		must(t, e)
		fence.Owner, fence.Fence, fence.ControlEpoch = next.Owner, next.Epoch, view.Epoch
		requireCode(t, client.WithParentFence(ctx, fence, other, false, func(context.Context, ports.ParentSnapshot) error { t.Fatal("old generation authorized"); return nil }), ports.ErrBindingChanged)
		requireCode(t, db.SaveTransition(ctx, ports.ParentTransition{Before: old, After: old, Lease: &lease}), ports.ErrLeaseLost)
		fresh, e := authority.Parent(ctx, id)
		must(t, e)
		if !bytes.Equal(fresh.Document, view.Document) || fresh.Final.Approval != nil {
			t.Fatal("late member changed product")
		}
		// The current scheduler has a valid lease and queries the replacement
		// run. Deliver the original verified report unchanged at that boundary.
		queryMember(fresh.Final, oldReply, func() {
			must(t, scheduler.Parents.Engine.TickLeased(ctx, next))
		})
		must(t, db.ReleaseParent(ctx, next))
		replayed, e := authority.Parent(ctx, id)
		must(t, e)
		member := replayed.Final
		audit := record.Get[record.Object](decode[record.Object](t, member.Document), "revalidation")
		if record.Get[string](audit, "last_step") != "binding" || record.Get[ports.ErrorCode](audit, "last_error") != ports.ErrBindingChanged ||
			member.State != "blocked" || member.Approval != nil || replayed.Status == "completed" {
			t.Fatalf("old member report was not rejected on execution binding: %s", member.Document)
		}
		if member.Task.ID != fresh.Final.Task.ID || member.Generation != current.Generation || !ports.Equal(member.RunID, &current.RunID) ||
			!reflect.DeepEqual(member.Artifact, fresh.Final.Artifact) || !reflect.DeepEqual(member.Manifest, fresh.Final.Manifest) {
			t.Fatal("old report displaced the replacement member, product or inputs")
		}
		// Resume revalidates the existing pin against the live site.
		_, e = service.Resume(ctx, caller, ports.ResumeRequest{Mutation: ports.Mutation{Key: new(ports.RequestKey("verify-current")), Target: q.Target}})
		must(t, e)
		view = advance()
		if view.Final.State != "awaiting_acceptance" || view.Final.Approval != nil ||
			!reflect.DeepEqual(view.Final.Artifact, fresh.Final.Artifact) || !ports.Equal(view.Final.RunID, &current.RunID) {
			t.Fatal("current report failed to restore the same acceptance gate")
		}
		t.Logf("rejected member report generation %d run %s, retained generation %d run %s product %s",
			gate.Generation, bound.RunID, current.Generation, current.RunID, current.ProductID)
		bound = current
		q.Binding = &bound
	}
	_, err = service.Accept(ctx, caller, q)
	must(t, err)
	view = advance()
	_, err = service.Accept(ctx, caller, q)
	must(t, err)
	rounds := 1
	if !shared {
		rounds++
	}
	if view.Status != "completed" || view.Final.Approval == nil || *view.Final.Approval != bound || len(started(b.Node)) != rounds || len(started(other.Node)) != 2*rounds {
		t.Fatalf("wrong final decision %s", view.Document)
	}
	t.Logf("workflow %s final %s product %s", id, bound.RunID, bound.ProductID)
	inventory, err := authority.NodeInventory(ctx)
	must(t, err)
	for _, site := range inventory {
		if site.Reservations != 0 {
			t.Fatalf("workflow retained %d slots on %s", site.Reservations, site.Binding.Node)
		}
	}
	if !shared {
		active, e := scheduler.Parents.TickParent(ctx, id)
		must(t, e)
		if active {
			t.Fatal("terminal workflow reclaimed")
		}
		peers := db.EmbeddedPeers()
		digest := db.EmbeddedPolicyDigest()
		must(t, db.ConfigureEmbeddedPeers(ctx, digest, peers))
		if _, e = client.ClusterTask(ctx, remote.Task.ID); e != nil {
			t.Fatal("no-op invalidated proxy", e)
		}
		obsolete := service
		_, e = client.ClusterInputs(ctx, remote.Task.ID)
		must(t, e)
		_, e = client.Parent(ctx, id)
		must(t, e)
		_, e = client.CommandHistory(ctx, remote.Task.ID, ports.InputPage{})
		must(t, e)
		_, e = client.ParentCommandHistory(ctx, id, ports.InputPage{})
		must(t, e)
		_, e = obsolete.Status(ctx, caller, ports.StatusRequest{Target: q.Target})
		must(t, e)
		repair, e := db.ClaimGraphRepair(ctx, id, "protect-terminal", time.Minute)
		must(t, e)
		requireCode(t, db.ConfigureEmbeddedPeers(ctx, digest, nil), ports.ErrBusy)
		must(t, db.ReleaseParent(ctx, repair))
		// Snapshot tokens as well as grants. A stale handler must not
		// authenticate against the handle subsequently installed in db.
		withdrawn := peers[other.Node]
		withdrawn.Grants = nil
		must(t, db.ConfigureEmbeddedPeers(ctx, digest, map[ports.NodeID]sqlite.EmbeddedPeer{other.Node: withdrawn}))
		retired := client
		checkRevoked := func() {
			if _, err := retired.ClusterTask(ctx, remote.Task.ID); err == nil {
				t.Fatal("revoked task read")
			}
			if _, err := retired.ClusterInputs(ctx, remote.Task.ID); err == nil {
				t.Fatal("revoked input read")
			}
			if _, err := retired.Parent(ctx, id); err == nil {
				t.Fatal("revoked parent read")
			}
			if _, err := retired.CommandHistory(ctx, remote.Task.ID, ports.InputPage{}); err == nil {
				t.Fatal("revoked journal read")
			}
			if _, err := retired.ParentCommandHistory(ctx, id, ports.InputPage{}); err == nil {
				t.Fatal("revoked workflow history")
			}
			if _, err := obsolete.Submit(ctx, caller, overloaded); err == nil {
				t.Fatal("revoked new submission")
			}
			if _, err := obsolete.Stop(ctx, caller, ports.Mutation{Key: new(ports.RequestKey("revoked-write")), Target: ports.TaskTarget{TaskID: remote.Task.ID}}); err == nil {
				t.Fatal("revoked standalone command")
			}
			if _, err := obsolete.Submit(ctx, caller, dag); err == nil {
				t.Fatal("revoked replay")
			}
			if _, err := obsolete.Accept(ctx, caller, q); err == nil {
				t.Fatal("revoked mutation")
			}
			if _, err := obsolete.Status(ctx, caller, ports.StatusRequest{Target: ports.TaskTarget{TaskID: remote.Task.ID}}); err == nil {
				t.Fatal("revoked task status")
			}
			if _, err := obsolete.Submit(ctx, caller, ports.SubmitRequest{Key: new(ports.RequestKey("revoked-new")), SpecSource: overloaded.SpecSource}); err == nil {
				t.Fatal("revoked fresh submission")
			}
			if _, err := obsolete.Status(ctx, caller, ports.StatusRequest{Target: q.Target}); err == nil {
				t.Fatal("revoked status")
			}
		}
		checkRevoked()
		must(t, db.Close())
		must(t, db.Open(ctx))
		checkRevoked()
		_, e = db.ClusterTask(ctx, remote.Task.ID)
		must(t, e)
		configure()
		if _, err := service.Status(ctx, caller, ports.StatusRequest{Target: q.Target}); err == nil {
			t.Fatal("withdrawn grant exposed workflow member")
		}
		if _, err := service.Submit(ctx, caller, dag); err == nil {
			t.Fatal("withdrawn grant authorized replay")
		}
		must(t, db.ConfigureEmbeddedPeers(ctx, db.EmbeddedPolicyDigest(), nil))
		checkRevoked()
		must(t, db.Close())
		must(t, db.Open(ctx))
		checkRevoked()
		obs, e := peer.node.Observation(ctx)
		must(t, e)
		requireCode(t, db.RecordNodeHeartbeat(ctx, obs), ports.ErrNodeUnavailable)
		must(t, db.ConfigureEmbeddedPeers(ctx, db.EmbeddedPolicyDigest(), peers))
		must(t, db.Close())
		must(t, db.Open(ctx))
		inventory, e := db.NodeInventory(ctx)
		must(t, e)
		if len(inventory) != 2 || inventory[1].Binding != other || inventory[1].Current {
			t.Fatal("lost or implicitly activated historical binding")
		}
		checkRevoked()
		requireCode(t, db.RecordNodeHeartbeat(ctx, obs), ports.ErrBindingChanged)
		obs.Binding.Instance = "replacement"
		requireCode(t, db.BindNodeHeartbeat(ctx, obs, []ports.Repository{peer.repo}, configs[other.Node].TokenSHA), ports.ErrBindingChanged)
		obs.Binding = other
		must(t, db.BindNodeHeartbeat(ctx, obs, []ports.Repository{peer.repo}, configs[other.Node].TokenSHA))
		refreshed, e := db.NodeInventory(ctx)
		must(t, e)
		if !refreshed[1].Current {
			t.Fatal("qualified heartbeat failed")
		}
		connect()
		beforeRotation := client
		_, e = beforeRotation.ClusterTask(ctx, remote.Task.ID)
		must(t, e)
		rotated := peers[other.Node]
		rotated.TokenSHA = contract.SHA256([]byte(fixtureNodeToken + "-rotated"))
		must(t, db.ConfigureEmbeddedPeers(ctx, db.EmbeddedPolicyDigest(), map[ports.NodeID]sqlite.EmbeddedPeer{other.Node: rotated}))
		must(t, db.Close())
		must(t, db.Open(ctx))
		checkRevoked()
		if _, err := beforeRotation.ClusterTask(ctx, remote.Task.ID); err == nil {
			t.Fatal("old credential still active")
		}
		requireCode(t, db.BindNodeHeartbeat(ctx, obs, []ports.Repository{peer.repo}, configs[other.Node].TokenSHA), ports.ErrForbidden)
		must(t, db.BindNodeHeartbeat(ctx, obs, []ports.Repository{peer.repo}, rotated.TokenSHA))
		refreshed, e = db.NodeInventory(ctx)
		must(t, e)
		if refreshed[1].Current {
			t.Fatal("pre-rotation sample made replacement ready")
		}
		must(t, db.ConfigureEmbeddedPeers(ctx, db.EmbeddedPolicyDigest(), peers))
		must(t, db.Close())
		must(t, db.Open(ctx))
		checkRevoked()
		obs, e = peer.node.Observation(ctx)
		must(t, e)
		must(t, db.BindNodeHeartbeat(ctx, obs, []ports.Repository{peer.repo}, configs[other.Node].TokenSHA))
		configure()
		if _, err := service.Status(ctx, caller, ports.StatusRequest{Target: q.Target}); err != nil {
			t.Fatal("current scope lost history", err)
		}
		completed(remote)
		connect()
		attachPeer(client)
		// Hold permission for the maintenance command after the capacity
		// reservation has already been returned.
		_, e = service.Land(ctx, caller, ports.LandRequest{TaskID: remote.Task.ID, Key: new(ports.RequestKey("offline-land"))})
		must(t, e)
		land, e := db.ClaimTaskByID(ctx, remote.Task.ID, "landing-owner", time.Minute)
		must(t, e)
		queued, e := db.PendingCommand(ctx, remote.Task.ID)
		must(t, e)
		if land == nil || queued == nil || queued.Kind != ports.CommandLand {
			t.Fatal("no landing command")
		}
		queued.State = ports.CommandUnknown
		must(t, db.SettleCommand(ctx, ports.ClusterSettlement{Lease: *land, Command: queued}))
		req := ports.LeaseCommand{Lease: *land, Node: other, Command: queued.ID, Version: queued.Version}
		requireCode(t, client.WithTaskCommandInputs(ctx, req, func(context.Context, ports.ClusterTask, ports.CommandRecord, []ports.InputRecord) error {
			stand := submit(b.Node, "during-landing")
			worked, e := scheduler.TickTask(ctx, stand.Task.ID)
			if e != nil {
				return e
			}
			if !worked {
				t.Fatal("maintenance blocked local dispatch")
			}
			run(b.Node)
			if _, e = scheduler.TickTask(ctx, stand.Task.ID); e != nil {
				return e
			}
			completed(stand)
			return db.ReleaseLease(ctx, *land)
		}), ports.ErrLeaseLost)
		unknown, e := db.PendingCommand(ctx, remote.Task.ID)
		must(t, e)
		requireCode(t, db.ConfigureEmbeddedPeers(ctx, db.EmbeddedPolicyDigest(), nil), ports.ErrBusy)
		if unknown == nil || unknown.ID != queued.ID || unknown.State != ports.CommandUnknown {
			t.Fatal("late gate changed landing")
		}
		row, e := db.ClusterTask(ctx, remote.Task.ID)
		must(t, e)
		active, e = db.HasWork(ctx, remote.Task.ID)
		must(t, e)
		if !active || row.Lease != nil || row.Placement.Reserved {
			t.Fatal("reservation-free unknown command lost its wakeup")
		}
		// Recover the original command via the same private claim used by
		// the desktop driver. The node journal has no issued landing effect.
		worked, e = competitor.TickTask(ctx, remote.Task.ID)
		must(t, e)
		outcome, e := db.CommandHistory(ctx, remote.Task.ID, ports.InputPage{})
		must(t, e)
		if !worked || len(outcome.Items) != 2 || outcome.Items[1].ID != queued.ID || outcome.Items[1].State != ports.CommandFailed {
			t.Fatal("unknown landing was not reconciled against its original intent")
		}
		// Reuse the same authenticated loopback worker with a production
		// desktop installation and the CLI file format.
		desktopGraph(t, edge, peer, peers[other.Node], listener, dag)
	}
}

// Offline adapter only. The production launcher owns the intent, PID and
// inherited pipe. ServeExecutor reconstructs preparation from the node DB.
func TestSchedulerExecutor(t *testing.T) {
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

func schedulerRuntime(t *testing.T, f *localFixture, codec contract.Codec) localGitParentEnv {
	worker := workflowFixtureWorker(func(ctx context.Context, r ports.WorkerRequest) (ports.WorkerResult, error) {
		run := r.Dispatch.Run
		marker := filepath.Join(f.root, "claimed-"+string(run.RunID))
		file, err := os.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return ports.WorkerResult{}, err
		}
		_, err = fmt.Fprint(file, os.Getpid())
		file.Close()
		if err != nil {
			return ports.WorkerResult{}, err
		}
		if _, err := os.Stat(filepath.Join(f.root, "worker-blocked")); err == nil {
			return ports.WorkerResult{Status: ports.WorkerBlocked, Reported: true, Blocker: "fixture blocked", NextStep: "Inspect the fixture evidence."}, nil
		}
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			if _, e := os.Stat(filepath.Join(f.root, "hold")); os.IsNotExist(e) {
				break
			}
			select {
			case <-ctx.Done():
				return ports.WorkerResult{}, ctx.Err()
			case <-time.After(25 * time.Millisecond):
			}
		}
		name := run.Task.ChildName
		err = os.WriteFile(filepath.Join(r.Worktree, name+".txt"), []byte(name), 0600)
		return ports.WorkerResult{Status: ports.WorkerCompleted, Reported: true}, err
	})
	return newLocalGitParentEnv(t, f, codec, map[ports.ProviderKind]ports.WorkerAdapter{ports.ProviderCodex: worker, ports.ProviderClaude: worker},
		historicalChildRuntime{ChildRuntime: &host.RuntimeHost{App: f.app, Queries: f.queries}, store: f.store}, func(ports.RunPreparation) { panic("unexpected local engine") })
}

type controllerFixture struct {
	Database, Socket string
	Configs          map[ports.NodeID]record.ClusterNodeConfig
	Endpoint         cluster.NodeEndpoint
	Certificate      []byte
	Policy           ports.JSONDocument
}

// This helper runs in a separate test process. It receives no preparations,
// task IDs, run IDs or command state. It discovers work only through ClaimTask.
func TestSchedulerOwner(t *testing.T) {
	arg := os.Getenv("SCHEDULER_TEST")
	if arg == "" {
		return
	}
	blob, err := base64.StdEncoding.DecodeString(arg)
	must(t, err)
	var cfg controllerFixture
	must(t, json.Unmarshal(blob, &cfg))
	ctx := t.Context()
	var store deploymentStore
	if cfg.Database != "" {
		db, err := sqlite.EmbeddedController(cfg.Database, contract.Codec{}, cfg.Configs["local"].TokenSHA, 1)
		must(t, err)
		must(t, db.Open(ctx))
		defer db.Close()
		store = db
	} else {
		pool, err := pgxpool.New(ctx, cfg.Socket)
		must(t, err)
		defer pool.Close()
		store = &postgres.Store{Pool: pool, Cluster: "local", Policy: cfg.Policy, PolicySHA: contract.SHA256(cfg.Policy), Nodes: cfg.Configs, Codec: contract.Codec{}}
	}
	cert, err := x509.ParseCertificate(cfg.Certificate)
	must(t, err)
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	rpc := cluster.RPCClient{Cluster: "local", HTTP: &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}}}, Endpoints: map[ports.NodeID]cluster.NodeEndpoint{"west": cfg.Endpoint}}
	s := cluster.Scheduler{Authority: store, Nodes: rpc, Owner: ports.OwnerID(fmt.Sprintf("instance-%d", os.Getpid())), LeaseDuration: 5 * time.Second, RPCTimeout: 4 * time.Second}
	worked, err := s.Tick(ctx)
	must(t, err)
	if !worked {
		t.Fatal("no persisted work")
	}
}

func TestSchedulerDesktopProcess(t *testing.T) {
	i := slices.Index(os.Args, "--")
	if i < 0 {
		return
	}
	args := os.Args[i+1:]
	cfg, err := os.ReadFile(args[0])
	must(t, err)
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(cfg) {
		t.Fatal("loopback CA")
	}
	http.DefaultClient = &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}}}
	if len(args) > 1 && args[1] == host.EmbeddedSchedulerArgument {
		flag := filepath.Join(filepath.Dir(args[0]), fmt.Sprintf("driver-%d", os.Getpid()))
		must(t, os.WriteFile(flag, nil, 0600))
		defer os.Remove(flag)
	}
	s, e := host.Bootstrap(t.Context())
	must(t, e)
	defer s.Close()
	desktopFixture(t, s, args[0])
	handled, err := host.ServeInternalExecutor(t.Context(), args[1:], s)
	must(t, err)
	if !handled {
		t.Fatal("expected a private scheduler or executor")
	}
}

func desktopFixture(t *testing.T, s *host.Services, ca string) {
	exe, err := os.Executable()
	must(t, err)
	wrapper := filepath.Join(filepath.Dir(ca), "private-runner")
	script := "#!/bin/sh\nexec '" + strings.ReplaceAll(exe, "'", "'\\''") + "' -test.run='^TestSchedulerDesktopProcess$' -- '" + strings.ReplaceAll(ca, "'", "'\\''") + "' \"$@\"\n"
	if _, err := os.Stat(wrapper); os.IsNotExist(err) {
		must(t, os.WriteFile(wrapper, []byte(script), 0700))
	}
	s.App.Launcher.(*runtime.Launcher).Executable = wrapper
	s.Executor.Workers[ports.ProviderCodex] = workflowFixtureWorker(func(ctx context.Context, r ports.WorkerRequest) (ports.WorkerResult, error) {
		name := r.Dispatch.Run.Task.ChildName
		root := filepath.Dir(ca)

		if name == "" {
			if _, err := os.Stat(filepath.Join(root, "offline-failure")); err == nil {
				return ports.WorkerResult{Status: ports.WorkerFailed, Reported: true, Summary: "isolated failure"}, nil
			}
			if _, err := os.Stat(filepath.Join(root, "request-input")); err == nil {
				return ports.WorkerResult{Status: ports.WorkerBlocked, Reported: true, Blocker: "decision required", NextStep: "respond", Summary: "waiting"}, nil
			}
			name = "standalone"
		}
		flag := filepath.Join(root, "started-"+name+"-"+string(r.Dispatch.Run.RunID))
		must(t, os.WriteFile(flag, []byte("worker"), 0600))
		for {
			if _, err := os.Stat(filepath.Join(root, "hold-"+name)); os.IsNotExist(err) {
				break
			}
			select {
			case <-ctx.Done():
				return ports.WorkerResult{}, ctx.Err()
			case <-time.After(25 * time.Millisecond):
			}
		}
		if _, e := os.Stat(filepath.Join(root, "question-"+name)); e == nil {
			return ports.WorkerResult{Status: ports.WorkerNeedsInput, Reported: true, Summary: "Which fixture?", Blocker: "need selection"}, nil
		}
		err := os.WriteFile(filepath.Join(r.Worktree, name+".txt"), []byte(name), 0600)
		return ports.WorkerResult{Status: ports.WorkerCompleted, Reported: true}, err
	})
}

func desktopGraph(t *testing.T, edge, peer *maintenanceFixture, enrollment sqlite.EmbeddedPeer, listener *httptest.Server, req ports.SubmitRequest) {
	t.Helper()
	root := isolated(t)
	t.Cleanup(func() {
		// The final command can commit before the controller child releases
		// its lock and closes the private node and SQLite connection pools.
		for until := time.Now().Add(12 * time.Second); ; {
			actors, e := filepath.Glob(filepath.Join(root, "driver-*"))
			must(t, e)
			if len(actors) == 0 {
				return
			}
			if time.Now().After(until) {
				t.Errorf("private schedulers still active %d", len(actors))
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 110*time.Second)
	defer cancel()
	for _, entry := range []string{"ATO_REPO_ROOT", "ATO_REPO_ALIAS", "ATO_SOURCES_FILE", "ATO_TASK_SOURCES_FILE"} {
		t.Setenv(entry, "")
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
	cert := filepath.Join(root, "ca.pem")
	must(t, os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: listener.Certificate().Raw}), 0600))
	_, err := host.InitializeDesktop(ctx, host.LayoutFromEnv())
	must(t, err)
	svc, err := host.Bootstrap(ctx)
	must(t, err)
	defer svc.Close()
	desktopFixture(t, svc, cert)
	// Enroll during an actual running submission, so the original driver
	// must reopen and reconcile without another request for the task.
	count := func(name string) int {
		matches, e := filepath.Glob(filepath.Join(root, "started-"+name+"-*"))
		must(t, e)
		return len(matches)
	}
	waitFor := func(condition func() bool) {
		t.Helper()
		for !condition() {
			must(t, ctx.Err())
			time.Sleep(50 * time.Millisecond)
		}
	}
	var raw map[string]any
	must(t, json.Unmarshal(req.RawSpec, &raw))
	standalone := map[string]any{"schema_version": 1, "repo": edge.repo.Alias, "base_ref": edge.spec.Base, "worker_contract": raw["children"].([]any)[0].(map[string]any)["worker_contract"]}
	submitHost := func(key ports.RequestKey) ports.SubmissionReceipt {
		t.Helper()
		receipt, e := svc.App.Submit(ctx, auth.LocalCaller(), ports.SubmitRequest{Key: &key, SpecSource: ports.SpecSource{LocalRepoPath: edge.repo.Root, RawSpec: ports.JSONDocument(jsonText(t, standalone))}})
		must(t, e)
		return receipt
	}
	must(t, os.WriteFile(filepath.Join(root, "hold-standalone"), nil, 0600))
	task := submitHost("live-local")
	waitFor(func() bool { return count("standalone") == 1 })
	// A compatible long-running poller competes for the same lease as
	// the private process. Both discover the next policy from the same DB.
	daemon, e := host.Bootstrap(ctx)
	must(t, e)
	desktopFixture(t, daemon, cert)
	loop, stopDaemon := context.WithCancel(ctx)
	exited := make(chan error, 1)
	go func() {
		exited <- daemon.ServeParentScheduler(loop, func(err error) {
			if loop.Err() == nil && !ports.Is(err, ports.ErrBindingChanged) {
				t.Logf("daemon: %v", err)
			}
		})
	}()
	joined := false
	defer func() {
		stopDaemon()
		if !joined {
			<-exited
		}
		must(t, daemon.Close())
	}()
	waitFor(func() bool {
		inv, e := svc.Controller.NodeInventory(ctx)
		must(t, e)
		return inv[0].Current && inv[0].Ready
	})
	replacePeers := func(policy map[ports.NodeID]sqlite.EmbeddedPeer) {
		t.Helper()
		old := svc.Controller.EmbeddedPolicyDigest()
		must(t, svc.ConfigureExecutionNodes(ctx, old, policy))
		requireCode(t, svc.Controller.CheckSession(ctx), ports.ErrBindingChanged)
		must(t, svc.Controller.Close())
		must(t, svc.Controller.Open(ctx))
		if svc.Controller.EmbeddedPolicyDigest() == old {
			t.Fatal("unchanged policy after replacement")
		}
	}
	policy := map[ports.NodeID]sqlite.EmbeddedPeer{"west": enrollment}
	// Keep the live command under an actual old owner as the policy
	// changes. Neither the private process nor the resident poller can
	// release that owner's lease on its behalf.
	var retired *ports.TaskLease
	waitFor(func() bool {
		retired, e = svc.Controller.ClaimTaskByID(ctx, task.Task.ID, "retired-session", time.Minute)
		must(t, e)
		return retired != nil
	})
	inFlight, e := svc.Controller.CommandHistory(ctx, task.Task.ID, ports.InputPage{})
	must(t, e)
	if len(inFlight.Items) != 1 || inFlight.Items[0].State != ports.CommandAcknowledged {
		t.Fatal("missing live command before enrollment")
	}
	replacePeers(policy)
	_, e = svc.Controller.FenceTask(ctx, *retired, nil)
	requireCode(t, e, ports.ErrLeaseLost)
	requireCode(t, svc.Controller.SettleCommand(ctx, ports.ClusterSettlement{Lease: *retired, Command: &inFlight.Items[0]}), ports.ErrLeaseLost)
	digest := svc.Controller.EmbeddedPolicyDigest()
	must(t, svc.ConfigureExecutionNodes(ctx, digest, policy))
	must(t, svc.Controller.CheckSession(ctx))
	// A policy edit at another site also fences the old controller.
	changed := enrollment
	changed.Capacity++
	policy["west"] = changed
	replacePeers(policy)
	policy["west"] = enrollment
	replacePeers(policy)
	status, err := svc.Controller.Health(ctx, ports.Caller{})
	must(t, err)
	if status.Status != "ready" {
		t.Fatal("policy takeover")
	}
	must(t, os.Remove(filepath.Join(root, "hold-standalone")))
	settled := func(id ports.TaskID) bool {
		t.Helper()
		z, e := svc.Controller.ClusterTask(ctx, id)
		must(t, e)
		if z.Status == "blocked" || z.Status == "stopped" || z.Status == "failed" {
			t.Fatalf("takeover %s settled as %s, snapshot %+v", id, z.Status, z.Snapshot)
		}
		return !z.Placement.Reserved && z.Status == "completed" && z.Lease == nil
	}
	waitFor(func() bool { return settled(task.Task.ID) })
	reconciled, e := svc.Controller.CommandHistory(ctx, task.Task.ID, ports.InputPage{})
	must(t, e)
	if len(reconciled.Items) != 1 || reconciled.Items[0].ID != inFlight.Items[0].ID || !bytes.Equal(reconciled.Items[0].Result, inFlight.Items[0].Result) {
		t.Fatal("policy takeover replaced original command or receipt")
	}
	if count("standalone") != 1 {
		t.Fatal("membership change duplicated launch")
	}
	// Admit directly, without spawning a driver. Only the resident
	// process can claim and observe this submission after turnover.
	enrolled, e := svc.OpenLocalController(ctx)
	must(t, e)
	operator := auth.LocalCaller()
	operator.Authority = ports.ClusterAuthority
	request := ports.SubmitRequest{Key: new(ports.RequestKey("daemon-only")), SpecSource: ports.SpecSource{LocalRepoPath: edge.repo.Root, RawSpec: ports.JSONDocument(jsonText(t, standalone))}}
	follow, e := enrolled.Service.SubmitLocal(ctx, operator, request, enrolled.Node)
	must(t, enrolled.Close())
	must(t, e)
	waitFor(func() bool { return settled(follow.Task.ID) })
	if count("standalone") != 2 {
		t.Fatal("daemon takeover launch count")
	}
	// Exercise the host control path after a private task driver has
	// exited. An idle verification is observable only through its journal.
	openCommands := func() cluster.Service {
		t.Helper()
		cp, e := svc.OpenLocalController(ctx)
		must(t, e)
		defer cp.Close()
		return cp.Service
	}
	localUser := auth.LocalCaller()
	localUser.Authority = ports.ClusterAuthority
	noWork := func(id ports.TaskID) bool {
		active, e := svc.Controller.TaskActive(ctx, id)
		must(t, e)
		task, e := svc.Controller.ClusterTask(ctx, id)
		must(t, e)
		return !active && task.Lease == nil
	}
	standalone["worker_contract"] = raw["worker_contract"]
	manual := submitHost("idle-gate")
	waitFor(func() bool { return noWork(manual.Task.ID) })
	// Stop the compatible scheduler at an idle gate. All subsequent
	// controls must wake a private process on their own.
	stopDaemon()
	err = <-exited
	joined = true
	if err != nil && !errors.Is(err, context.Canceled) {
		must(t, err)
	}
	api := openCommands()
	recheck := ports.RecheckRequest{TaskID: task.Task.ID, Key: new(ports.RequestKey("host-recheck"))}
	receipt, e := api.Recheck(ctx, localUser, recheck)
	must(t, e)
	waitFor(func() bool { return noWork(task.Task.ID) })
	replay, e := api.Recheck(ctx, localUser, recheck)
	must(t, e)
	records, e := svc.Controller.CommandHistory(ctx, task.Task.ID, ports.InputPage{})
	must(t, e)
	if !ports.Equal(receipt.Command, replay.Command) || len(records.Items) != 2 || records.Items[1].State != ports.CommandAcknowledged {
		t.Fatalf("recheck %s count %d journal %+v", replay.State, count("standalone"), records.Items)
	}

	acceptance := ports.AcceptRequest{Mutation: ports.Mutation{Key: new(ports.RequestKey("standalone-approve")), Target: ports.TaskTarget{TaskID: manual.Task.ID}}, Note: []byte("offline fixture approved")}
	_, e = api.Accept(ctx, localUser, acceptance)
	must(t, e)
	waitFor(func() bool { return noWork(manual.Task.ID) })
	ledger, e := svc.Controller.CommandHistory(ctx, manual.Task.ID, ports.InputPage{})
	must(t, e)
	if len(ledger.Items) != 2 || ledger.Items[1].State != ports.CommandAcknowledged {
		t.Fatalf("idle approval %+v", ledger)
	}
	// STOP on an idle manual decision and a subsequent resume must both
	// acquire their own private driver. Check the control journal on disk.
	must(t, os.WriteFile(filepath.Join(root, "request-input"), nil, 0600))
	paused := submitHost("idle-stop")
	waitFor(func() bool { return noWork(paused.Task.ID) })
	target := ports.TaskTarget{TaskID: paused.Task.ID}
	_, e = api.Stop(ctx, localUser, ports.Mutation{Key: new(ports.RequestKey("idle-stop-key")), Target: target})
	must(t, e)
	waitFor(func() bool { return noWork(paused.Task.ID) })
	stopped, e := svc.Controller.ClusterTask(ctx, paused.Task.ID)
	must(t, e)
	if stopped.Status != "stopped" {
		t.Fatalf("stop state %s", stopped.Status)
	}
	must(t, os.Remove(filepath.Join(root, "request-input")))
	_, e = api.Resume(ctx, localUser, ports.ResumeRequest{Mutation: ports.Mutation{Key: new(ports.RequestKey("idle-resume-key")), Target: target}})
	must(t, e)
	waitFor(func() bool { return noWork(paused.Task.ID) })
	resumed, e := svc.Controller.ClusterTask(ctx, paused.Task.ID)
	must(t, e)
	if resumed.Status == "stopped" || resumed.Placement.Reserved {
		t.Fatalf("resume %s", resumed.Status)
	}
	answer := func(taskID ports.TaskID) {
		t.Helper()
		questions, e := svc.Local.Questions(ctx, &taskID, nil)
		must(t, e)
		if len(questions) != 1 {
			t.Fatalf("need exactly one open question, got %d", len(questions))
		}
		control, e := api.Answer(ctx, localUser, ports.AnswerRequest{Mutation: ports.Mutation{Key: new(ports.RequestKey("supply-" + string(taskID))), Target: ports.TaskTarget{TaskID: taskID}}, QuestionID: questions[0].ID, Answer: "choose the local fixture"})
		must(t, e)
		waitFor(func() bool {
			stored, e := svc.Local.Question(ctx, questions[0].ID)
			must(t, e)
			if stored.Answer == nil || *stored.Answer != "choose the local fixture" {
				return false
			}
			member, e := svc.Controller.ResolveMember(ctx, taskID)
			must(t, e)
			if member == nil {
				return true
			}
			cmd, e := svc.Controller.ParentCommand(ctx, member.RootID(), *control.Command)
			must(t, e)
			if cmd.State == ports.CommandFailed {
				t.Fatalf("member answer %s", cmd.Result)
			}
			return cmd.State == ports.CommandAcknowledged
		})
	}
	must(t, os.WriteFile(filepath.Join(root, "question-standalone"), nil, 0600))
	asked := submitHost("standalone-answer")
	waitFor(func() bool { return noWork(asked.Task.ID) })
	must(t, os.Remove(filepath.Join(root, "question-standalone")))
	answer(asked.Task.ID)
	waitFor(func() bool { return noWork(asked.Task.ID) })
	server := httptest.NewUnstartedServer(nil)
	proxy, e := svc.EmbeddedProxy(map[string]bool{server.Listener.Addr().String(): true})
	must(t, e)
	defer proxy.Close()
	var current atomic.Pointer[cluster.NodeProxyHandler]
	current.Store(proxy)
	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { current.Load().ServeHTTP(w, r) })
	server.Start()
	defer server.Close()
	remote, err := cluster.NewNodeProxyClient(cluster.NodeProxyClientConfig{Cluster: "local", Node: "west", ControllerURL: server.URL, AllowHTTP: true, Token: fixtureNodeToken + "-peer"})
	must(t, err)
	defer remote.Close()
	obs, e := peer.node.Observation(ctx)
	must(t, e)
	must(t, remote.BindNodeHeartbeat(ctx, obs, []ports.Repository{peer.repo}, enrollment.TokenSHA))
	peer.node.Authority = remote
	rt := peer.node.Runtime.(cluster.LocalNodeRuntime)
	rt.GitAuthority = remote
	peer.node.Runtime = rt
	peer.node.Parent.Runtime = rt
	peer.node.Parent.Authority = remote
	// Pin the ephemeral loopback CA in this client and in every private
	// process. No host trust store or enrolled machine is contacted.
	prior := http.DefaultClient
	http.DefaultClient = listener.Client()
	defer func() { http.DefaultClient = prior }()
	file := filepath.Join(root, "graph.json")
	must(t, os.WriteFile(file, req.RawSpec, 0600))
	req.SpecDirectory = filepath.Dir(file)
	req.RawSpec, err = os.ReadFile(file)
	must(t, err)
	req.Key = new(ports.RequestKey("placed-spec"))
	req.RepoAlias = ""
	req.LocalRepoPath = edge.repo.Root
	appCaller := auth.LocalCaller()
	// Reject delegated check files and host paths before placement.
	for i, bad := range []ports.JSONDocument{
		bytes.Replace(req.RawSpec, []byte(`"max_parallel":1`), []byte(`"max_parallel":1,"check_files":["../local"]`), 1),
		bytes.Replace(req.RawSpec, []byte(`"repo":"demo"`), []byte(`"repo":"../../private"`), 1),
	} {
		invalid := req
		invalid.Key = new(ports.RequestKey(fmt.Sprintf("reject-source-%d", i)))
		invalid.RawSpec = bad
		if _, e = svc.App.Submit(ctx, appCaller, invalid); e == nil {
			t.Fatalf("unsafe source admitted %d", i)
		}
	}
	// A remote-only graph needs no trusted mapping for the submitting host.
	// The local operator still has to hold the peer grant on every site.
	anywhere := req
	anywhere.RawSpec = bytes.ReplaceAll(req.RawSpec, []byte(`"local"`), []byte(`"west"`))
	anywhere.Key = new(ports.RequestKey("remote-only"))
	anywhere.LocalRepoPath = ""
	anywhere.RepoAlias = peer.repo.Alias
	denied := anywhere
	denied.RepoAlias = "another"
	_, e = svc.App.Submit(ctx, auth.LocalCaller(), denied)
	requireCode(t, e, ports.ErrInvalidRepo)
	denied.RawSpec = bytes.Replace(denied.RawSpec, []byte(`"repo":"demo"`), []byte(`"repo":"another"`), 1)
	_, e = svc.App.Submit(ctx, auth.LocalCaller(), denied)
	requireCode(t, e, ports.ErrNotFound)
	remoteGraph, e := svc.App.Submit(ctx, auth.LocalCaller(), anywhere)
	must(t, e)
	appCaller.Authority = ports.ClusterAuthority
	_, e = api.Stop(ctx, appCaller, ports.Mutation{Key: new(ports.RequestKey("stop-remote")), Target: ports.TaskTarget{TaskID: remoteGraph.Task.ID}})
	must(t, e)
	waitFor(func() bool {
		remote, e := svc.Controller.Parent(ctx, remoteGraph.Task.ID)
		must(t, e)
		return remote.Status == "stopped"
	})
	appCaller = auth.LocalCaller()
	must(t, os.WriteFile(filepath.Join(root, "hold-build"), nil, 0600))
	// Observe concurrent attempts to poll the same graph row, while the
	// first private process and an admission replay also contend for it.
	resident, e := host.Bootstrap(ctx)
	must(t, e)
	desktopFixture(t, resident, cert)
	runDaemon, halt := context.WithCancel(ctx)
	closed := make(chan error, 1)
	go func() {
		closed <- resident.ServeParentScheduler(runDaemon, func(e error) {
			if runDaemon.Err() == nil && !ports.Is(e, ports.ErrBindingChanged) {
				t.Logf("graph daemon: %v", e)
			}
		})
	}()
	drained := false
	defer func() {
		halt()
		if !drained {
			<-closed
		}
		must(t, resident.Close())
	}()

	admission, e := svc.App.Submit(ctx, appCaller, req)
	must(t, e)
	duplicate, e := svc.App.Submit(ctx, appCaller, req)
	must(t, e)
	if duplicate.Task.ID != admission.Task.ID {
		t.Fatal("host graph replay changed ID")
	}
	id := admission.Task.ID
	waitFor(func() bool { return count("build") == 1 })
	// Wait past a full compatibility poll interval, with the actual
	// member still inside its executor.
	time.Sleep(2200 * time.Millisecond)
	if count("build") != 1 {
		t.Fatal("daemon or replay dispatched same member twice")
	}
	halt()
	e = <-closed
	drained = true
	if e != nil && !errors.Is(e, context.Canceled) {
		must(t, e)
	}
	// Let an unrelated membership change invalidate every open driver.
	// Reopen only the proxy here. The CLI driver owns its own takeover.
	extra := enrollment
	extra.TokenEnv = "ATO_CLUSTER_TEST_EXTRA"
	extra.TokenSHA = contract.SHA256([]byte(fixtureNodeToken + "-extra"))
	t.Setenv(extra.TokenEnv, fixtureNodeToken+"-extra")
	policy = svc.Controller.EmbeddedPeers()
	policy["spare"] = extra
	var oldGraph ports.TaskLease
	waitFor(func() bool {
		oldGraph, e = svc.Controller.ClaimGraphRepair(ctx, id, "retired-graph", time.Minute)
		if ports.Is(e, ports.ErrBusy) {
			return false
		}
		must(t, e)
		return true
	})
	replacePeers(policy)
	_, e = svc.Controller.RenewParent(ctx, oldGraph, time.Minute)
	requireCode(t, e, ports.ErrLeaseLost)
	// Withdraw the unrelated site while the private driver still
	// owns the running member. The next checkpoint uses the latest policy.
	delete(policy, "spare")
	replacePeers(policy)
	must(t, proxy.Close())
	proxy2, e := svc.EmbeddedProxy(map[string]bool{server.Listener.Addr().String(): true})
	must(t, e)
	defer proxy2.Close()
	current.Store(proxy2)
	obs, e = peer.node.Observation(ctx)
	must(t, e)
	must(t, remote.BindNodeHeartbeat(ctx, obs, []ports.Repository{peer.repo}, enrollment.TokenSHA))
	must(t, os.WriteFile(filepath.Join(root, "question-build"), nil, 0600))
	must(t, os.Remove(filepath.Join(root, "hold-build")))
	read := func(target ports.TaskState) ports.ParentSnapshot {
		t.Helper()
		for {
			p, err := svc.Controller.Parent(ctx, id)
			if err != nil {
				t.Fatalf("read state after %s %v", target, err)
			}
			if p.Status == target {
				return p
			}
			if p.Status == "blocked" && len(p.Children) > 0 && p.Children[0].State == "waiting_input" {
				return p
			}
			if p.Status == "blocked" || p.Status == "stopped" || ctx.Err() != nil {
				t.Fatalf("host graph did not progress %s", p.Document)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	view := read("waiting_input")

	if view.Children[0].State != "waiting_input" {
		t.Fatalf("unsettled member %+v", view.Children[0].State)
	}

	waitIdle := func() {
		t.Helper()
		waitFor(func() bool {
			active, err := svc.Controller.HasWork(ctx, id)
			must(t, err)
			if active {
				return false
			}
			l, err := (platform.Locks{}).TryAcquire(ctx, filepath.Join(filepath.Dir(svc.Controller.Path), string(id)+".scheduler.lock"), true)
			if err != nil {
				return false
			}
			must(t, l.Release())
			return true
		})
	}
	must(t, os.Remove(filepath.Join(root, "question-build")))
	api = openCommands()
	waitIdle()
	answer(view.Children[0].Task.ID)
	// An answer records the operator decision. Actually starting
	// the next member run requires an explicit continuation.
	waitIdle()
	view, e = svc.Controller.Parent(ctx, id)
	must(t, e)

	if view.Children[0].State == "blocked" || view.Children[0].State == "waiting_input" {
		_, e = api.Resume(ctx, localUser, ports.ResumeRequest{Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: view.Children[0].Task.ID}, Key: new(ports.RequestKey("continue-build"))}})
		must(t, e)
	}
	waitFor(func() bool {
		p, e := svc.Controller.Parent(ctx, id)
		must(t, e)
		return p.Children[0].State != "waiting_input" && p.Children[0].State != "blocked"
	})
	view = read("waiting_input")
	gate := view.Final

	if gate.Artifact == nil || gate.RunID == nil || gate.Manifest == nil {
		t.Fatalf("missing decision %s", view.Document)
	}
	originalRun := *gate.RunID
	// A delegated control that turns out to be stale still needs to wake
	// the driver and retain its actual refusal in the command log.
	boundTarget := ports.TaskTarget{TaskID: id, ChildTaskID: &gate.Task.ID}
	waitIdle()
	rejected := func(receipt ports.ControlReceipt, kind ports.CommandKind) {
		t.Helper()
		waitIdle()
		cmd, err := svc.Controller.ParentCommand(ctx, id, *receipt.Command)
		must(t, err)
		if cmd.Kind != kind || cmd.State != ports.CommandFailed || len(cmd.Result) == 0 {
			t.Fatalf("private %s did not settle the refusal: %s %s", kind, cmd.State, cmd.Result)
		}
		p, err := svc.Controller.Parent(ctx, id)
		must(t, err)
		if !ports.Equal(p.Final.RunID, gate.RunID) || p.Final.Artifact == nil || p.Final.Artifact.ProductID != gate.Artifact.ProductID || p.Final.Approval != nil {
			t.Fatalf("invalid %s changed the approval target", kind)
		}
	}
	resolution, e := api.Resolve(ctx, localUser, ports.ResolveRequest{Mutation: ports.Mutation{
		Target: boundTarget, Key: new(ports.RequestKey("host-resolution")),
	}, Commit: edge.spec.Base})
	must(t, e)
	rejected(resolution, ports.CommandResolve)
	verify, e := api.Recheck(ctx, localUser, ports.RecheckRequest{TaskID: id, Key: new(ports.RequestKey("host-final-recheck"))})
	must(t, e)
	waitFor(func() bool {
		cmd, err := svc.Controller.ParentCommand(ctx, id, *verify.Command)
		must(t, err)
		if cmd.State == ports.CommandFailed {
			t.Fatalf("private final recheck: %s", cmd.Result)
		}
		p, err := svc.Controller.Parent(ctx, id)
		must(t, err)
		return cmd.State == ports.CommandAcknowledged && p.Final.RunID != nil && *p.Final.RunID != originalRun
	})
	gate = read("waiting_input").Final
	if gate.Artifact == nil || gate.Manifest == nil || gate.RunID == nil || *gate.RunID == originalRun {
		t.Fatal("final recheck never refreshed gate")
	}
	// A recovery request for the superseded run is stale at the node.
	// Only the current generation may supply the final acceptance.
	waitIdle()
	recovery, e := api.Recover(ctx, localUser, ports.RecoverRequest{
		Mutation:       ports.Mutation{Target: boundTarget, Key: new(ports.RequestKey("host-recovery"))},
		RunID:          originalRun,
		RecoveryToken:  contract.SHA256([]byte("prior recovery")),
		EvidenceSHA256: contract.SHA256([]byte("offline observation")),
	})
	must(t, e)
	rejected(recovery, ports.CommandRecover)
	binding := ports.AcceptanceBinding{ProductID: gate.Artifact.ProductID, RunID: *gate.RunID, Generation: gate.Generation, InputSHA256: gate.Manifest.Digest}
	control, e := svc.OpenLocalController(ctx)
	must(t, e)
	commands := control.Service
	must(t, control.Close())
	appCaller.Authority = ports.ClusterAuthority
	q := ports.AcceptRequest{Mutation: ports.Mutation{Key: new(ports.RequestKey("host-approve")), Target: ports.TaskTarget{TaskID: id, ChildTaskID: &gate.Task.ID}}, Binding: &binding, Note: []byte("offline fixture decision")}
	// Only Accept may restart the settled driver here.
	waitIdle()
	_, e = commands.Accept(ctx, appCaller, q)
	must(t, e)
	finished := read("completed")
	if finished.Final.Approval == nil || *finished.Final.Approval != binding {
		t.Fatal("private scheduler failed to settle approval")
	}
	_, e = commands.Accept(ctx, appCaller, q)
	must(t, e)
	waitFor(func() bool {
		claimed, e := svc.Controller.ClaimGraphRepair(ctx, id, "after-replay", time.Second)
		if ports.Is(e, ports.ErrBusy) {
			return false
		}
		must(t, e)
		must(t, svc.Controller.ReleaseParent(ctx, claimed))
		return true
	})
	if count("build") != 2 {
		t.Fatal("private restart duplicated graph member")
	}
	t.Logf("host file graph %s resumed at approval and settled %s", id, binding.RunID)
}
