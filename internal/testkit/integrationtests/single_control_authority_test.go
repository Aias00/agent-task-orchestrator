package integrationtests

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/postgres"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

func TestSingleControlAuthority(t *testing.T) {
	t.Setenv("ATO_INTEGRATION_GIT", "1")
	run := func(t *testing.T, shared bool) {
		singleControlAuthority(t, shared)
		for _, scenario := range []string{
			"queued-stop", "queued-resume", "repeated-stop", "reserved-submit", "unknown-submit", "reserved-resume", "inflight-submit",
			"unknown-launch", "applied-recovery", "reserved-recovery", "lost-reconcile", "before-apply", "draining-node", "draining-resume", "cleanup",
			"lost-stop", "completed", "completion-race", "stale-completion",
			"queued-recovery", "queued-recheck", "queued-second-stop", "unknown-recheck", "unknown-recovery",
			"lost-resume", "lost-recheck", "lost-completion", "lost-observed-completion",
		} {
			t.Run(scenario, func(t *testing.T) { controllerDispatch(t, scenario, shared) })
		}
	}
	t.Run("sqlite", func(t *testing.T) { run(t, false) })
	if os.Getenv("ATO_INTEGRATION_POSTGRES") == "1" {
		t.Run("postgres", func(t *testing.T) { run(t, true) })
	}
}

func singleControlAuthority(t *testing.T, shared bool) {
	ctx := t.Context()
	root := isolated(t)
	git := fixtureGit(t, &localFixture{root: root, ctx: ctx})
	repoRoot := filepath.Join(root, "repo")
	must(t, os.MkdirAll(repoRoot, 0700))
	git(repoRoot, "init", "--object-format=sha1")
	must(t, os.WriteFile(filepath.Join(repoRoot, "verify.sh"), []byte("exit 0\n"), 0600))
	git(repoRoot, "add", "verify.sh")
	git(repoRoot, "-c", "core.hooksPath=/dev/null", "commit", "-m", "base")
	base := ports.GitOID(git(repoRoot, "rev-parse", "HEAD"))
	repo := ports.Repository{Alias: "demo", Root: repoRoot, Key: ports.RepoKey(filepath.Join(repoRoot, ".git"))}
	local := ports.NodeBinding{Cluster: "fixture", Node: "east", Instance: "fixture-east"}
	remote := ports.NodeBinding{Cluster: local.Cluster, Node: "west", Instance: "fixture-west"}
	otherRoot := filepath.Join(root, "peer")
	git(root, "clone", "--local", "--no-hardlinks", repoRoot, otherRoot)
	peerRepo := ports.Repository{Alias: repo.Alias, Root: otherRoot, Key: ports.RepoKey(filepath.Join(otherRoot, ".git"))}
	repositories := map[ports.NodeID]ports.Repository{local.Node: repo, remote.Node: peerRepo}
	tokens := map[ports.NodeID]string{local.Node: fixtureNodeToken, remote.Node: fixtureNodeToken + "-remote"}
	configs := map[ports.NodeID]record.ClusterNodeConfig{}
	granted := map[ports.NodeID][]ports.RepoAlias{}
	for _, b := range []ports.NodeBinding{local, remote} {
		granted[b.Node] = []ports.RepoAlias{repo.Alias}
		configs[b.Node] = record.ClusterNodeConfig{Capacity: 4, Repositories: granted[b.Node], TokenSHA: contract.SHA256([]byte(tokens[b.Node]))}
	}
	policy, err := (contract.Codec{}).CanonicalJSON(ports.JSONDocument(jsonText(t, map[string]any{
		"nodes": configs, "principals": map[string]any{"codex": map[string]any{"grants": granted,
			"managed_repository_nodes": map[ports.NodeID]bool{local.Node: true}, "scopes": []string{"maintain", "control"}}},
	})))
	must(t, err)

	var authority interface {
		ports.ControllerAuthority
		cluster.ParentSchedulerAuthority
		cluster.ParentIndex
		ClaimGraphRepair(context.Context, ports.TaskID, ports.OwnerID, time.Duration) (ports.TaskLease, error)
		BindNodeHeartbeat(context.Context, ports.NodeObservation, []ports.Repository, ports.SHA256) error
	}
	var reopen func()
	if shared {
		pool, dbctx := privatePostgres(t)
		store := initPostgresController(t, dbctx, pool, local.Cluster, configs, policy)
		must(t, store.EnsureLifecycle(dbctx))
		authority = store
		reopen = func() {
			pool.Reset()
			store = &postgres.Store{Pool: pool, Cluster: local.Cluster, Nodes: configs, Policy: policy, PolicySHA: contract.SHA256(policy), Codec: contract.Codec{}}
			must(t, store.EnsureLifecycle(dbctx))
			authority = store
		}
	} else {
		path := filepath.Join(root, "authority.db")
		open := func() *sqlite.Controller {
			return &sqlite.Controller{Cluster: local.Cluster, Path: path, Policy: policy, Codec: contract.Codec{}}
		}
		store := open()
		_, err := store.Initialize(ctx)
		must(t, err)
		must(t, store.Open(ctx))
		t.Cleanup(func() { must(t, store.Close()) })
		authority = store
		reopen = func() {
			must(t, store.Close())
			store = open()
			must(t, store.Open(ctx))
			authority = store
		}
	}

	codec := contract.Codec{Exec: platform.Executor{}, ATOHome: filepath.Join(root, "ato")}
	nodes := map[ports.NodeID]*cluster.Node{}
	for _, node := range []ports.NodeBinding{local, remote} {
		enrolled := repositories[node.Node]
		now := time.Now().UTC()
		obs := ports.NodeObservation{Binding: node, Capacity: 4, Repositories: []ports.RepoAlias{repo.Alias},
			Ready: true, Current: true, ObservedAt: &now, Runtime: &ports.RuntimeInstance{Binding: &node,
				Declaration: ports.RuntimeDeclaration{Policy: ports.ObserverOnly, Handover: ports.RuntimeHandoverVersion}}}
		obs.Capabilities.WorkerDiagnostics = []ports.WorkerDiagnostic{{Provider: ports.ProviderCodex, Protocol: "batch", Declared: true, Selection: "selected", SelectedVersion: "1.2.3", VersionSource: "cli_version"}}

		must(t, authority.BindNodeHeartbeat(ctx, obs, []ports.Repository{enrolled}, configs[node.Node].TokenSHA))
		nodes[node.Node] = &cluster.Node{Binding: node, Codec: codec, Repositories: map[ports.RepoAlias]ports.Repository{repo.Alias: enrolled},
			Observation: func(context.Context) (ports.NodeObservation, error) { return obs, nil }}
	}
	endpoints := map[ports.NodeID]cluster.NodeEndpoint{}
	for id, n := range nodes {
		server := httptest.NewUnstartedServer(nil)
		server.Config.Handler = cluster.RPCHandler{Node: n, ControllerToken: tokens[id],
			AllowedHosts: map[string]bool{server.Listener.Addr().String(): true}}
		server.Start()
		t.Cleanup(server.Close)
		endpoints[id] = cluster.NodeEndpoint{URL: server.URL, Token: tokens[id]}
	}
	rpc := cluster.RPCClient{Cluster: local.Cluster, Endpoints: endpoints}
	grants, principals := referencePrincipals(local, remote, repo.Alias)
	grants["outside"].Scopes[ports.ScopeControl] = true
	controller := func() cluster.Service {
		t.Helper()
		s, _, err := cluster.NewController(authority, authority, authority, rpc, grants, "test-controller", time.Minute, 5*time.Second)
		must(t, err)
		return s
	}
	s := controller()
	caller := auth.NetworkCaller(principals["codex"], ports.OriginCLI, ports.ClusterAuthority)
	makeContract := func(name string, manual bool) map[string]any {
		argv := []string{"/usr/bin/true"}
		check := map[string]any{"id": "fixture", "description": "fixture outcome", "kind": "command", "checks": [][]string{argv}}
		if manual {
			check = map[string]any{"id": "fixture", "kind": "manual", "description": "inspect fixture artifact"}
		}
		return map[string]any{"objective": name, "scope": "temporary worktree", "authorization": "fixture", "acceptance": []map[string]any{check}}
	}

	spec := map[string]any{"schema_version": 1, "repo": repo.Alias, "base_ref": base, "max_parallel": 1,
		"integration_node_id": "west", "final_node_id": "west", "worker_contract": makeContract("integrate", true),
		"children": []any{
			map[string]any{"child_key": "build", "execution_node_id": "east", "depends_on": []string{}, "worker_contract": makeContract("build", false)},
			map[string]any{"child_key": "package", "execution_node_id": "west", "depends_on": []string{"build"}, "worker_contract": makeContract("package", false)},
		}}

	single := ports.JSONDocument(jsonText(t, map[string]any{"schema_version": 1, "repo": repo.Alias, "base_ref": base, "worker_contract": makeContract("worker", true)}))
	localKey, remoteKey := ports.RequestKey("local-request"), ports.RequestKey("remote-request")
	protected := makeContract("worker", false)
	protected["acceptance"].([]map[string]any)[0]["checks"] = [][]string{{"sh", "verify.sh"}}
	localSpec := ports.JSONDocument(jsonText(t, map[string]any{"schema_version": 1, "repo": repo.Alias, "base_ref": base, "worker_contract": protected, "check_files": []string{"verify.sh"}}))
	here := ports.SubmitRequest{Key: &localKey, SpecSource: ports.SpecSource{LocalRepoPath: repoRoot, SpecDirectory: root, RawSpec: localSpec}}
	there := ports.SubmitRequest{Key: &remoteKey, SpecSource: ports.SpecSource{RepoAlias: repo.Alias, Node: &remote.Node, RawSpec: single}}
	submit := func(q ports.SubmitRequest) (ports.SubmissionReceipt, error) {
		if q.LocalRepoPath != "" {
			return s.SubmitLocal(ctx, caller, q, nodes[local.Node])
		}
		return s.Submit(ctx, caller, q)
	}
	_, err = s.Submit(ctx, caller, here)
	requireCode(t, err, ports.ErrUsage)
	unsafeRemote := there
	unsafeRemote.RawSpec = localSpec
	_, err = s.Submit(ctx, caller, unsafeRemote)
	requireCode(t, err, ports.ErrUnsupportedCapability)
	invalid := here
	invalid.LocalRepoPath = root
	_, err = submit(invalid)
	requireCode(t, err, ports.ErrInvalidRepo)
	_, err = s.SubmitLocal(ctx, caller, there, nodes[local.Node])
	requireCode(t, err, ports.ErrUsage)
	mismatched := here
	mismatched.ExpectedNodeInstances = map[ports.NodeID]ports.InstanceID{local.Node: "wrong-instance"}
	_, err = submit(mismatched)
	requireCode(t, err, ports.ErrBindingChanged)
	forbidden := auth.NetworkCaller(principals["outside"], ports.OriginCLI, ports.ClusterAuthority)
	_, err = s.SubmitLocal(ctx, forbidden, here, nodes[local.Node])
	requireCode(t, err, ports.ErrNotFound)
	first, err := submit(here)
	must(t, err)
	other, err := submit(there)
	must(t, err)
	if first.Task.ID == "" || first.Task.ID == other.Task.ID || first.Command == nil || other.Command == nil {
		t.Fatalf("invalid admissions %+v %+v", first, other)
	}
	moved := there
	moved.Key = here.Key
	_, err = submit(moved)
	requireCode(t, err, ports.ErrRequestConflict)
	for _, q := range []ports.SubmitRequest{here, there} {
		q.RawSpec = ports.JSONDocument(strings.Replace(string(q.RawSpec), `"worker"`, `"different"`, 1))
		_, err = submit(q)
		requireCode(t, err, ports.ErrRequestConflict)
	}

	parentKey := ports.RequestKey("parent-request")
	graph := ports.SubmitRequest{Key: &parentKey, SpecSource: ports.SpecSource{RepoAlias: repo.Alias, RawSpec: ports.JSONDocument(jsonText(t, spec))}}
	workflow, err := s.Submit(ctx, caller, graph)
	must(t, err)
	delete(spec, "integration_node_id")
	delete(spec, "final_node_id")
	for _, child := range spec["children"].([]any) {
		delete(child.(map[string]any), "execution_node_id")
	}
	child := spec["children"].([]any)[0].(map[string]any)
	child["worker_contract"] = protected
	child["check_files"] = []string{"verify.sh"}
	localGraph := here
	localGraph.Key = new(ports.RequestKey("local-parent"))
	localGraph.RawSpec = ports.JSONDocument(jsonText(t, spec))
	// Same commit and alias, but a different clone must fail atomically.
	node := nodes[local.Node]
	for _, wrong := range []ports.Repository{peerRepo, {Alias: repo.Alias, Root: repo.Root, Key: peerRepo.Key}} {
		count, err := authority.ParentIDs(ctx, nil, 10)
		must(t, err)
		countMembers := func() int {
			t.Helper()
			var count int
			switch db := authority.(type) {
			case *postgres.Store:
				must(t, db.Pool.QueryRow(ctx, "SELECT count(*) FROM ato_cluster.workflow_tasks").Scan(&count))
			case *sqlite.Controller:
				read, e := sql.Open("sqlite", db.Path)
				must(t, e)
				defer read.Close()
				must(t, read.QueryRowContext(ctx, "SELECT count(*) FROM workflow_tasks").Scan(&count))
			}
			return count
		}
		priorMembers := countMembers()
		node.Repositories[repo.Alias] = wrong
		attempt := localGraph
		attempt.LocalRepoPath = wrong.Root
		_, err = submit(attempt)
		requireCode(t, err, ports.ErrBindingChanged)
		node.Repositories[repo.Alias] = repo
		remaining, err := authority.ParentIDs(ctx, nil, 10)
		must(t, err)
		if !slices.Equal(remaining, count) || countMembers() != priorMembers {
			t.Fatal("rejected workflow or member retained")
		}
	}
	parent, err := submit(localGraph)
	must(t, err)
	for _, original := range []ports.SubmitRequest{localGraph, graph} {
		original.RawSpec = ports.JSONDocument(strings.Replace(string(original.RawSpec), `"max_parallel":1`, `"max_parallel":2`, 1))
		_, err = submit(original)
		requireCode(t, err, ports.ErrRequestConflict)
	}
	cross := graph
	cross.Key = here.Key
	_, err = s.Submit(ctx, caller, cross)
	requireCode(t, err, ports.ErrRequestConflict)
	cross = there
	cross.Key = graph.Key
	_, err = submit(cross)
	requireCode(t, err, ports.ErrRequestConflict)

	// Freeze the final manifest independently of the child manifests.
	spec["worker_contract"] = protected
	spec["check_files"] = []string{"verify.sh"}
	both := localGraph
	both.Key = pointer(ports.RequestKey("both-protected"))
	both.RawSpec = ports.JSONDocument(jsonText(t, spec))
	delete(child, "check_files")
	child["worker_contract"] = makeContract("build", false)
	finalOnly := localGraph
	finalOnly.Key = pointer(ports.RequestKey("final-protected"))
	finalOnly.RawSpec = ports.JSONDocument(jsonText(t, spec))
	remoteGraph := graph
	remoteGraph.Key = pointer(ports.RequestKey("remote-protected"))
	var delegated map[string]any
	must(t, json.Unmarshal(graph.RawSpec, &delegated))
	delegated["worker_contract"] = protected
	delegated["check_files"] = []string{"verify.sh"}
	remoteGraph.RawSpec = ports.JSONDocument(jsonText(t, delegated))
	_, err = submit(remoteGraph)
	requireCode(t, err, ports.ErrInvalidSpec)
	type graphReceipt struct {
		request ports.SubmitRequest
		row     ports.ParentSnapshot
	}
	standalone, err := authority.ClusterTask(ctx, first.Task.ID)
	must(t, err)
	var frozen []graphReceipt
	for _, q := range []ports.SubmitRequest{finalOnly, both} {
		r, err := submit(q)
		must(t, err)
		p, err := authority.Parent(ctx, r.Task.ID)
		must(t, err)
		if p.Definition.Spec.CheckFiles == nil || !reflect.DeepEqual(p.Definition.Spec.CheckFiles, standalone.Spec.CheckFiles) ||
			(p.Definition.Children[0].Spec.CheckFiles != nil) != (q.Key == both.Key) {
			t.Fatal("incorrect check file placement")
		}
		frozen = append(frozen, graphReceipt{q, p})
	}
	var changed map[string]any
	must(t, json.Unmarshal(frozen[0].row.Definition.Document, &changed))
	changed["bindings"].(map[string]any)[string(local.Node)].(map[string]any)["root"] = peerRepo.Root
	invalidDef := frozen[0].row.Definition
	invalidDef.Document = ports.JSONDocument(jsonText(t, changed))
	invalidDef.Digest = ""
	_, err = authority.CreateParent(ctx, ports.ParentAdmission{Definition: invalidDef, Origin: ports.SubmissionOrigin{Kind: string(caller.Origin)}, Request: ports.RequestIntent{Caller: caller, Operation: ports.OpSubmit, Key: "foreign-manifest", Digest: contract.SHA256(invalidDef.Document)}})
	requireCode(t, err, ports.ErrBindingChanged)
	for _, q := range []ports.SubmitRequest{here, localGraph} {
		for _, wrong := range []ports.NodeBinding{{Cluster: local.Cluster, Node: local.Node, Instance: "replacement"}, {Cluster: "elsewhere", Node: local.Node, Instance: local.Instance}} {
			impostor := &cluster.Node{Binding: wrong, Repositories: node.Repositories, Codec: codec}
			q.ExpectedNodeInstances = map[ports.NodeID]ports.InstanceID{local.Node: wrong.Instance}
			_, err := s.SubmitLocal(ctx, caller, q, impostor)
			requireCode(t, err, ports.ErrBindingChanged)
		}
		q.ExpectedNodeInstances = map[ports.NodeID]ports.InstanceID{local.Node: "replacement"}
		_, err := submit(q)
		requireCode(t, err, ports.ErrBindingChanged)
	}
	stop := ports.Mutation{Target: ports.TaskTarget{TaskID: parent.Task.ID}, Key: new(ports.RequestKey("stop-workflow"))}
	stopped, err := s.Stop(ctx, caller, stop)
	must(t, err)
	// Lose the scheduler after the dispatch intent is committed.
	lease := func(owner ports.OwnerID) ports.TaskLease {
		t.Helper()
		l, err := authority.ClaimTask(ctx, owner, time.Minute)
		must(t, err)
		if l == nil {
			t.Fatal("missing lease")
		}
		return *l
	}
	old := lease("first-owner")
	cmd, err := authority.PendingCommand(ctx, old.TaskID)
	must(t, err)
	if cmd == nil || cmd.State != ports.CommandPending || cmd.Kind != ports.CommandSubmit {
		t.Fatal("no submit command")
	}
	cmd.State = ports.CommandUnknown
	must(t, authority.SettleCommand(ctx, ports.ClusterSettlement{Lease: old, Command: cmd}))
	must(t, authority.ReleaseLease(ctx, old))
	reopen()
	s = controller()
	current := lease("second-owner")
	if current.TaskID != old.TaskID {
		// Hold the other runnable task while reclaiming this one.
		held := current
		current = lease("second-owner")
		must(t, authority.ReleaseLease(ctx, held))
	}
	if current.TaskID != old.TaskID || current.Epoch <= old.Epoch {
		t.Fatal("invalid reclaim")
	}
	pending, err := authority.PendingCommand(ctx, old.TaskID)
	must(t, err)
	if pending == nil || pending.ID != cmd.ID || pending.State != ports.CommandUnknown {
		t.Fatal("lost dispatch intent")
	}
	cmd.State = ports.CommandAcknowledged
	cmd.Result = ports.JSONDocument(`{"receipt":"first"}`)
	snapshot := ports.StatusView{Task: ports.TaskSummary{Task: ports.TaskBinding{ID: old.TaskID}},
		Document: ports.JSONDocument(`{"status":"blocked","execution":{"state":"idle","verified":true}}`)}
	w := ports.ClusterSettlement{Lease: old, Command: cmd, Snapshot: &snapshot}
	requireCode(t, authority.SettleCommand(ctx, w), ports.ErrLeaseLost)
	w.Lease = current
	must(t, authority.SettleCommand(ctx, w))
	// A command-only replay used to erase the observed status. An old
	// attached observation must also leave the stored evidence intact.
	must(t, authority.SettleCommand(ctx, ports.ClusterSettlement{Lease: current, Command: cmd}))
	stale := snapshot
	stale.Document = ports.JSONDocument(`{"status":"queued"}`)
	must(t, authority.SettleCommand(ctx, ports.ClusterSettlement{Lease: current, Command: cmd, Snapshot: &stale}))
	forged := *cmd
	forged.Principal = "outside"
	requireCode(t, authority.SettleCommand(ctx, ports.ClusterSettlement{Lease: current, Command: &forged}), ports.ErrBindingChanged)
	bad := *cmd
	bad.Digest = contract.SHA256([]byte("different operation"))
	requireCode(t, authority.SettleCommand(ctx, ports.ClusterSettlement{Lease: current, Command: &bad}), ports.ErrBindingChanged)
	cmd.Result = ports.JSONDocument(`{"receipt":"changed"}`)
	requireCode(t, authority.SettleCommand(ctx, w), ports.ErrRequestConflict)
	must(t, authority.ReleaseLease(ctx, current))
	reopen()
	s = controller()
	// Retries must use the durable receipt and frozen contract even after
	// the validation endpoint disappears and the local checkout moves.
	delete(endpoints, remote.Node)
	delete(endpoints, local.Node)
	nodes[local.Node].Codec = nil
	git(repoRoot, "-c", "core.hooksPath=/dev/null", "commit", "--allow-empty", "-m", "move HEAD")

	for _, site := range []struct {
		q       ports.SubmitRequest
		receipt ports.SubmissionReceipt
		binding ports.NodeBinding
	}{{here, first, local}, {there, other, remote}} {
		retry, err := submit(site.q)
		must(t, err)
		id := site.receipt.Task.ID
		if retry.Task.ID != id || retry.Command == nil || *retry.Command != *site.receipt.Command {
			t.Fatalf("changed identity on retry: %+v", retry)
		}
		row, err := authority.ClusterTask(ctx, id)
		must(t, err)
		if (row.Spec.CheckFiles != nil) != (id == first.Task.ID) {
			t.Fatalf("lost check file binding for %s", id)
		}
		if row.Task.Owner != caller.Principal || row.Placement.Node != site.binding || row.Spec.Repo != repositories[site.binding.Node] ||
			row.Spec.Base != base || row.Spec.Digest == "" {
			t.Fatalf("lost placement or frozen contract %+v", row.Task)
		}
		history, err := authority.CommandHistory(ctx, id, ports.InputPage{})
		must(t, err)
		if len(history.Items) != 1 || history.Items[0].ID != *retry.Command || history.Items[0].Principal != caller.Principal {
			t.Fatalf("command history %+v", history)
		}
		if id == first.Task.ID && row.Placement.Node != local {
			t.Fatal("local placement changed on retry")
		}
		if id == old.TaskID && (row.Status != "blocked" || row.Snapshot == nil ||
			!strings.Contains(string(row.Snapshot.Document), "blocked") || history.Items[0].State != ports.CommandAcknowledged ||
			!strings.Contains(string(history.Items[0].Result), "first")) {
			t.Fatalf("changed evidence: %s %+v", row.Status, history)
		}
	}
	stopRetry, err := s.Stop(ctx, caller, stop)
	must(t, err)
	controls, err := authority.ParentCommandHistory(ctx, parent.Task.ID, ports.InputPage{})
	must(t, err)
	if len(controls.Items) != 1 || stopped.Command == nil || stopRetry.Command == nil ||
		controls.Items[0].ID != *stopped.Command || *stopped.Command != *stopRetry.Command || controls.Items[0].Kind != ports.CommandStop {
		t.Fatalf("workflow control replay %+v", controls)
	}
	tasks, err := authority.ClusterTasks(ctx, ports.ListRequest{})
	must(t, err)
	parents, err := authority.ParentIDs(ctx, nil, 10)
	must(t, err)
	if len(tasks) != 2 || len(parents) != 4 {
		t.Fatalf("tasks %d parents %v", len(tasks), parents)
	}
	for _, original := range frozen {
		retry, err := submit(original.request)
		must(t, err)
		p, err := authority.Parent(ctx, original.row.Task.ID)
		must(t, err)
		lease, err := authority.ClaimGraphRepair(ctx, p.Task.ID, "binding-reader", time.Minute)
		must(t, err)
		fence := ports.ParentFence{ParentID: p.Task.ID, ChildName: record.Final, Owner: lease.Owner, Fence: lease.Epoch, ControlEpoch: p.Epoch, Generation: p.Final.Generation}
		_, err = authority.FenceParent(ctx, fence, local)
		must(t, err)
		must(t, authority.ReleaseParent(ctx, lease))
		if retry.Task.ID != p.Task.ID || retry.Final == nil || p.Definition.Digest == "" || p.Definition.Digest != original.row.Definition.Digest ||
			!reflect.DeepEqual(p.Definition.Spec.CheckFiles, original.row.Definition.Spec.CheckFiles) {
			t.Fatal("lost final manifest or graph identity")
		}
		if len(p.Definition.Children) != len(original.row.Definition.Children) {
			t.Fatal("lost graph children")
		}
		for i, c := range p.Definition.Children {
			if !reflect.DeepEqual(c.Spec.CheckFiles, original.row.Definition.Children[i].Spec.CheckFiles) {
				t.Fatal("changed child manifest")
			}
		}
		b, err := authority.ResolveMember(ctx, retry.Final.ID)
		must(t, err)
		if b == nil || b.RootID() != p.Task.ID {
			t.Fatal("lost final membership")
		}
	}
	for _, graphCase := range []struct {
		q       ports.SubmitRequest
		receipt ports.SubmissionReceipt
		last    ports.NodeID
	}{{localGraph, parent, local.Node}, {graph, workflow, remote.Node}} {
		retry, err := submit(graphCase.q)
		must(t, err)
		id := graphCase.receipt.Task.ID
		if retry.Task.ID != id || !slices.Contains(parents, id) || len(retry.Children) != 2 || retry.Final == nil {
			t.Fatalf("workflow replay %+v", retry)
		}
		p, err := authority.Parent(ctx, id)
		must(t, err)
		if len(p.Definition.Children) != 2 || (p.Definition.Children[0].Spec.CheckFiles != nil) != (id == parent.Task.ID) {
			t.Fatal("lost child contract")
		}
		if p.Task.Owner != caller.Principal || !record.Equal(p.Definition.Children[0].Execution, &local.Node) ||
			!record.Equal(p.Definition.Children[1].Execution, &graphCase.last) || !record.Equal(p.Definition.FinalExecution, &graphCase.last) {
			t.Fatal("wrong workflow placement")
		}
		for _, member := range append(retry.Children, *retry.Final) {
			b, err := authority.ResolveMember(ctx, member.ID)
			must(t, err)
			if b == nil || b.RootID() != id || b.ChildName != member.ChildName || b.Owner != caller.Principal {
				t.Fatalf("broken membership %+v", b)
			}
		}
	}
	if db, ok := authority.(*postgres.Store); ok {
		// Register the extra owner and remote metadata via the real provisioning
		// transaction. All checkout operations use the isolated clone.
		remoteURL := "https://example.invalid/team/fixture.git"
		alias := contract.ManagedRepoAlias(caller.Principal, remoteURL)
		rootDir := filepath.Join(root, string(alias))
		git(root, "clone", "--local", "--no-hardlinks", repoRoot, rootDir)
		managed := ports.Repository{Alias: alias, Root: rootDir, Key: ports.RepoKey(filepath.Join(rootDir, ".git"))}
		request := ports.RequestIntent{Caller: caller, Operation: ports.OpRepositoryProvision, Key: "managed-fixture", Digest: contract.SHA256([]byte(remoteURL))}
		_, err := db.ProvisionRepository(ctx, request, local, ports.ManagedRepository{Owner: caller.Principal, Alias: alias, Remote: remoteURL}, func(context.Context) (ports.Repository, error) { return managed, nil })
		must(t, err)
		nodes[local.Node].Codec = codec
		nodes[local.Node].Repositories[alias] = managed
		grant := grants[caller.Principal]
		grant.ManagedNodes = map[ports.NodeID]bool{local.Node: true}
		grants[caller.Principal] = grant
		spec["repo"] = alias
		managedRequest := finalOnly
		managedRequest.Key = pointer(ports.RequestKey("managed-graph"))
		managedRequest.LocalRepoPath = rootDir
		managedRequest.RawSpec = ports.JSONDocument(jsonText(t, spec))
		receipt, err := submit(managedRequest)
		must(t, err)
		managedGraph, err := db.Parent(ctx, receipt.Task.ID)
		must(t, err)
		reopen()
		db = authority.(*postgres.Store)
		lease, err := db.ClaimGraphRepair(ctx, managedGraph.Task.ID, "managed-reader", time.Minute)
		must(t, err)
		_, err = db.FenceParent(ctx, ports.ParentFence{ParentID: managedGraph.Task.ID, ChildName: record.Final, Owner: lease.Owner, Fence: lease.Epoch, ControlEpoch: managedGraph.Epoch, Generation: managedGraph.Final.Generation}, local)
		must(t, err)
		must(t, db.ReleaseParent(ctx, lease))
		// Simulate withdrawal between normalization and admission inside
		// the private fixture database. Keep the store and policy pinned.
		var currentPolicy string
		err = db.Pool.QueryRow(ctx, `UPDATE ato_cluster.meta SET policy=policy #- '{principals,codex,managed_repository_nodes}' WHERE singleton RETURNING policy::text`).Scan(&currentPolicy)
		must(t, err)
		if strings.Contains(currentPolicy, "managed_repository_nodes") {
			t.Fatal("managed grant retained")
		}
		admission := ports.ParentAdmission{Definition: managedGraph.Definition, Origin: ports.SubmissionOrigin{Kind: string(caller.Origin)}, Request: ports.RequestIntent{Caller: caller, Operation: ports.OpSubmit, Key: "managed-withdrawn", Digest: managedGraph.Definition.Digest}}
		_, err = db.CreateParent(ctx, admission)
		requireCode(t, err, ports.ErrForbidden)
		prior, err := db.FindParentRequest(ctx, admission.Request)
		must(t, err)
		if prior != nil {
			t.Fatal("unauthorized graph persisted")
		}
	}
}
