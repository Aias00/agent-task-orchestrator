package integrationtests

import (
	"context"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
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
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

// Supply a real but out-of-date sample only to the advisory reader. The
// controller must reject excess reservations in the checkpoint transaction.
type parallelInventorySample []ports.NodeObservation

func (s parallelInventorySample) NodeInventory(context.Context) ([]ports.NodeObservation, error) {
	return s, nil
}

func testParallelController(t *testing.T, shared bool) {
	ctx := t.Context()
	east, west := newMaintenanceNodeAt(t, "east"), newMaintenanceNodeAt(t, "west")
	git := fixtureGit(t, east.localFixture)
	git(west.repo.Root, "fetch", east.repo.Root, string(east.spec.Base))
	git(west.repo.Root, "reset", "--hard", string(east.spec.Base))
	b, peer := east.node.Binding, west.node.Binding
	grants, principals := referencePrincipals(b, peer, east.repo.Alias)
	configs := map[ports.NodeID]record.ClusterNodeConfig{}
	repos := map[ports.NodeID][]ports.RepoAlias{}
	for id, limit := range map[ports.NodeID]int{"east": 1, "west": 2} {
		repos[id] = []ports.RepoAlias{east.repo.Alias}
		configs[id] = record.ClusterNodeConfig{Capacity: limit, Repositories: repos[id], TokenSHA: contract.SHA256([]byte(fixtureNodeToken))}
	}
	policy, err := (contract.Codec{}).CanonicalJSON(ports.JSONDocument(jsonText(t, map[string]any{
		"nodes": configs, "principals": map[string]any{"codex": map[string]any{"grants": repos, "scopes": []ports.Scope{ports.ScopeRead, ports.ScopeControl}}},
	})))
	must(t, err)
	var store dagController
	var backend cluster.NodeAuthorityBackend
	var reopen func()
	if shared {
		pool, dbctx := privatePostgres(t)
		db := initPostgresController(t, dbctx, pool, b.Cluster, configs, policy)
		must(t, db.EnsureLifecycle(dbctx))
		store, backend, reopen = db, host.WrapPostgresNodeAuthority(db), pool.Reset
	} else {
		db := &sqlite.Controller{Cluster: b.Cluster, Path: filepath.Join(t.TempDir(), "controller.db"), Policy: policy, Codec: contract.Codec{}}
		_, err := db.Initialize(ctx)
		must(t, err)
		must(t, db.Open(ctx))
		t.Cleanup(func() { must(t, db.Close()) })
		store, backend = db, db
		reopen = func() { must(t, db.Close()); must(t, db.Open(ctx)) }
	}

	var dispatched []string
	runs := map[string]ports.RunPreparation{}
	sites := map[ports.NodeID]localGitParentEnv{}
	handlers := map[ports.NodeID]http.Handler{}
	endpoints := map[ports.NodeID]cluster.NodeEndpoint{}
	for _, site := range []*maintenanceFixture{east, west} {
		node := site.node.Binding
		now := time.Now().UTC()
		config := configs[node.Node]
		obs := ports.NodeObservation{Binding: node, Capacity: config.Capacity, Repositories: config.Repositories,
			Ready: true, Current: true, ObservedAt: &now, Runtime: &ports.RuntimeInstance{Binding: &node,
				Declaration: ports.RuntimeDeclaration{Policy: ports.ObserverOnly, Handover: ports.RuntimeHandoverVersion}}}
		must(t, backend.BindNodeHeartbeat(ctx, obs, []ports.Repository{site.repo}, config.TokenSHA))
		site.node.Observation = func(context.Context) (ports.NodeObservation, error) { return obs, nil }
		site.node.Authority = backend
		codec := contract.Codec{Exec: platform.Executor{}, ATOHome: filepath.Join(site.root, "ato")}
		site.node.Codec = codec
		h := &host.RuntimeHost{App: site.app, Queries: site.queries, Node: &node}
		worker := &graphWorker{}
		launcher := launchFunc{launch: func(_ context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
			name := p.Task.ChildName
			dispatched = append(dispatched, string(node.Node)+"/"+name)
			runs[name] = p
			return ports.LaunchReceipt{State: ports.EffectApplied}, nil
		}}
		env := newLocalGitParentEnv(t, site.localFixture, codec,
			map[ports.ProviderKind]ports.WorkerAdapter{ports.ProviderCodex: worker},
			historicalChildRuntime{store: site.store}, func(ports.RunPreparation) {
				t.Fatal("cluster member went through the local scheduler")
			})
		sites[node.Node] = env
		site.app.Worktrees, site.app.Products, site.queries.Git = env.repository, env.repository, env.repository
		site.app.Locks = platform.Locks{}
		local := cluster.LocalNodeRuntime{Store: site.store, Journal: site.node.Journal, Git: env.repository, Host: h, Launcher: launcher, GitAuthority: backend}
		site.node.Runtime = local
		site.node.Parent = &cluster.ParentNode{Authority: backend, Mirror: env.authority, Runtime: local,
			Backend:     parent.LocalBackend{Store: site.store, Git: env.repository, Launcher: launcher, Runtime: h, Live: h.SyncMemberLive},
			Integration: parent.GitIntegration{Git: env.repository}, Bundles: cluster.Bundles{Directory: filepath.Join(site.root, "bundles"), Locks: platform.Locks{}}}
		name := string(node.Node) + ".invalid"
		handlers[node.Node] = cluster.RPCHandler{Node: site.node, ControllerToken: fixtureNodeToken, AllowedHosts: map[string]bool{name: true}}
		endpoints[node.Node] = cluster.NodeEndpoint{URL: "https://" + name, Token: fixtureNodeToken}
	}
	rpc := cluster.RPCClient{Cluster: b.Cluster, Endpoints: endpoints,
		HTTP: fixtureNodeTransport(t, handlers, func(ports.NodeID, string) error { return nil })}
	service, sched, err := cluster.NewController(store, store, store, rpc, grants, "parallel-controller", time.Minute, 10*time.Second)
	must(t, err)
	worker := func(check string) map[string]any {
		return map[string]any{"objective": "verify graph", "scope": "isolated checkout", "authorization": "fixture",
			"acceptance": []map[string]any{{"id": "proof", "kind": "command", "description": "verify product",
				"checks": [][]string{{"/bin/sh", "-c", check}}}}}
	}
	member := func(name, node string, deps ...string) map[string]any {
		return map[string]any{"child_key": name, "depends_on": append([]string{}, deps...), "execution_node_id": node,
			"worker_contract": worker("test -f " + name + ".txt")}
	}
	doc, err := contract.Encode(map[string]any{
		"schema_version": 1, "repo": east.repo.Alias, "base_ref": east.spec.Base, "max_parallel": "auto",
		"integration_node_id": "east", "final_node_id": "west",
		"worker_contract": worker("test -f a.txt && test -f b.txt && test -f c.txt && test -f d.txt && test -f join.txt"),
		"children":        []any{member("a", "east"), member("b", "east"), member("c", "west"), member("d", "west"), member("join", "west", "a", "c")},
	})
	must(t, err)
	caller := auth.NetworkCaller(principals["codex"], ports.OriginCLI, ports.ClusterAuthority)
	key := ports.RequestKey("parallel-cluster")
	source := ports.SpecSource{RepoAlias: east.repo.Alias, RawSpec: doc}
	validate, err := service.Validate(ctx, caller, source)
	must(t, err)
	preview := decode[struct {
		Plan contract.ParallelPlan `json:"parallel_plan"`
	}](t, validate.Preview)
	if preview.Plan.Width != 4 || preview.Plan.CriticalPath != 2 {
		t.Fatalf("cluster plan: %s", validate.Preview)
	}
	submission, err := service.Submit(ctx, caller, ports.SubmitRequest{SpecSource: source, Key: &key})
	must(t, err)
	observe := func(eastSlots, westSlots int, launches string) ports.ParentSnapshot {
		t.Helper()
		_, err := sched.Parents.Tick(ctx)
		must(t, err)
		p, err := store.Parent(ctx, submission.Task.ID)
		must(t, err)
		view, err := store.NodeInventory(ctx)
		must(t, err)
		if len(view) != 2 || !p.Definition.AutoParallel || !slices.Equal(dispatched, strings.Fields(launches)) {
			t.Fatalf("dispatch %v, want %q, parent %s", dispatched, launches, p.Status)
		}
		for _, row := range view {
			id := row.Binding.Node
			want := map[ports.NodeID]int{"east": eastSlots, "west": westSlots}[id]
			if row.Reservations != want || row.Capacity != configs[id].Capacity || row.Reservations > row.Capacity {
				t.Fatalf("%s reservations=%d capacity=%d, want %d: %v", id, row.Reservations, row.Capacity, want, dispatched)
			}
		}
		return p
	}
	finish := func(node ports.NodeID, names ...string) {
		t.Helper()
		for _, name := range names {
			must(t, sites[node].executor.Execute(ctx, runs[name]))
		}
	}
	empty, err := store.NodeInventory(ctx)
	must(t, err)
	const roots = "east/a west/c west/d"
	first := observe(1, 2, roots)
	if teamChild(t, first, "b").State != "pending" || teamChild(t, first, "join").Manifest != nil {
		t.Fatal("saturated site or unverified dependency admitted another member")
	}
	reopen()
	sched.Parents = cluster.NewParentScheduler(store, store, rpc, "next-controller", time.Minute, 10*time.Second)
	// Force an optimistic observation to cross the real transactional slot check.
	sched.Parents.Engine.Resources.Inventory = parallelInventorySample(empty)
	again := observe(1, 2, roots)
	blocked := teamChild(t, again, "b")
	rejection := decode[struct{ Error ports.ErrorCode }](t, blocked.Document)
	if blocked.State != "pending" || blocked.RunID != nil || blocked.Manifest != nil || rejection.Error != ports.ErrNodeCapacity {
		t.Fatalf("capacity rejection changed the durable east reservation: %s", blocked.Document)
	}
	for _, name := range []string{"a", "c", "d"} {
		before, after := teamChild(t, first, name), teamChild(t, again, name)
		if before.RunID == nil || !ports.Equal(before.RunID, after.RunID) || *after.RunID != runs[name].RunID {
			t.Fatalf("reopened scheduler changed %s's run", name)
		}
	}
	sched.Parents.Engine.Resources.Inventory = store
	finish("west", "c", "d")
	observe(1, 0, roots)
	finish("east", "a")
	const branches = roots + " east/b west/join"
	observe(1, 1, branches)
	finish("east", "b")
	finish("west", "join")
	const complete = branches + " west/" + parent.Final
	final := observe(1, 1, complete)
	if !runs[parent.Final].VerificationOnly || final.Final.Manifest == nil || len(final.Final.Manifest.Dependencies) != 5 {
		t.Fatal("final verification did not reserve integration and execution for all five products")
	}
	finish("west", parent.Final)
	if p := observe(0, 0, complete); p.Status != "completed" || p.Final.Artifact == nil {
		t.Fatalf("cluster completion: %s", p.Document)
	}
}
