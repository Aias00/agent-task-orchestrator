package integrationtests

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	rest "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
)

type dagController interface {
	cluster.ServiceAuthority
	cluster.ParentSchedulerAuthority
	cluster.ParentIndex
}

// The host opts into the isolated PostgreSQL fixture. Both subtests use
// the same proxy protocol, repository grants, graph and decision bindings.
func TestUnifiedDAG(t *testing.T) {
	t.Setenv("ATO_INTEGRATION_GIT", "1")
	t.Run("sqlite", func(t *testing.T) { runUnifiedDAG(t, false, "") })
	t.Run("recovery", testDAGRecovery)
	if os.Getenv("ATO_INTEGRATION_POSTGRES") == "1" {
		t.Run("postgres", func(t *testing.T) { runUnifiedDAG(t, true, "") })
	}
}

func runUnifiedDAG(t *testing.T, shared bool, scenario string) {
	ctx := t.Context()
	edge, peer := newMaintenanceNodeAt(t, "east"), newMaintenanceNodeAt(t, "west")
	b, other := edge.node.Binding, peer.node.Binding
	tokens := map[ports.NodeID]string{b.Node: fixtureNodeToken, other.Node: fixtureNodeToken + "-west"}
	addresses := map[ports.NodeID]string{b.Node: "https://east.invalid", other.Node: "https://west.invalid"}
	repos := map[ports.NodeBinding][]ports.Repository{b: {edge.repo}, other: {peer.repo}}

	git := fixtureGit(t, edge.localFixture)
	git(peer.repo.Root, "fetch", edge.repo.Root, string(edge.spec.Base))
	git(peer.repo.Root, "reset", "--hard", string(edge.spec.Base))
	var authority dagController
	var reset func()
	var ingress func() ports.IngressStore
	var nodeAuthority cluster.NodeAuthorityBackend

	grants, principals := referencePrincipals(b, other, edge.repo.Alias)
	if scenario == "submission" {
		grants["dsh"].Scopes[ports.ScopeControl] = true
	}
	if scenario == "stop-recheck" {
		grants["codex"].Scopes[ports.ScopeMaintain] = true
	}
	configs := map[ports.NodeID]record.ClusterNodeConfig{}
	repoGrants := map[ports.NodeID][]ports.RepoAlias{}
	for id, token := range tokens {
		repoGrants[id] = []ports.RepoAlias{edge.repo.Alias}
		configs[id] = record.ClusterNodeConfig{Capacity: 4, Repositories: repoGrants[id], TokenSHA: contract.SHA256([]byte(token))}
	}
	scopes := []ports.Scope{ports.ScopeRead, ports.ScopeHuman, ports.ScopeControl}
	if grants["codex"].Scopes[ports.ScopeMaintain] {
		scopes = append(scopes, ports.ScopeMaintain)
	}
	policy, err := (contract.Codec{}).CanonicalJSON(ports.JSONDocument(jsonText(t, map[string]any{
		"nodes": configs, "principals": map[string]any{"codex": map[string]any{"grants": repoGrants, "scopes": scopes}},
	})))
	must(t, err)
	if shared {
		pool, dbctx := privatePostgres(t)
		store := initPostgresController(t, dbctx, pool, b.Cluster, configs, ports.JSONDocument(policy))
		// Match bootstrapController before exposing the mutation gateway.
		must(t, store.EnsureLifecycle(dbctx))
		authority = store
		ingress = func() ports.IngressStore { return store }
		reset = pool.Reset
		nodeAuthority = host.WrapPostgresNodeAuthority(store)
	} else {
		local := &sqlite.Controller{Cluster: b.Cluster, Path: filepath.Join(t.TempDir(), "authority.db"), Policy: ports.JSONDocument(policy), Codec: contract.Codec{}}
		_, err := local.Initialize(ctx)
		must(t, err)
		must(t, local.Open(ctx))
		t.Cleanup(func() { must(t, local.Close()) })
		authority = local
		ingress = local.Ingress
		reset = func() { must(t, local.Close()); must(t, local.Open(ctx)) }
		nodeAuthority = local
	}
	backend := httptest.NewUnstartedServer(nil)
	proxy, err := cluster.NewNodeProxyHandler(cluster.NodeProxyHandlerConfig{Backend: nodeAuthority, BudgetGrants: &cluster.Grants{Authority: authority, Principals: grants}, AllowedHosts: map[string]bool{backend.Listener.Addr().String(): true}, NodeTokens: tokens})
	must(t, err)
	backend.Config.Handler = proxy
	backend.Start()
	t.Cleanup(func() { backend.Close(); must(t, proxy.Close()) })
	var launched atomic.Bool
	launches := map[ports.NodeID][]ports.RunPreparation{}
	executors := map[ports.NodeID]localGitParentEnv{}
	nodes := map[ports.NodeID]http.Handler{}
	for _, f := range []*maintenanceFixture{edge, peer} {
		node := f.node.Binding
		now := time.Now().UTC()
		obs := ports.NodeObservation{Binding: node, Capacity: 4, Repositories: []ports.RepoAlias{f.repo.Alias},
			Ready: true, Current: true, ObservedAt: &now, Runtime: &ports.RuntimeInstance{Binding: &node,
				Declaration: ports.RuntimeDeclaration{Policy: ports.ObserverOnly, Handover: ports.RuntimeHandoverVersion}}}
		obs.Capabilities.WorkerDiagnostics = []ports.WorkerDiagnostic{{Provider: ports.ProviderCodex, Protocol: "batch", Declared: true, Selection: "selected", SelectedVersion: "1.2.3", VersionSource: "cli_version"}}
		client, e := cluster.NewNodeProxyClient(cluster.NodeProxyClientConfig{Cluster: b.Cluster, Node: node.Node, ControllerURL: backend.URL, AllowHTTP: true, Token: tokens[node.Node]})
		must(t, e)
		t.Cleanup(func() { must(t, client.Close()) })
		must(t, client.BindNodeHeartbeat(ctx, obs, repos[node], contract.SHA256([]byte(tokens[node.Node]))))
		f.node.Authority = client
		codec := contract.Codec{Exec: platform.Executor{}, ATOHome: filepath.Join(f.root, "ato")}
		f.node.Codec = codec
		h := &host.RuntimeHost{App: f.app, Queries: f.queries, Node: &node}
		worker := workflowFixtureWorker(func(_ context.Context, r ports.WorkerRequest) (ports.WorkerResult, error) {
			name := r.Dispatch.Run.Task.ChildName
			err := os.WriteFile(filepath.Join(r.Worktree, name+".txt"), []byte(name), 0600)
			return ports.WorkerResult{Status: ports.WorkerCompleted, Reported: true}, err
		})
		env := newLocalGitParentEnv(t, f.localFixture, codec,
			map[ports.ProviderKind]ports.WorkerAdapter{ports.ProviderCodex: worker, ports.ProviderClaude: worker},
			historicalChildRuntime{ChildRuntime: &host.RuntimeHost{App: f.app, Queries: f.queries}, store: f.store},
			func(p ports.RunPreparation) { launches[node.Node] = append(launches[node.Node], p) })

		executors[node.Node] = env
		f.app.Worktrees, f.app.Products, f.queries.Git = env.repository, env.repository, env.repository
		launcher := launchFunc{launch: func(_ context.Context, prep ports.RunPreparation) (ports.LaunchReceipt, error) {
			if node == b {
				switch scenario {
				case "before-intent":
					return ports.LaunchReceipt{State: ports.EffectUnknown}, context.Canceled
				case "not-issued", "rejected":
					state := ports.EffectNotIssued
					if scenario == "rejected" {
						state = ports.EffectRejected
					}
					return ports.LaunchReceipt{State: state}, contract.Error(ports.ErrLaunchFailed, &prep.Task.ID)
				}
			}
			launches[node.Node] = append(launches[node.Node], prep)
			if node == b {
				launched.Store(true)
			}
			return ports.LaunchReceipt{State: ports.EffectApplied}, nil
		}}
		local := cluster.LocalNodeRuntime{Store: f.store, Journal: f.node.Journal, Git: env.repository, Host: h, Launcher: launcher, GitAuthority: client}
		f.node.Runtime = local
		f.node.Parent = &cluster.ParentNode{Authority: client, Mirror: env.authority,
			Backend:     parent.LocalBackend{Store: f.store, Git: env.repository, Launcher: launcher, Runtime: h, Live: h.SyncMemberLive},
			Integration: parent.GitIntegration{Git: env.repository}, Bundles: cluster.Bundles{Directory: filepath.Join(f.root, "bundles"), Locks: platform.Locks{}}, Runtime: local}

		if scenario == "successor" {
			ledger := client.ExecutionBudget(node)
			local.Launcher = clusterSuccessorLauncher{launchFunc: launcher, ledger: ledger}
			f.node.Runtime, f.node.Parent.Runtime, f.node.Parent.Backend.Launcher = local, local, local.Launcher
			env.executor.EffectAuthority = ledger
			f.app.NodeStore, f.app.Executor = true, env.executor
			f.app.Preflight = func(context.Context, ports.FrozenSpec) error { return nil }
		} else if node == b && scenario != "" && scenario != "controls" && scenario != "stop-resume" && scenario != "stop-recheck" {
			f.node.Journal = &interruptedMember{Node: f.node.Journal.(*sqlite.Node), stage: scenario}
		}
		f.node.Observation = func(context.Context) (ports.NodeObservation, error) { return obs, nil }
		f.app.Locks = platform.Locks{}
		nodes[node.Node] = cluster.RPCHandler{Node: f.node, ControllerToken: tokens[node.Node],
			AllowedHosts: map[string]bool{string(node.Node) + ".invalid": true}}
	}

	// Lose the first launch reply after the node commits its journal.
	var lost, offline atomic.Bool
	lost.Store(scenario == "successor")
	transport := fixtureNodeTransport(t, nodes, func(node ports.NodeID, op string) error {
		if offline.Load() && node == b.Node {
			return errors.New("synthetic partition")
		}
		return nil
	})
	base := transport.Transport
	transport.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		response, e := base.RoundTrip(r)
		if e == nil && launched.Load() && lost.CompareAndSwap(false, true) {
			response.Body.Close()
			offline.Store(true)
			return nil, errors.New("lost launch response")
		}
		return response, e
	})
	rpc := cluster.RPCClient{Cluster: b.Cluster, Endpoints: map[ports.NodeID]cluster.NodeEndpoint{
		b.Node: {URL: addresses[b.Node], Token: tokens[b.Node]}, other.Node: {URL: addresses[other.Node], Token: tokens[other.Node]},
	}, HTTP: transport}

	service, scheduler, err := cluster.NewController(authority, authority, authority, rpc, grants, "reference-controller", time.Minute, 5*time.Second)
	must(t, err)

	remote := httptest.NewUnstartedServer(nil)
	api := &rest.Service{
		Config:  auth.Config{Principals: principals, AllowedHosts: map[string]bool{remote.Listener.Addr().String(): true}, MaxBodyBytes: 1 << 20},
		Gateway: host.NewClusterGateway(service, ports.InsightPricing{}, ingress()),
		Ops:     catalog.ServerOperations(ports.ClusterAuthority, false),
	}
	remote.Config.Handler = api.NewHandler()
	remote.StartTLS()
	t.Cleanup(remote.Close)
	// The ordinary gateway selects the remote authority using its configured ID.
	registry := &auth.TaskSources{Local: "desk", Clusters: []auth.TaskCluster{{ID: string(b.Cluster), Origin: remote.URL, Token: principals["codex"].Token, Client: remote.Client()}}}
	routed := gateway.WithCLISources(ctx, registry, nil)
	inventory := func(want int) {
		t.Helper()
		result := edge.gw.Call(routed, auth.LocalCaller(), ports.OpNodes, map[string]any{"source": "all"})
		requireReply(t, result, "")
		type nodePage struct {
			Nodes []struct {
				Ref          string         `json:"node_ref"`
				Capacity     int            `json:"capacity"`
				Reservations int            `json:"reservations"`
				Diagnostics  map[string]any `json:"worker_diagnostics"`
				Capabilities map[string]any `json:"capabilities"`
			}
		}
		page := decode[nodePage](t, result.Data)
		total := 0
		if len(page.Nodes) != 2 {
			t.Fatalf("inventory %s", result.Data)
		}
		for _, row := range page.Nodes {
			if !strings.HasPrefix(row.Ref, string(b.Cluster)+":") || row.Capacity != 4 || row.Capabilities == nil || !strings.Contains(jsonText(t, row.Diagnostics), "1.2.3") {
				t.Fatalf("inventory %s", result.Data)
			}
			total += row.Reservations
		}
		if total != want {
			t.Fatalf("reservations %d, want %d: %s", total, want, result.Data)
		}
	}
	inventory(0)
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
			map[string]any{"child_key": "build", "execution_node_id": string(b.Cluster) + ":east", "depends_on": []string{}, "worker_contract": makeContract("build", false)},
			map[string]any{"child_key": "package", "execution_node_id": "west", "depends_on": []string{"build"}, "worker_contract": makeContract("package", false)},
		}}
	key := ports.RequestKey("dag-submit")

	submit := func() ports.TaskID {
		t.Helper()
		result := edge.gw.Call(routed, auth.LocalCaller(), ports.OpSubmit, map[string]any{"source": string(b.Cluster), "repo": string(edge.repo.Alias), "spec": spec, "request_id": string(key)})
		requireReply(t, result, "")
		id := decode[struct {
			ID ports.TaskID `json:"task_id"`
		}](t, result.Data).ID
		if id == "" {
			t.Fatalf("missing workflow ID: %s", result.Data)
		}
		return id
	}
	// A child cannot name another controller even if the alias is valid there.
	spec["final_node_id"] = "unrelated:west"
	rejected := edge.gw.Call(routed, auth.LocalCaller(), ports.OpValidate, map[string]any{"source": string(b.Cluster), "spec": spec, "repo": string(edge.repo.Alias)})
	requireReply(t, rejected, ports.ErrBindingChanged)
	spec["final_node_id"] = string(other.Node)
	if scenario == "submission" {
		checkSubmissionKeys(t, service, authority.(*sqlite.Controller), auth.NetworkCaller(principals["codex"], ports.OriginCLI, ports.ClusterAuthority), auth.NetworkCaller(principals["dsh"], ports.OriginCLI, ports.ClusterAuthority), edge, spec, reset)
		return
	}
	id := submit()
	_, accessErr := service.Auth.Authorize(ctx, ports.AuthorityRequest{Caller: auth.NetworkCaller(principals["outside"], ports.OriginCLI, ports.ClusterAuthority), Operation: ports.OpStatus, Task: &ports.TaskTarget{TaskID: id}})
	if accessErr == nil {
		t.Fatal("caller without both repository grants read the graph")
	}
	snapshot := func() ports.ParentSnapshot {
		p, e := authority.Parent(ctx, id)
		must(t, e)
		return p
	}
	tick := func() ports.ParentSnapshot {
		t.Helper()
		_, e := scheduler.Parents.Tick(ctx)
		if e != nil {
			p := snapshot()
			t.Fatalf("scheduler %s: %v; %s", p.Status, e, p.Document)
		}
		return snapshot()
	}
	if scenario == "successor" {
		checkMemberSuccessorProxy(t, edge, service, auth.NetworkCaller(principals["codex"], ports.OriginCLI, ports.ClusterAuthority), executors[b.Node], tick, func() []ports.RunPreparation { return launches[b.Node] })
		return
	}
	// A sibling scheduler cannot steal an unexpired lease, and a
	// released scheduler cannot write a stale transition.
	lease, e := authority.ClaimParent(ctx, "retired-controller", nil, time.Minute)
	must(t, e)
	if lease == nil || lease.TaskID != id {
		t.Fatal("missing scheduler lease")
	}
	if acquired, e := scheduler.Parents.Tick(ctx); e != nil || acquired {
		t.Fatalf("lease contention: %v %v", acquired, e)
	}
	must(t, authority.ReleaseParent(ctx, *lease))
	prior := snapshot()
	requireCode(t, authority.SaveTransition(ctx, ports.ParentTransition{Before: prior, After: prior, Lease: lease}), ports.ErrLeaseLost)
	if scenario == "" {
		drain := func(mode ports.DrainMode) {
			i := ports.RequestIntent{Caller: auth.NetworkCaller(principals["codex"], ports.OriginCLI, ports.ClusterAuthority), Operation: ports.OpRuntimeDrain, Key: ports.RequestKey(mode), Digest: contract.SHA256([]byte(mode))}
			_, err := authority.CommitClusterDrain(ctx, i, mode)
			must(t, err)
		}
		drain(ports.Drain)
		for range 4 {
			view := tick()
			if view.Children[0].State != "pending" || len(launches[b.Node]) != 0 {
				t.Fatalf("dispatch while draining: %s", view.Document)
			}
			inventory(0)
		}
		reset()
		api.Gateway.Backend.Ingress = ingress()
		drain(ports.Open)
	}
	// RPC failure may either surface immediately or be saved as an
	// uncertain checkpoint. Both paths must reconcile to the same run.
	_, firstErr := scheduler.Parents.Tick(ctx)
	p := snapshot()
	if scenario == "controls" {
		offline.Store(false)
		p = tick()
		checkInterruptedControls(t, service, authority, rpc, edge, p, reset, auth.NetworkCaller(principals["codex"], ports.OriginCLI, ports.ClusterAuthority))
		return
	}
	if scenario == "stop-resume" {
		offline.Store(false)
		p = tick()
		run := edge.claim(t, p.Children[0].Task.ID, *p.Children[0].RunID)
		row, e := edge.store.Task(ctx, p.Children[0].Task.ID)
		must(t, e)
		_, e = edge.store.SettleRun(ctx, ports.RunOutcome{Run: run, ExpectedRevision: row.Revision, State: "blocked"})
		must(t, e)
		p = tick()
		checkRetryStop(t, service, authority, edge, p, p.Children[0], auth.NetworkCaller(principals["codex"], ports.OriginCLI, ports.ClusterAuthority), tick, inventory, func() []ports.RunPreparation { return launches[b.Node] })
		return
	}
	if scenario != "" && scenario != "stop-recheck" {
		offline.Store(false)
		reset()
		scheduler.Parents = cluster.NewParentScheduler(authority, authority, rpc, "reopened-controller", time.Minute, 5*time.Second)
		attempt := reopenMemberJournal(t, edge)
		checkInterruptedLaunch(t, scenario, attempt, authority, edge, p, launches[b.Node], executors[b.Node], tick, inventory)
		return
	}
	if !lost.Load() || len(launches[b.Node]) != 1 || len(launches[other.Node]) != 0 {
		t.Fatalf("invalid first placement (%v): %s", firstErr, p.Document)
	}

	_, retryErr := scheduler.Parents.Tick(ctx)
	if len(launches[other.Node]) != 0 {
		t.Fatalf("dependency crossed a partition: %v", retryErr)
	}
	before := snapshot()
	inventory(1)
	reset()
	api.Gateway.Backend.Ingress = ingress()

	scheduler.Parents = cluster.NewParentScheduler(authority, authority, rpc, "second-controller", time.Minute, 5*time.Second)
	after := snapshot()
	if !bytes.Equal(before.Document, after.Document) {
		t.Fatal("lost running child")
	}
	offline.Store(false)
	if submit() != id {
		t.Fatal("duplicate submission")
	}
	attempts, err := ingress().TaskIngress(ctx, []ports.TaskID{id}, "codex", ports.ClusterAuthority, 0, 10)
	must(t, err)
	if len(attempts) != 2 || attempts[0].Operation != ports.OpSubmit || attempts[1].Operation != ports.OpSubmit ||
		attempts[0].Outcome != "accepted" || attempts[1].Outcome != "accepted" ||
		attempts[0].Duplicate || !attempts[1].Duplicate || attempts[0].ID == attempts[1].ID ||
		attempts[0].LogicalID == "" || attempts[0].LogicalID != attempts[1].LogicalID {
		t.Fatalf("submission and replay receipts after restart: %+v", attempts)
	}
	tick()
	p = snapshot()
	if len(launches[b.Node]) != 1 || p.Children[0].RunID == nil || *p.Children[0].RunID != launches[b.Node][0].RunID {
		t.Fatalf("launch reconciliation: %s", p.Document)
	}
	checkMemberPending(t, edge, 0)
	must(t, executors[b.Node].executor.Execute(ctx, launches[b.Node][0]))
	p = tick()
	if len(launches[other.Node]) != 1 || launches[other.Node][0].Task.ChildName != "package" || p.Children[0].Artifact == nil {
		t.Fatalf("dependency: %s", p.Document)
	}
	must(t, executors[other.Node].executor.Execute(ctx, launches[other.Node][0]))
	p = tick()
	if len(launches[other.Node]) != 2 || launches[other.Node][1].Task.ChildName != parent.Final || p.Children[1].Artifact == nil {
		t.Fatalf("final: %s", p.Document)
	}
	must(t, executors[other.Node].executor.Execute(ctx, launches[other.Node][1]))
	p = tick()
	gate := p.Final
	if gate.State != "awaiting_acceptance" || gate.Artifact == nil || gate.Manifest == nil || gate.RunID == nil {
		t.Fatalf("gate: %s", p.Document)
	}
	if scenario == "stop-recheck" {
		checkRetryStop(t, service, authority, peer, p, gate, auth.NetworkCaller(principals["codex"], ports.OriginCLI, ports.ClusterAuthority), tick, inventory, func() []ports.RunPreparation { return launches[other.Node] })
		return
	}
	for _, name := range []string{"build", "package"} {
		if string(git(peer.repo.Root, "show", string(gate.Artifact.Commit)+":"+name+".txt")) != name {
			t.Fatal("missing integrated output", name)
		}
	}
	// The dispatch journal and the operator's consumer cursor are distinct.
	query := ports.ReceiptsRequest{ParentID: id, Consumer: "release"}
	owner := principals["codex"].Name
	receipts, err := authority.ReadReceipts(ctx, owner, query)
	must(t, err)
	var passed *ports.ParentReceipt
	for _, r := range receipts.Receipts {
		if r.Kind == "passed" && r.ChildID != nil && *r.ChildID == p.Children[0].Task.ID && r.CurrentGeneration && r.CurrentRun {
			passed = &r
			break
		}
	}
	if passed == nil {
		t.Fatalf("missing dependency receipt: %+v", receipts)
	}
	ack := ports.ReceiptAckRequest{ParentID: id, Consumer: query.Consumer, Key: "dag-ack", Cursor: passed.Cursor, ReceiptID: passed.ID}
	position, err := authority.AcknowledgeReceipt(ctx, owner, ack)
	must(t, err)
	if position.Cursor != ack.Cursor {
		t.Fatal("consumer skipped a receipt")
	}
	bound := ports.AcceptanceBinding{ProductID: gate.Artifact.ProductID, RunID: *gate.RunID, Generation: gate.Generation, InputSHA256: gate.Manifest.Digest}
	approve := func() {
		t.Helper()
		result := edge.gw.Call(routed, auth.LocalCaller(), ports.OpAccept, map[string]any{
			"task_id": string(b.Cluster) + ":" + string(id), "child_task_id": string(b.Cluster) + ":" + string(gate.Task.ID),
			"request_id": "dag-approval", "run_id": string(bound.RunID), "generation": int(bound.Generation), "input_sha256": string(bound.InputSHA256),
			"product_id": string(bound.ProductID), "evidence": "verified both fixture products"})
		requireReply(t, result, "")
	}
	approve()
	reset()
	api.Gateway.Backend.Ingress = ingress()

	replayed, err := authority.AcknowledgeReceipt(ctx, owner, ack)
	must(t, err)
	if replayed.Cursor != position.Cursor || replayed.ReceiptID == nil || *replayed.ReceiptID != ack.ReceiptID {
		t.Fatal("lost receipt cursor")
	}
	approve()
	p = tick()
	approve()
	inventory(0)
	if len(launches[b.Node]) != 1 || len(launches[other.Node]) != 2 {
		t.Fatal("a replay dispatched an additional run")
	}
	if p.Status != "completed" || p.Final.Approval == nil || *p.Final.Approval != bound {
		t.Fatalf("approval: %s", p.Document)
	}
	reader := principals["codex"]
	reader.Authority = ports.LocalAuthority
	reader.TaskSources = registry
	status := edge.gw.Call(auth.WithPrincipal(ctx, reader), auth.NetworkCaller(reader, ports.OriginREST, ports.LocalAuthority), ports.OpStatus, map[string]any{"task_id": string(b.Cluster) + ":" + string(id)})
	requireReply(t, status, "")
	if !strings.Contains(string(status.Data), string(gate.Task.ID)) || !strings.Contains(string(status.Data), "completed") {
		t.Fatalf("missing final member on unified status: %s", status.Data)
	}
	history, err := authority.ParentCommandHistory(ctx, id, ports.InputPage{})
	must(t, err)
	if len(history.Items) != 1 || history.Items[0].State != ports.CommandAcknowledged {
		t.Fatalf("approval receipt: %+v", history)
	}
}
