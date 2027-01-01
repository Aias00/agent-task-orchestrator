package integrationtests

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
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
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func TestUnifiedStorage(t *testing.T) {
	// Enable the isolated repository fixture even in the default integration
	// run. The fixture invokes Git locally and never contacts a remote.
	t.Setenv("ATO_INTEGRATION_GIT", "1")
	t.Run("loopback", func(t *testing.T) { testClusterHostCheckPlacementWithProbe(t, "sqlite", nil) })
	for _, mode := range []string{"sqlite-input", "sqlite-stop"} {
		t.Run(mode, func(t *testing.T) { testClusterHostCheckPlacementWithProbe(t, mode, nil) })
	}
	for _, scenario := range []string{
		"before-apply", "stop-before-apply", "reserved-submit", "unknown-submit", "draining", "draining-node", "queued-stop", "lost-stop", "reserved-stop", "lost-reconcile", "reserved-resume", "repeated-stop", "draining-resume", "queued-resume", "inflight-submit", "inflight-resume", "rejected-launch", "unknown-launch", "prepared-submit", "drain-race", "draining-recheck", "recovered-stop", "applied-recovery", "reserved-recovery", "stale-recovery", "cleanup", "completed", "completion-race", "stale-completion",
		"node-drain-submit", "node-drain-resume", "node-drain-recheck", "prepared-recheck"} {
		t.Run(scenario, func(t *testing.T) { sqliteDispatch(t, scenario) })
	}
	sqliteDispatch(t, "ordinary")
}

func sqliteDispatch(t *testing.T, scenario string) {
	controllerDispatch(t, scenario, false)
}

func controllerDispatch(t *testing.T, scenario string, shared bool) {
	f := newMaintenanceNode(t)
	ctx, b := f.ctx, f.node.Binding
	f.app.Locks = platform.Locks{}
	f.node.Codec = contract.Codec{Exec: platform.Executor{}}
	grants, people := referencePrincipals(b, ports.NodeBinding{Node: "other"}, f.repo.Alias)
	grants["codex"].Scopes[ports.ScopeMaintain] = true
	caller := func(name ports.PrincipalID) ports.Caller {
		return auth.NetworkCaller(people[name], ports.OriginCLI, ports.ClusterAuthority)
	}
	nodes := map[ports.NodeID]record.ClusterNodeConfig{
		b.Node: {Capacity: 1, Repositories: []ports.RepoAlias{f.repo.Alias}, TokenSHA: contract.SHA256([]byte(fixtureNodeToken))},
	}
	policy, err := (contract.Codec{}).CanonicalJSON(ports.JSONDocument(jsonText(t, map[string]any{
		"nodes": nodes,
		"principals": map[string]any{"codex": map[string]any{
			"scopes": []ports.Scope{ports.ScopeRead, ports.ScopeHuman, ports.ScopeControl, ports.ScopeMaintain},
			"grants": map[ports.NodeID][]ports.RepoAlias{b.Node: {f.repo.Alias}},
		}},
	})))
	must(t, err)
	path := filepath.Join(t.TempDir(), "control.db")
	config := func() *sqlite.Controller {
		return &sqlite.Controller{Cluster: b.Cluster, Path: path, Codec: contract.Codec{}, Policy: policy}
	}
	var store interface {
		ports.ControllerAuthority
		cluster.ParentIndex
		cluster.HeartbeatAuthority
	}
	var nodeAuthority cluster.NodeAuthorityBackend
	var reopen, closeStore func()
	localDB := config()
	localDB.Path = f.path
	_, err = localDB.Initialize(ctx)
	requireCode(t, err, ports.ErrClusterSchemaMismatch)
	if shared {
		pool, dbctx := privatePostgres(t)
		db := initPostgresController(t, dbctx, pool, b.Cluster, nodes, policy)
		reopen = func() {
			db = &postgres.Store{Pool: pool, Cluster: b.Cluster, Nodes: nodes, Codec: contract.Codec{}, Policy: policy, PolicySHA: contract.SHA256(policy)}
			must(t, db.EnsureLifecycle(ctx))
			store, nodeAuthority = db, host.WrapPostgresNodeAuthority(db)
		}
		closeStore = pool.Reset
	} else {
		db := config()
		_, err = db.Initialize(ctx)
		must(t, err)
		reopen = func() {
			db = config()
			must(t, db.Open(ctx))
			store, nodeAuthority = db, db
		}
		closeStore = func() { must(t, db.Close()) }
	}
	// The controller sees only the node RPC endpoint. The reverse direction
	// has its own authenticated HTTP listener and transaction fence sessions.
	var drop, offline, loseReconcile, beforeApply atomic.Bool
	node := httptest.NewUnstartedServer(nil)
	handler := cluster.RPCHandler{Node: f.node, ControllerToken: fixtureNodeToken, AllowedHosts: map[string]bool{node.Listener.Addr().String(): true}}
	node.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if offline.Load() {
			panic(http.ErrAbortHandler)
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			panic(http.ErrAbortHandler)
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
		var call struct{ Operation string }
		if json.Unmarshal(raw, &call) != nil {
			panic(http.ErrAbortHandler)
		}
		if call.Operation == "apply" && beforeApply.CompareAndSwap(true, false) {
			panic(http.ErrAbortHandler)
		}
		if call.Operation == "apply" && drop.CompareAndSwap(true, false) {
			handler.ServeHTTP(httptest.NewRecorder(), r)
			panic(http.ErrAbortHandler)
		}
		if call.Operation == "reconcile" && loseReconcile.CompareAndSwap(true, false) {
			handler.ServeHTTP(httptest.NewRecorder(), r)
			panic(http.ErrAbortHandler)
		}
		handler.ServeHTTP(w, r)
	})
	node.Start()
	defer node.Close()
	rpc := cluster.RPCClient{Cluster: b.Cluster, Endpoints: map[ports.NodeID]cluster.NodeEndpoint{b.Node: {URL: node.URL, Token: fixtureNodeToken}}, HTTP: node.Client()}
	var svc cluster.Service
	var scheduler cluster.Scheduler
	initialBind := true
	start := func() func() {
		t.Helper()
		reopen()
		backend := httptest.NewUnstartedServer(nil)
		proxy, e := cluster.NewNodeProxyHandler(cluster.NodeProxyHandlerConfig{Backend: nodeAuthority, AllowedHosts: map[string]bool{backend.Listener.Addr().String(): true}, NodeTokens: map[ports.NodeID]string{b.Node: fixtureNodeToken}})
		must(t, e)
		backend.Config.Handler = proxy
		backend.Start()
		proxyClient, e := cluster.NewNodeProxyClient(cluster.NodeProxyClientConfig{Cluster: b.Cluster, Node: b.Node, ControllerURL: backend.URL, Token: fixtureNodeToken, AllowHTTP: true})
		must(t, e)
		f.node.Authority = proxyClient
		now := time.Now().UTC()
		o := ports.NodeObservation{Binding: b, Capacity: 1, Repositories: []ports.RepoAlias{f.repo.Alias}, Ready: true, Current: true, ObservedAt: &now, Runtime: &ports.RuntimeInstance{Binding: &b, Declaration: ports.RuntimeDeclaration{Policy: ports.ObserverOnly, Handover: ports.RuntimeHandoverVersion}}}
		f.node.Observation = func(context.Context) (ports.NodeObservation, error) { return o, nil }
		if scenario == "ordinary" && initialBind {
			initialBind = false
			past := now.Add(-5 * time.Minute)
			skew := o
			skew.ObservedAt = &past
			must(t, proxyClient.BindNodeHeartbeat(ctx, skew, []ports.Repository{f.repo}, contract.SHA256([]byte(fixtureNodeToken))))
			known, e := store.NodeInventory(ctx)
			must(t, e)
			if known[0].Binding != b || known[0].Current {
				t.Fatal("stale bind became eligible or lost identity")
			}
			must(t, proxyClient.RecordNodeHeartbeat(ctx, o))
		} else {
			must(t, proxyClient.BindNodeHeartbeat(ctx, o, []ports.Repository{f.repo}, contract.SHA256([]byte(fixtureNodeToken))))
		}
		wrong := o
		wrong.Binding.Instance = "different"
		requireCode(t, store.RecordNodeHeartbeat(ctx, wrong), ports.ErrBindingChanged)
		requireCode(t, store.BindNodeHeartbeat(ctx, o, []ports.Repository{f.repo}, contract.SHA256([]byte("wrong"))), ports.ErrForbidden)
		svc, scheduler, e = cluster.NewController(store, nil, store, rpc, grants, "controller", time.Minute, 5*time.Second)
		must(t, e)
		return func() {
			must(t, proxyClient.Close())
			backend.Close()
			must(t, proxy.Close())
			closeStore()
		}
	}
	closeController := start()
	defer func() { closeController() }()
	key := ports.RequestKey("storage-submit")
	raw := json.RawMessage(jsonText(t, map[string]any{
		"schema_version": 1, "repo": f.repo.Alias, "base_ref": f.spec.Base,
		"worker_contract": map[string]any{"objective": "Fixture", "scope": "temporary fixture", "authorization": "synthetic",
			"agent": map[string]any{"kind": "dsh"}, "sandbox": "workspace-write", "acceptance": []any{
				map[string]any{"id": "inspect", "kind": "manual", "description": "Inspect synthetic evidence", "checks": nil},
			}},
	}))
	req := ports.SubmitRequest{SpecSource: ports.SpecSource{RepoAlias: f.repo.Alias, RawSpec: raw, Node: &b.Node}, Key: &key}
	_, err = svc.Submit(ctx, caller("reader"), req)
	requireCode(t, err, ports.ErrForbidden)
	local := req
	local.Node = nil
	_, err = svc.Submit(ctx, caller("codex"), local)
	requireCode(t, err, ports.ErrUsage)
	f.spec, err = f.node.Codec.NormalizeTask(ctx, ports.SpecNormalization{Source: req.SpecSource, Repository: f.repo})
	must(t, err)
	receipt, err := svc.Submit(ctx, caller("codex"), req)
	must(t, err)
	id := receipt.Task.ID
	if id == "" || receipt.Command == nil || receipt.Task.Node == nil || *receipt.Task.Node != b {
		t.Fatalf("bad placement %+v", receipt)
	}
	target := ports.TaskTarget{TaskID: id}
	_, err = svc.Status(ctx, caller("outside"), ports.StatusRequest{Target: target})
	requireCode(t, err, ports.ErrNotFound)
	replay := func() {
		t.Helper()
		r, e := svc.Submit(ctx, caller("codex"), req)
		must(t, e)
		if r.Task.ID != id || r.Command == nil || *r.Command != *receipt.Command {
			t.Fatal("replay created another task or command")
		}
	}
	replay()
	var input ports.InputRecord
	completion := scenario == "completed" || scenario == "lost-completion" || scenario == "lost-observed-completion"
	if !completion && scenario != "completion-race" && scenario != "stale-completion" {
		inputRequest := ports.InputAddRequest{Mutation: ports.Mutation{Target: target, Key: pointer(ports.RequestKey("storage-input"))}, Text: "Retain this input at the execution host."}
		input, err = svc.InputAdd(ctx, caller("codex"), inputRequest)
		must(t, err)
		duplicate, err := svc.InputAdd(ctx, caller("codex"), inputRequest)
		must(t, err)
		if input.Revision != 1 || duplicate.ID != input.ID {
			t.Fatalf("duplicate input was not reconciled: %+v", duplicate)
		}
	}
	other := req
	other.RawSpec = json.RawMessage(`{"different":true}`)
	_, err = svc.Submit(ctx, caller("codex"), other)
	requireCode(t, err, ports.ErrRequestConflict)
	// A second connection must not take over while a lease is current.
	peer := store
	var peerDB *sqlite.Controller
	if !shared {
		peerDB = config()
		must(t, peerDB.Open(ctx))
		t.Cleanup(func() { _ = peerDB.Close() })
		peer = peerDB
	}
	duration := 500 * time.Millisecond
	if scenario != "ordinary" {
		duration = 120 * time.Millisecond
	}
	first, err := store.ClaimTask(ctx, "old", duration)
	must(t, err)
	if first == nil || first.TaskID != id {
		t.Fatal("missing lease")
	}
	busy, err := peer.ClaimTask(ctx, "peer", time.Minute)
	must(t, err)
	if busy != nil {
		t.Fatalf("concurrent lease: first=%+v peer=%+v", *first, *busy)
	}
	// Start the short expiry window only after the peer has checked the live lease.
	expiring, err := store.RenewTask(ctx, *first, time.Millisecond)
	must(t, err)
	if expiring.TaskID != id || expiring.Owner != first.Owner || expiring.Epoch != first.Epoch || !expiring.Until.Before(first.Until) {
		t.Fatalf("expected a shorter lease with the same identity: %+v -> %+v", *first, expiring)
	}
	time.Sleep(time.Until(expiring.Until) + 10*time.Millisecond)
	next, err := peer.ClaimTask(ctx, "new", time.Minute)
	must(t, err)
	if next == nil || next.TaskID != id || next.Epoch <= expiring.Epoch {
		t.Fatal("expired claim was not fenced")
	}
	must(t, store.ReleaseLease(ctx, expiring))
	_, err = store.FenceTask(ctx, *next, &b)
	must(t, err)
	_, err = store.RenewTask(ctx, expiring, time.Minute)
	requireCode(t, err, ports.ErrLeaseLost)
	_, err = store.FenceTask(ctx, *next, &ports.NodeBinding{Cluster: b.Cluster, Node: b.Node, Instance: "wrong"})
	requireCode(t, err, ports.ErrLeaseLost)
	must(t, store.ReleaseLease(ctx, *next))
	if peerDB != nil {
		must(t, peerDB.Close())
	}
	tick := func() {
		t.Helper()
		worked, e := scheduler.Tick(ctx)
		must(t, e)
		if !worked {
			t.Fatal("controller missed pending work")
		}
	}
	restart := func() {
		closeController()
		closeController = start()
	}
	state := func(status ports.TaskState, reserved bool) {
		t.Helper()
		r, e := store.ClusterTask(ctx, id)
		must(t, e)
		if r.Status != "reconciling" && r.Snapshot == nil {
			t.Fatal("no observation")
		}
		var checkpoint ports.JSONDocument
		if r.Snapshot != nil {
			checkpoint = r.Snapshot.Document
		}
		if r.Status != status || r.Placement.Reserved != reserved {
			t.Fatalf("want %s reserved=%v, got %s reserved=%v, doc=%s", status, reserved, r.Status, r.Placement.Reserved, checkpoint)
		}
		rows, e := store.ClusterTasks(ctx, ports.ListRequest{})
		must(t, e)
		if len(rows) != 1 || rows[0].Status != status || rows[0].Placement.Reserved != reserved {
			t.Fatal("list diverged")
		}
		inventory, e := store.NodeInventory(ctx)
		must(t, e)
		if len(inventory) != 1 || (inventory[0].Reservations == 1) != reserved {
			t.Fatal("incorrect inventory")
		}
	}
	markUnknown := func(reserve bool) {
		t.Helper()
		lease, e := store.ClaimTask(ctx, "aborted", time.Minute)
		must(t, e)
		cmd, e := store.PendingCommand(ctx, id)
		must(t, e)
		if cmd == nil || cmd.State != ports.CommandPending {
			t.Fatal("missing pending request")
		}
		cmd.State = ports.CommandUnknown
		must(t, store.SettleCommand(ctx, ports.ClusterSettlement{Lease: *lease, Command: cmd}))
		if reserve {
			j := ports.JournalEntry{Command: *cmd, Fence: ports.NodeFence{Binding: b, TaskID: id, Version: cmd.Version, Epoch: lease.Epoch}, LocalTaskID: id}
			if len(f.launches) > 0 {
				j.PreviousRunID = &f.launches[len(f.launches)-1].RunID
			}
			_, e = f.node.Journal.ReserveCommand(ctx, j)
			must(t, e)
		}
		must(t, store.ReleaseLease(ctx, *lease))
	}
	stop := ports.Mutation{Target: target, Key: pointer(ports.RequestKey("storage-stop"))}
	halt := func() ports.ControlReceipt {
		t.Helper()
		r, e := svc.Stop(ctx, caller("codex"), stop)
		must(t, e)
		return r
	}
	resume := func() {
		_, e := svc.Resume(ctx, caller("codex"), ports.ResumeRequest{Mutation: ports.Mutation{Target: target, Key: pointer(ports.RequestKey("explicit-recovery"))}})
		must(t, e)
	}
	rejectResume := func(automatic bool) {
		t.Helper()
		before, e := store.ClusterTask(ctx, id)
		must(t, e)
		history, e := store.CommandHistory(ctx, id, ports.InputPage{})
		must(t, e)
		key := ports.RequestKey("invalid-resume")
		if automatic {
			key = "invalid-automatic-resume"
		}
		_, e = svc.Resume(ctx, caller("codex"), ports.ResumeRequest{Mutation: ports.Mutation{Target: target, Key: &key}, Automatic: automatic})
		requireCode(t, e, ports.ErrNotResumable)
		after, e := store.ClusterTask(ctx, id)
		must(t, e)
		commands, e := store.CommandHistory(ctx, id, ports.InputPage{})
		must(t, e)
		if after.Version != before.Version || len(commands.Items) != len(history.Items) {
			t.Fatal("rejected resume advanced the control version or appended a command")
		}
		state(before.Status, false)
	}
	assertStoppedCommand := func(kind ports.CommandKind, unknown bool) {
		t.Helper()
		page, e := store.CommandHistory(ctx, id, ports.InputPage{})
		must(t, e)
		if len(page.Items) < 2 || page.Items[len(page.Items)-1].Kind != ports.CommandStop {
			t.Fatal("missing new STOP")
		}
		prior := page.Items[len(page.Items)-2]
		want := ports.CommandSuperseded
		if unknown {
			want = ports.CommandUnknown
		}
		if prior.Kind != kind || prior.State != want {
			t.Fatalf("old command %+v, expected %s", prior, want)
		}
	}
	assertClosed := func() {
		p, e := store.PendingCommand(ctx, id)
		must(t, e)
		unresolved, e := f.node.Journal.(*sqlite.Node).PendingCommands(ctx)
		must(t, e)
		if p != nil || len(unresolved) != 0 {
			t.Fatalf("unresolved commands: %v %v", p, unresolved)
		}
	}
	drain := func(mode ports.DrainMode) {
		_, e := store.CommitClusterDrain(ctx, ports.RequestIntent{Operation: ports.OpRuntimeDrain, Caller: caller("codex"), Key: ports.RequestKey(mode), Digest: contract.SHA256([]byte(mode))}, mode)
		must(t, e)
	}
	// Interrupt after the durable preparation, inside the real controller
	// fence. CommitDrain uses the execution host's separate maintenance row.
	interruptLaunch := func() {
		t.Helper()
		rt := f.node.Runtime.(cluster.LocalNodeRuntime)
		original := rt.Launcher
		var prepared ports.RunID
		rt.Launcher = launchFunc{launch: func(c context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
			prepared = p.RunID
			row, e := f.store.Run(c, p.RunID)
			must(t, e)
			if row.State != ports.RunLaunching || row.Preparation == nil || row.Launch != nil || row.Executor != nil {
				t.Fatal("missing pre-issue preparation")
			}
			if scenario == "prepared-recheck" {
				return ports.LaunchReceipt{State: ports.EffectUnknown}, contract.Error(ports.ErrExecutionUnknown, &id)
			}
			identity, e := f.process.Identify(c, os.Getpid())
			must(t, e)
			intent := ports.LaunchIntent{Run: row.Binding, Spec: p.Frozen.Digest, Token: contract.SHA256([]byte("drain at launch")), Launcher: identity}
			_, e = f.store.CommitDrain(c, "node", ports.Drain)
			must(t, e)
			e = f.store.ReserveRunLaunch(c, intent)
			requireCode(t, e, ports.ErrRuntimeDraining)
			return ports.LaunchReceipt{State: ports.EffectUnknown}, e
		}}
		f.node.Runtime = rt
		tick()
		if prepared == "" {
			t.Fatal("launch boundary was never reached")
		}
		restart()
		pending, e := store.PendingCommand(ctx, id)
		must(t, e)
		if pending != nil {
			tick()
		}
		assertClosed()
		run, e := f.store.Run(ctx, prepared)
		must(t, e)
		if run.State != ports.RunSettled || run.Launch != nil || run.Executor != nil {
			t.Fatalf("unissued preparation retained: %+v", run)
		}
		history, e := store.CommandHistory(ctx, id, ports.InputPage{})
		must(t, e)
		if history.Items[len(history.Items)-1].State != ports.CommandFailed {
			t.Fatal("unissued preparation was acknowledged")
		}
		state("stopped", false)
		_, e = f.store.CommitDrain(ctx, "node", ports.Open)
		must(t, e)
		rt.Launcher = original
		f.node.Runtime = rt
		_, e = svc.Resume(ctx, caller("codex"), ports.ResumeRequest{Mutation: ports.Mutation{Target: target, Key: pointer(ports.RequestKey("after-node-open"))}})
		must(t, e)
		tick()
		assertClosed()
		state("blocked", false)
	}
	switch scenario {
	case "node-drain-submit":
		interruptLaunch()
		if len(f.launches) != 1 {
			t.Fatal("expected one explicit launch after node reopened")
		}
		return
	case "draining":
		drain(ports.Drain)
		restart()
		_, e := scheduler.Tick(ctx)
		must(t, e)
		if _, e = f.store.Task(ctx, id); e == nil || len(f.launches) != 0 {
			t.Fatal("drained task admitted")
		}
		p, e := store.CommandHistory(ctx, id, ports.InputPage{})
		must(t, e)
		if p.Items[0].State != ports.CommandPending {
			t.Fatal("drained request was issued")
		}
		drain(ports.Open)
		tick()
		state("blocked", false)
		if len(f.launches) != 1 {
			t.Fatal("unexpected issue count after open")
		}
		return
	case "before-apply", "draining-node":
		if scenario == "before-apply" {
			beforeApply.Store(true)
			tick()
			if beforeApply.Load() {
				t.Fatal("expected failed outbound dispatch")
			}
			offline.Store(true)
			tick()
			state("reconciling", true)
			offline.Store(false)
		} else {
			_, err = f.store.CommitDrain(ctx, "node", ports.Drain)
			must(t, err)
		}
		tick()
		state("blocked", false)
		assertClosed()
		restart()
		replay()
		state("blocked", false)
		h, e := store.CommandHistory(ctx, id, ports.InputPage{})
		must(t, e)
		row, e := store.ClusterTask(ctx, id)
		must(t, e)
		var failure record.ClusterObservation
		must(t, json.Unmarshal(row.Snapshot.Document, &failure))
		if failure.Reason == nil || *failure.Reason != ports.ErrLaunchFailed || failure.Execution.Run != nil || !failure.Execution.Verified {
			t.Fatal("missing definitive no-launch evidence")
		}
		offline.Store(true)
		view, e := svc.Status(ctx, caller("codex"), ports.StatusRequest{Target: target})
		must(t, e)
		offline.Store(false)
		var retained record.ClusterObservation
		must(t, json.Unmarshal(view.Document, &retained))
		if view.Task.State != "blocked" || !record.Equal(retained.Reason, failure.Reason) {
			t.Fatal("missing cached no-launch status")
		}
		if len(f.launches) != 0 || len(h.Items) != 1 || h.Items[0].State != ports.CommandFailed || len(h.Items[0].Result) == 0 {
			t.Fatalf("no failure proof: %+v", h)
		}
		_, e = f.store.CommitDrain(ctx, "node", ports.Open)
		must(t, e)
		resume()
		if scenario == "before-apply" {
			// The first resume also has no prior run. Lose its dispatch
			// before the node can create any execution evidence.
			beforeApply.Store(true)
			tick()
			if beforeApply.Load() {
				t.Fatal("resume reached the node")
			}
			restart()
			tick()
			assertClosed()
			state("blocked", false)
			after, e := store.ClusterTask(ctx, id)
			must(t, e)
			var idle record.ClusterObservation
			must(t, json.Unmarshal(after.Snapshot.Document, &idle))
			history, e := store.CommandHistory(ctx, id, ports.InputPage{})
			must(t, e)
			if idle.Execution.Run != nil || !idle.Execution.Verified || !record.Equal(idle.Reason, failure.Reason) ||
				len(f.launches) != 0 || len(history.Items) != 2 || history.Items[1].Kind != ports.CommandResume ||
				history.Items[1].State != ports.CommandFailed || len(history.Items[1].Result) == 0 {
				t.Fatal("missing failed resume evidence")
			}
			_, e = svc.Resume(ctx, caller("codex"), ports.ResumeRequest{Mutation: ports.Mutation{Target: target, Key: pointer(ports.RequestKey("retry-no-launch"))}})
			must(t, e)
		}
		tick()
		state("blocked", false)
		if len(f.launches) != 1 {
			t.Fatal("explicit resume did not launch")
		}
		return
	case "queued-stop", "reserved-submit", "unknown-submit":
		if scenario != "queued-stop" {
			markUnknown(scenario == "reserved-submit")
		}
		halt()
		assertStoppedCommand(ports.CommandSubmit, scenario != "queued-stop")
		if scenario != "queued-stop" {
			lease, e := store.ClaimTask(ctx, "superseded", time.Minute)
			must(t, e)
			if lease == nil {
				t.Fatal("missing reconciliation lease")
			}
			row, e := store.ClusterTask(ctx, id)
			must(t, e)
			if !row.Placement.Reserved {
				t.Fatal("capacity released before reconciliation")
			}
			_, e = f.node.Apply(ctx, b, ports.LeaseCommand{Lease: *lease, Command: *receipt.Command, Node: b, Version: 1})
			requireCode(t, e, ports.ErrStaleRequest)
			must(t, store.ReleaseLease(ctx, *lease))
		}
		tick()
		if scenario != "queued-stop" {
			restart()
			tick()
		}
		state("stopped", false)
		assertClosed()
		page, e := store.CommandHistory(ctx, id, ports.InputPage{})
		must(t, e)
		if len(page.Items) != 2 || page.Items[0].ID != *receipt.Command || scenario != "queued-stop" && (page.Items[0].State != ports.CommandFailed || len(page.Items[0].Result) == 0) {
			t.Fatalf("submit identity or failure proof lost: %+v", page.Items)
		}
		if len(f.launches) != 0 {
			t.Fatal("unexpected submit after STOP")
		}
		return
	case "rejected-launch", "unknown-launch":
		rt := f.node.Runtime.(cluster.LocalNodeRuntime)
		rt.Launcher = launchFunc{launch: func(ctx context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
			row, e := f.store.Run(ctx, p.RunID)
			must(t, e)
			identity, e := f.process.Identify(ctx, os.Getpid())
			must(t, e)
			intent := ports.LaunchIntent{Run: row.Binding, Spec: p.Frozen.Digest, Token: contract.SHA256([]byte("synthetic launch")), Launcher: identity}
			must(t, f.store.ReserveRunLaunch(ctx, intent))
			outcome := ports.EffectNotIssued
			if scenario == "unknown-launch" {
				outcome = ports.EffectUnknown
			}
			saved, e := f.store.SettleRunLaunch(ctx, ports.LaunchSettlement{Intent: intent, State: outcome})
			must(t, e)
			return saved, contract.Error(ports.ErrExecutionUnknown, &id)
		}}
		f.node.Runtime = rt
		tick()
		restart()
		tick()
		history, e := store.CommandHistory(ctx, id, ports.InputPage{})
		must(t, e)
		if scenario == "unknown-launch" {
			if history.Items[0].State != ports.CommandUnknown {
				t.Fatal("unknown launch was acknowledged")
			}
			row, e := store.ClusterTask(ctx, id)
			must(t, e)
			if !row.Placement.Reserved {
				t.Fatal("uncertain execution lost capacity")
			}
		} else {
			if history.Items[0].State != ports.CommandFailed {
				t.Fatal("settlement alone became a success receipt")
			}
			assertClosed()
			state("blocked", false)
		}
		return
	case "prepared-submit", "drain-race":
		rt := f.node.Runtime.(cluster.LocalNodeRuntime)
		original := rt.Launcher
		if scenario == "prepared-submit" {
			rt.Launcher = launchFunc{launch: func(context.Context, ports.RunPreparation) (ports.LaunchReceipt, error) {
				return ports.LaunchReceipt{State: ports.EffectUnknown}, contract.Error(ports.ErrExecutionUnknown, &id)
			}}
		} else {
			f.node.Authority = &drainAtGate{NodeAuthority: f.node.Authority, drain: func() { drain(ports.Drain) }}
		}
		f.node.Runtime = rt
		tick()
		restart()
		pending, e := store.PendingCommand(ctx, id)
		must(t, e)
		if pending != nil {
			tick()
		}
		assertClosed()
		current, e := store.ClusterTask(ctx, id)
		must(t, e)
		if current.Placement.Reserved || len(f.launches) != 0 || current.Status != "stopped" && current.Status != "blocked" {
			t.Fatalf("dangling launch %s", current.Status)
		}
		history, e := store.CommandHistory(ctx, id, ports.InputPage{})
		must(t, e)
		if history.Items[0].State != ports.CommandFailed {
			t.Fatalf("unissued launch recorded as %s", history.Items[0].State)
		}
		rt.Launcher = original
		f.node.Runtime = rt
		if scenario == "drain-race" {
			drain(ports.Open)
		}
		resume()
		tick()
		if len(f.launches) != 1 {
			t.Fatal("resume after cancelled issue failed")
		}
		return
	case "inflight-submit":
		real := f.node.Authority
		f.node.Authority = &lostSettlement{NodeAuthority: real}
		tick()
		state("reconciling", true)
		if len(f.launches) != 1 {
			t.Fatal("missing real node effect")
		}
		restart()
		halt()
		drop.Store(true)
		tick()
		if drop.Load() {
			t.Fatal("reserved STOP did not lose its reply")
		}
		tick()
		assertClosed()
		state("stopped", false)
		commands, e := store.CommandHistory(ctx, id, ports.InputPage{})
		must(t, e)
		if len(commands.Items) != 2 || commands.Items[0].ID != *receipt.Command || commands.Items[0].State != ports.CommandAcknowledged {
			t.Fatal("lost original launch acknowledgement")
		}
		var result ports.Envelope[struct {
			Run ports.RunID `json:"run_id"`
		}]
		must(t, json.Unmarshal(commands.Items[0].Result, &result))
		if !result.OK || result.Data == nil || result.Data.Run != f.launches[0].RunID {
			t.Fatal("reconciliation lost the applied launch receipt")
		}
		if len(f.launches) != 1 {
			t.Fatal("duplicate issue")
		}
		return
	case "completed", "completion-race", "stale-completion", "lost-completion", "lost-observed-completion":
		fixtureGit(t, f.localFixture)(f.repo.Root, "branch", "-M", "main")
		rt := f.node.Runtime.(cluster.LocalNodeRuntime)
		settle := func(p ports.RunPreparation) {
			current, e := f.store.Run(ctx, p.RunID)
			must(t, e)
			finishDecisionProduct(t, f, current.Binding)
		}
		rt.Launcher = launchFunc{launch: func(ctx context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
			f.launches = append(f.launches, p)
			identity, e := f.process.Identify(ctx, os.Getpid())
			must(t, e)
			_, e = f.store.ClaimRun(ctx, ports.RunClaim{TaskID: id, RunID: p.RunID, Identity: identity})
			must(t, e)
			if completion && scenario != "lost-observed-completion" {
				settle(p)
			}
			return ports.LaunchReceipt{State: ports.EffectApplied}, nil
		}}
		f.node.Runtime = rt
		if scenario == "lost-completion" {
			drop.Store(true)
		}
		tick()
		if scenario == "lost-completion" {
			if drop.Load() {
				t.Fatal("completion Apply reply was not dropped")
			}
			state("completed", false)
		}
		if !completion || scenario == "lost-observed-completion" {
			row, e := store.ClusterTask(ctx, id)
			must(t, e)
			if !row.Placement.Reserved {
				t.Fatal("expected active reservation")
			}
			settle(f.launches[0])
			if scenario == "stale-completion" {
				// Clean the completed node checkout while the controller
				// still holds the preceding active observation.
				local, e := f.store.Task(ctx, id)
				must(t, e)
				_, e = f.app.RemoveTaskWorktree(ctx, local)
				must(t, e)
				_, e = svc.InputAdd(ctx, caller("codex"), ports.InputAddRequest{Mutation: ports.Mutation{Target: target, Key: pointer(ports.RequestKey("late-input"))}, Text: "late"})
				must(t, e)
			}
		}
		before, e := store.ClusterTask(ctx, id)
		must(t, e)
		firstStop := halt()
		if completion && scenario != "lost-observed-completion" {
			after, e := store.ClusterTask(ctx, id)
			must(t, e)
			if after.Version != before.Version || after.Desired != before.Desired {
				t.Fatal("STOP advanced completed run")
			}
			state("completed", false)
			assertClosed()
			if firstStop.State != ports.EffectApplied {
				t.Fatal("completed STOP was deferred")
			}
		} else {
			if scenario == "lost-observed-completion" {
				markUnknown(true)
				loseReconcile.Store(true)
			}
			tick()
			if scenario == "lost-observed-completion" && loseReconcile.Load() {
				t.Fatal("reconcile reply retained")
			}
		}
		restart()
		again := halt()
		if firstStop.Command == nil || again.Command == nil || *firstStop.Command != *again.Command ||
			firstStop.State != again.State || !bytes.Equal(firstStop.Detail, again.Detail) {
			t.Fatal("STOP receipt changed on restart")
		}
		assertClosed()
		view, e := svc.Status(ctx, caller("codex"), ports.StatusRequest{Target: target})
		must(t, e)
		page, e := svc.ActionItems(ctx, caller("codex"), ports.ActionItemsRequest{Limit: 10})
		must(t, e)
		if scenario == "stale-completion" {
			if len(f.launches) != 1 {
				t.Fatal("STOP relaunched the completed run")
			}
			state("blocked", false)
			r, e := store.ClusterTask(ctx, id)
			must(t, e)
			if view.AcceptanceOccurrence != nil || bytes.Contains(r.Snapshot.Document, []byte("acceptance_occurrence")) ||
				bytes.Contains(r.Snapshot.Document, []byte(`"manual_pending":true`)) {
				t.Fatal("stale acceptance")
			}
			for _, item := range page.Items {
				if item.TaskID == id && item.Type == ports.ActionAcceptance {
					t.Fatal("old product still offered for manual acceptance")
				}
			}
			body, e := contract.Encode(map[string]any{"task_id": id})
			must(t, e)
			_, e = store.AdmitLand(ctx, r.Task, ports.RequestIntent{TaskID: &id, Operation: ports.OpLand, Caller: caller("codex"), Key: "land", Digest: contract.SHA256(body), Arguments: body})
			requireCode(t, e, ports.ErrChecksRequired)
			var observation record.ClusterObservation
			must(t, json.Unmarshal(r.Snapshot.Document, &observation))
			if observation.Worktree != "removed" || !observation.Execution.Verified || observation.Execution.State != "idle" {
				t.Fatal("expected a removed checkout with a verified idle run")
			}
			rejectResume(false)
			rejectResume(true)
			return
		}
		state("completed", false)
		row, e := store.ClusterTask(ctx, id)
		must(t, e)
		if row.Fault != nil {
			t.Fatal("late transport fault replaced completed observation")
		}
		if row.Desired != "run" || !bytes.Contains(row.Snapshot.Document, []byte("acceptance_occurrence")) || len(f.launches) != 1 {
			t.Fatal("completion lost")
		}
		if len(page.Items) != 1 || page.Items[0].TaskID != id || page.Items[0].Type != ports.ActionAcceptance ||
			page.Items[0].Occurrence == nil || page.Items[0].Occurrence.ID == "" || page.Items[0].RunID == nil || *page.Items[0].RunID != f.launches[0].RunID ||
			view.AcceptanceOccurrence == nil || view.AcceptanceOccurrence.ID != page.Items[0].Occurrence.ID {
			t.Fatalf("missing authorized occurrence: %+v", page)
		}
		land := ports.LandRequest{TaskID: id, Key: pointer(ports.RequestKey("land"))}
		_, e = svc.Land(ctx, caller("codex"), land)
		must(t, e)
		tick()
		result, e := svc.Land(ctx, caller("codex"), land)
		must(t, e)
		if result.State != ports.EffectApplied {
			t.Fatalf("landing was not applied: %+v", result)
		}
		key2 := ports.RequestKey("after-completion")
		req.Key = &key2
		_, e = svc.Submit(ctx, caller("codex"), req)
		must(t, e)
		return
	}
	// A real unavailable loopback endpoint must retain the reservation.
	offline.Store(true)
	tick()
	row, err := store.ClusterTask(ctx, id)
	must(t, err)
	if row.Fault == nil || !row.Placement.Reserved || len(f.launches) != 0 {
		t.Fatal("partition released capacity or ran locally")
	}
	offline.Store(false)
	drop.Store(true)
	tick()
	if drop.Load() || len(f.launches) != 1 {
		t.Fatalf("expected one launch despite lost reply, launches=%d", len(f.launches))
	}
	unobserved, err := store.ClusterTask(ctx, id)
	must(t, err)
	if unobserved.Status != "reconciling" || unobserved.Placement.Reserved || unobserved.Fault == nil {
		t.Fatal("lost launch reply did not leave a released task awaiting reconciliation")
	}
	var duringDrain ports.InputRecord
	if scenario == "ordinary" {
		drain(ports.Drain)
		duringDrain, err = svc.InputAdd(ctx, caller("codex"), ports.InputAddRequest{
			Mutation: ports.Mutation{Target: target, Key: pointer(ports.RequestKey("drain-input"))}, Text: "Observe during drain.",
		})
		must(t, err)
	}
	closeController()
	closeController = start()
	replay()
	if scenario == "cleanup" {
		// An older node can report idle without supplying verification.
		// Exercise admission against that observation under a real lease.
		lease, e := store.ClaimTask(ctx, "observer", time.Minute)
		must(t, e)
		if lease == nil {
			t.Fatal("missing post-fault observation lease")
		}
		current, e := store.FenceTask(ctx, *lease, &b)
		must(t, e)
		view, e := f.node.Runtime.InspectStandalone(ctx, current)
		must(t, e)
		fields, e := record.Decode[record.Object](string(view.Document))
		must(t, e)
		execution := record.Get[record.Object](fields, "execution")
		delete(execution, "verified")
		must(t, fields.Set("execution", execution))
		view.Document, e = json.Marshal(fields)
		must(t, e)
		must(t, store.SettleCommand(ctx, ports.ClusterSettlement{Lease: *lease, Snapshot: &view}))
		state("blocked", false)
		rejectResume(false)
		// Leave the task eligible for the scheduler's full observation.
		fault := ports.ErrNodeUnavailable
		must(t, store.SettleCommand(ctx, ports.ClusterSettlement{Lease: *lease, Fault: &fault}))
		must(t, store.ReleaseLease(ctx, *lease))
	}
	tick()
	history, err := store.CommandHistory(ctx, id, ports.InputPage{})
	must(t, err)
	if len(history.Items) != 1 || history.Items[0].State != ports.CommandAcknowledged || len(history.Items[0].Result) == 0 {
		t.Fatalf("missing durable result %+v", history)
	}
	status, err := svc.Status(ctx, caller("codex"), ports.StatusRequest{Target: target})
	must(t, err)
	if status.Task.Task.ID != id || status.Task.State != "blocked" || status.Run == nil || status.Run.Binding.RunID != f.launches[0].RunID {
		t.Fatalf("wrong task result %+v", status.Task)
	}
	localInputs, err := f.store.StoredInputs(ctx, id)
	must(t, err)
	wantInputs := 1
	if scenario == "ordinary" {
		wantInputs++
	}
	if len(localInputs) != wantInputs || localInputs[0].ID != input.ID || scenario == "ordinary" && localInputs[1].ID != duringDrain.ID {
		t.Fatalf("node did not retain the authoritative input: %+v", localInputs)
	}
	offline.Store(true)
	cached, err := svc.Status(ctx, caller("codex"), ports.StatusRequest{Target: target})
	must(t, err)
	var checkpoint record.ClusterObservation
	must(t, json.Unmarshal(cached.Document, &checkpoint))
	if cached.Execution.Current || cached.Execution.Source != "cluster_snapshot" || checkpoint.Execution.Run == nil || *checkpoint.Execution.Run != f.launches[0].RunID {
		t.Fatalf("missing bound checkpoint after node loss: %+v", cached.Execution)
	}
	offline.Store(false)
	if worked, e := scheduler.Tick(ctx); e != nil || worked || len(f.launches) != 1 {
		t.Fatalf("restarted controller redispatched settled work %v %v", worked, e)
	}

	_, err = svc.Stop(ctx, caller("reader"), stop)
	requireCode(t, err, ports.ErrForbidden)
	switch scenario {
	case "node-drain-resume", "node-drain-recheck", "prepared-recheck":
		if scenario == "node-drain-resume" {
			resume()
		} else {
			_, e := svc.Recheck(ctx, caller("codex"), ports.RecheckRequest{TaskID: id, ChecksOnly: true, Key: pointer(ports.RequestKey("checks"))})
			must(t, e)
		}
		interruptLaunch()
		if len(f.launches) != 2 {
			t.Fatal("unexpected launch count after recovery")
		}
		return
	case "lost-resume", "lost-recheck":
		if scenario == "lost-resume" {
			resume()
		} else {
			_, e := svc.Recheck(ctx, caller("codex"), ports.RecheckRequest{TaskID: id, ChecksOnly: true, Key: pointer(ports.RequestKey("checks"))})
			must(t, e)
		}
		drop.Store(true)
		tick()
		if drop.Load() {
			t.Fatal("apply reply retained")
		}
		prior, e := store.CommandHistory(ctx, id, ports.InputPage{})
		must(t, e)
		if len(prior.Items) != 2 || prior.Items[1].State != ports.CommandAcknowledged || len(prior.Items[1].Result) == 0 {
			t.Fatal("node did not commit its receipt before reply loss")
		}
		restart()
		tick()
		state("blocked", false)
		assertClosed()
		row, e := store.ClusterTask(ctx, id)
		must(t, e)
		results, e := store.CommandHistory(ctx, id, ports.InputPage{})
		must(t, e)
		if row.Fault != nil || len(f.launches) != 2 || len(results.Items) != 2 || results.Items[1].State != ports.CommandAcknowledged || len(results.Items[1].Result) == 0 {
			t.Fatalf("lost settled run: %+v %+v", row, results)
		}
		if results.Items[1].ID != prior.Items[1].ID || !bytes.Equal(results.Items[1].Result, prior.Items[1].Result) {
			t.Fatal("reconciliation replaced the original settled command")
		}
		view, e := svc.Status(ctx, caller("codex"), ports.StatusRequest{Target: target})
		must(t, e)
		list, e := svc.List(ctx, caller("codex"), ports.ListRequest{})
		must(t, e)
		if view.Task.State != "blocked" || len(list.Tasks) != 1 || list.Tasks[0].State != "blocked" {
			t.Fatal("control views lost blocked status")
		}
		return
	case "queued-recheck", "unknown-recheck":
		_, e := svc.Recheck(ctx, caller("codex"), ports.RecheckRequest{TaskID: id, ChecksOnly: true, Key: pointer(ports.RequestKey("checks"))})
		must(t, e)
		if scenario == "unknown-recheck" {
			markUnknown(true)
		}
		halt()
		assertStoppedCommand(ports.CommandRecheck, scenario == "unknown-recheck")
		tick()
		if scenario == "unknown-recheck" {
			restart()
			tick()
		}
		assertClosed()
		state("stopped", false)
		if len(f.launches) != 1 {
			t.Fatal("old recheck executed after stop")
		}
		return
	case "recovered-stop", "applied-recovery", "reserved-recovery", "stale-recovery", "queued-recovery", "unknown-recovery":
		run := f.launches[0].RunID
		// The synthetic worker exited with an unclosed dispatch. The local
		// recovery transaction remains the sole source for the operator effect.
		fixtureSQL(t, f.localFixture, `INSERT INTO events(task_id,run_id,kind,detail_json,created_at)
 VALUES(?,?,'worker_dispatch_open','{"attempt":1}',1)`, id, run)
		if scenario == "recovered-stop" {
			halt()
			tick()
		}
		pending, e := f.store.RecoveryEvidence(ctx, id, run)
		must(t, e)
		token := decode[struct {
			Token ports.SHA256 `json:"recovery_token"`
		}](t, pending).Token
		if scenario == "stale-recovery" {
			token = contract.SHA256([]byte("stale"))
		}
		request := ports.RecoverRequest{Mutation: ports.Mutation{Target: target, Key: pointer(ports.RequestKey("recovery"))}, RunID: run, RecoveryToken: token, EvidenceSHA256: contract.SHA256([]byte("fixture recovery evidence"))}
		result, e := svc.Recover(ctx, caller("codex"), request)
		must(t, e)
		switch scenario {
		case "recovered-stop":
			drop.Store(true)
			tick()
			if drop.Load() {
				t.Fatal("recovery reply was not dropped")
			}
		case "reserved-recovery", "queued-recovery", "unknown-recovery":
			if scenario != "queued-recovery" {
				markUnknown(scenario == "reserved-recovery")
			}
			halt()
			assertStoppedCommand(ports.CommandRecover, scenario != "queued-recovery")
			tick()
			if scenario != "queued-recovery" {
				tick()
			}
		case "applied-recovery":
			f.node.Authority = &lostSettlement{NodeAuthority: f.node.Authority}
			tick()
			restart()
			halt()
			tick()
			tick()
		case "stale-recovery":
			tick()
		}
		restart()
		assertClosed()
		if scenario == "queued-recovery" || scenario == "unknown-recovery" || scenario == "reserved-recovery" {
			// STOP closed the control commands. The original dispatch is
			// still open and has no verified recovery effect.
			state("stop_requested", false)
		} else if scenario == "applied-recovery" || scenario == "recovered-stop" {
			state("stopped", false)
		}
		again, e := svc.Recover(ctx, caller("codex"), request)
		must(t, e)
		if again.Command == nil || result.Command == nil || *again.Command != *result.Command {
			t.Fatal("recovery key changed")
		}
		records, e := store.CommandHistory(ctx, id, ports.InputPage{})
		must(t, e)
		expected := ports.CommandAcknowledged
		if scenario == "queued-recovery" {
			expected = ports.CommandSuperseded
		} else if scenario == "stale-recovery" || scenario == "reserved-recovery" || scenario == "unknown-recovery" {
			expected = ports.CommandFailed
		}
		var recovery *ports.CommandRecord
		for i := range records.Items {
			if records.Items[i].ID == *result.Command {
				recovery = &records.Items[i]
			}
		}
		if recovery == nil || recovery.State != expected || expected != ports.CommandSuperseded && len(recovery.Result) == 0 {
			t.Fatalf("recovery %+v expected %s", recovery, expected)
		}
		if scenario == "queued-recovery" {
			worked, err := scheduler.Tick(ctx)
			must(t, err)
			if worked {
				t.Fatal("superseded recovery still claimable")
			}
		}
		if len(f.launches) != 1 {
			t.Fatal("operator recovery launched a new run")
		}
		return
	case "draining-resume", "draining-recheck":
		if scenario == "draining-resume" {
			resume()
		} else {
			_, e := svc.Recheck(ctx, caller("codex"), ports.RecheckRequest{TaskID: id, ChecksOnly: true, Key: pointer(ports.RequestKey("checks"))})
			must(t, e)
		}
		drain(ports.Drain)
		restart()
		tick()
		if len(f.launches) != 1 {
			t.Fatal("resume launched while draining")
		}
		pending, e := store.CommandHistory(ctx, id, ports.InputPage{})
		must(t, e)
		if len(pending.Items) != 2 || pending.Items[1].State != ports.CommandPending {
			t.Fatal("resume did not stay queued")
		}
		prior, e := f.store.ActiveRunID(ctx, id)
		must(t, e)
		if prior == nil || *prior != f.launches[0].RunID {
			t.Fatal("queued command replaced the original run")
		}
		drain(ports.Open)
		tick()
		if len(f.launches) != 2 {
			t.Fatal("queued launch missing after reopening")
		}
		assertClosed()
		state("blocked", false)
		history, e := store.CommandHistory(ctx, id, ports.InputPage{})
		must(t, e)
		if len(history.Items) != 2 || history.Items[1].ID != pending.Items[1].ID || history.Items[1].State != ports.CommandAcknowledged {
			t.Fatal("reopening did not acknowledge the original command")
		}
		return
	case "inflight-resume":
		resume()
		f.node.Authority = &lostSettlement{NodeAuthority: f.node.Authority}
		tick()
		if len(f.launches) != 2 {
			t.Fatal("resume did not take effect before STOP")
		}
		restart()
		halt()
		tick()
		tick()
		assertClosed()
		state("stopped", false)
		if len(f.launches) != 2 {
			t.Fatal("retained resume ran twice")
		}
		return
	case "queued-resume":
		resume()
	case "reserved-resume":
		resume()
		markUnknown(true)
	}

	halt()
	switch scenario {
	case "queued-resume", "reserved-resume":
		assertStoppedCommand(ports.CommandResume, scenario == "reserved-resume")
	case "queued-second-stop":
		_, err = svc.Stop(ctx, caller("codex"), ports.Mutation{Target: target, Key: pointer(ports.RequestKey("second-stop"))})
		must(t, err)
		assertStoppedCommand(ports.CommandStop, false)
	case "lost-stop":
		drop.Store(true)
	case "repeated-stop":
		markUnknown(true)
		_, err = svc.Stop(ctx, caller("codex"), ports.Mutation{Target: target, Key: pointer(ports.RequestKey("second-stop"))})
		must(t, err)
		assertStoppedCommand(ports.CommandStop, true)
	case "reserved-stop", "lost-reconcile":
		markUnknown(true)
		if scenario == "lost-reconcile" {
			loseReconcile.Store(true)
		}
	case "stop-before-apply":
		markUnknown(false)
	}
	tick()
	if scenario == "reserved-resume" {
		restart()
		tick()
	}
	if scenario == "repeated-stop" {
		restart()
		// A reserved STOP can complete before the newer STOP is applied
		// by the same tick. Verify the actual retained identities.
		h, e := store.CommandHistory(ctx, id, ports.InputPage{})
		must(t, e)
		if len(h.Items) != 3 || h.Items[2].State != ports.CommandAcknowledged || h.Items[1].State != ports.CommandFailed {
			t.Fatalf("unclosed stops %+v", h)
		}
	}
	if scenario != "ordinary" {
		if scenario == "lost-reconcile" && loseReconcile.Load() || scenario == "lost-stop" && drop.Load() {
			t.Fatal("reply was not dropped")
		}
		restart()
		halt()
		assertClosed()
		state("stopped", false)
	}

	stopped, err := store.ClusterTask(ctx, id)
	must(t, err)
	if stopped.Status != "stopped" || stopped.Desired != "stop" || stopped.Placement.Reserved || len(f.launches) != 1 {
		t.Fatalf("stop failed after controller restart: %s / %s", stopped.Status, stopped.Desired)
	}
	if scenario == "ordinary" {
		assertClosed()
		drain(ports.Open)
	}

	if scenario == "cleanup" || scenario == "reserved-stop" {
		_, err = svc.Cleanup(ctx, caller("codex"), ports.CleanupRequest{TaskID: id, Confirm: true, Key: pointer(ports.RequestKey("remove"))})
		must(t, err)
		tick()
		assertClosed()
		row, e := f.store.Task(ctx, id)
		must(t, e)
		if row.WorktreeState != "removed" {
			t.Fatal("worktree not removed")
		}
		restart()
		rejectResume(false)
		return
	}
	if scenario == "reserved-resume" {
		h, e := store.CommandHistory(ctx, id, ports.InputPage{})
		must(t, e)
		if len(h.Items) != 3 || h.Items[1].Kind != ports.CommandResume || h.Items[1].State != ports.CommandFailed || len(h.Items[1].Result) == 0 {
			t.Fatalf("missing resume failure proof %+v", h)
		}
	}
	if scenario == "reserved-resume" || scenario == "queued-resume" || scenario == "repeated-stop" {
		resumeAfter := ports.ResumeRequest{Mutation: ports.Mutation{Target: target, Key: pointer(ports.RequestKey("after-journal"))}}
		_, err = svc.Resume(ctx, caller("codex"), resumeAfter)
		must(t, err)
		tick()
		if len(f.launches) != 2 {
			t.Fatal("retained commands prevented resume")
		}
		assertClosed()
	}
}

// sqliteHandoff attaches the real standalone store to the executable
// host-check fixture at the worker-completed checkpoint.
func sqliteHandoff(t *testing.T, f *localFixture, n *cluster.Node, scheduler *cluster.Scheduler, raw ports.JSONDocument, spec ports.FrozenSpec, b ports.TaskBinding) *sqlite.Controller {
	ctx, node := f.ctx, n.Binding
	token := contract.SHA256([]byte(fixtureNodeToken))
	config := record.ClusterNodeConfig{Capacity: 1, Repositories: []ports.RepoAlias{f.repo.Alias}, TokenSHA: token}
	policy := jsonText(t, map[string]any{"nodes": map[ports.NodeID]record.ClusterNodeConfig{node.Node: config, "local": config}, "principals": map[ports.PrincipalID]any{b.Owner: map[string]any{"grants": map[ports.NodeID][]ports.RepoAlias{node.Node: {f.repo.Alias}}}}})
	store := &sqlite.Controller{Cluster: node.Cluster, Path: filepath.Join(t.TempDir(), "checks.db"), Codec: contract.Codec{}, Policy: ports.JSONDocument(policy)}
	_, err := store.Initialize(ctx)
	must(t, err)
	must(t, store.Open(ctx))
	t.Cleanup(func() { must(t, store.Close()) })
	// The execution site's HTTP handler owns a separate, pinned pool.
	// The scheduling instance is closed and reopened during the transfer.
	backend := &sqlite.Controller{Cluster: store.Cluster, Path: store.Path, Codec: store.Codec, Policy: store.Policy}
	must(t, backend.Open(ctx))
	t.Cleanup(func() { must(t, backend.Close()) })
	server := httptest.NewUnstartedServer(nil)
	h, err := cluster.NewNodeProxyHandler(cluster.NodeProxyHandlerConfig{Backend: backend, AllowedHosts: map[string]bool{server.Listener.Addr().String(): true}, NodeTokens: map[ports.NodeID]string{node.Node: fixtureNodeToken}})
	must(t, err)
	var gate atomic.Bool
	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		var request struct{ Operation string }
		if err != nil || json.Unmarshal(body, &request) != nil {
			panic(http.ErrAbortHandler)
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		if request.Operation != "begin_host_check_dispatch_fence" {
			h.ServeHTTP(w, r)
			return
		}
		// Withhold delivery of the granted session so finish cannot arrive.
		// The unrelated site must acquire the same SQLite writer now.
		out := httptest.NewRecorder()
		h.ServeHTTP(out, r)
		if out.Code == http.StatusOK {
			if err := claimDuringCheck(r.Context(), backend, node, f.repo, spec, raw, b); err != nil {
				t.Errorf("independent task at dispatch gate: %v", err)
			} else {
				gate.Store(true)
			}
		}
		for k, v := range out.Header() {
			w.Header()[k] = v
		}
		w.WriteHeader(out.Code)
		_, _ = w.Write(out.Body.Bytes())
	})
	server.Start()
	proxy, err := cluster.NewNodeProxyClient(cluster.NodeProxyClientConfig{Cluster: node.Cluster, Node: node.Node, ControllerURL: server.URL, Token: fixtureNodeToken, AllowHTTP: true})
	must(t, err)
	t.Cleanup(func() {
		must(t, proxy.Close())
		server.Close()
		must(t, h.Close())
		if !gate.Load() {
			t.Error("host dispatch gate not observed")
		}
	})
	n.Authority = proxy
	now := time.Now().UTC()
	obs := ports.NodeObservation{Binding: node, Capacity: 1, Repositories: config.Repositories, Ready: true, Current: true, ObservedAt: &now, Runtime: &ports.RuntimeInstance{Binding: &node, Declaration: ports.RuntimeDeclaration{Policy: ports.ObserverOnly, Handover: ports.RuntimeHandoverVersion}}}
	must(t, proxy.BindNodeHeartbeat(ctx, obs, []ports.Repository{f.repo}, token))
	task := ports.ClusterTask{Task: b, Spec: spec, RawSpec: raw, Placement: ports.Placement{Node: node, Repo: f.repo.Alias, LocalTaskID: b.ID}}
	admission, err := store.AdmitCommand(ctx, ports.ClusterAdmission{Kind: ports.CommandSubmit, Frozen: &task, Request: ports.RequestIntent{Operation: ports.OpSubmit, Caller: ports.Caller{Principal: b.Owner, Authority: ports.ClusterAuthority}, Key: "initial", Digest: contract.SHA256(raw)}})
	must(t, err)
	lease, err := store.ClaimTask(ctx, "worker", time.Minute)
	must(t, err)
	snapshot, err := n.Runtime.InspectStandalone(ctx, task)
	must(t, err)
	cmd := admission.Command
	cmd.State = ports.CommandAcknowledged
	cmd.Result = json.RawMessage(`{"ok":true}`)
	must(t, store.SettleCommand(ctx, ports.ClusterSettlement{Lease: *lease, Command: &cmd, Snapshot: &snapshot}))
	must(t, store.ReleaseLease(ctx, *lease))
	scheduler.Authority = store
	return store
}

func claimDuringCheck(ctx context.Context, db *sqlite.Controller, node ports.NodeBinding, repo ports.Repository, spec ports.FrozenSpec, raw ports.JSONDocument, b ports.TaskBinding) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	node.Node = "local"
	now := time.Now().UTC()
	obs := ports.NodeObservation{Binding: node, Capacity: 1, Repositories: []ports.RepoAlias{repo.Alias}, Ready: true, Current: true, ObservedAt: &now, Runtime: &ports.RuntimeInstance{Binding: &node, Declaration: ports.RuntimeDeclaration{Policy: ports.ObserverOnly, Handover: ports.RuntimeHandoverVersion}}}
	if err := db.BindNodeHeartbeat(ctx, obs, []ports.Repository{repo}, contract.SHA256([]byte(fixtureNodeToken))); err != nil {
		return err
	}
	b.ID, b.Node = taskTwo, &node
	task := ports.ClusterTask{Task: b, Spec: spec, RawSpec: raw, Placement: ports.Placement{Node: node, Repo: repo.Alias, LocalTaskID: b.ID}}
	_, err := db.AdmitCommand(ctx, ports.ClusterAdmission{Kind: ports.CommandSubmit, Frozen: &task, Request: ports.RequestIntent{Operation: ports.OpSubmit, Caller: ports.Caller{Principal: b.Owner, Authority: ports.ClusterAuthority}, Key: "during-host-check", Digest: contract.SHA256(raw)}})
	if err != nil {
		return err
	}
	// Keep this row leased so the handoff loop only polls the source.
	lease, err := db.ClaimTaskByID(ctx, b.ID, "independent", time.Minute)
	if err == nil && lease == nil {
		return contract.Error(ports.ErrLeaseLost, &b.ID)
	}
	return err
}

func sqliteCheckMode(mode string) bool {
	return mode == "sqlite" || mode == "sqlite-stop" || mode == "sqlite-input"
}

type interruptImport struct {
	*sqlite.Controller
	before    func()
	rejection error
}

func (s *interruptImport) AppendClusterInput(ctx context.Context, b ports.TaskBinding, i ports.RequestIntent, req ports.InputAddRequest) (ports.InputRecord, error) {
	if req.HostCheckRevision != nil {
		s.before()
		out, e := s.Controller.AppendClusterInput(ctx, b, i, req)
		s.rejection = e
		return out, e
	}
	return s.Controller.AppendClusterInput(ctx, b, i, req)
}

func verifyCheckImportFence(t *testing.T, f *localFixture, store *sqlite.Controller, scheduler *cluster.Scheduler, b ports.TaskBinding, mode string) {
	t.Helper()
	ctx := f.ctx
	interrupt := &interruptImport{Controller: store}
	interrupt.before = func() {
		intent := ports.RequestIntent{Caller: ports.Caller{Principal: b.Owner, Authority: ports.ClusterAuthority}, TaskID: &b.ID, Key: "race", Digest: contract.SHA256([]byte(mode))}
		if mode == "sqlite-input" {
			intent.Operation = ports.OpInputAdd
			_, e := store.AppendClusterInput(ctx, b, intent, ports.InputAddRequest{Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: b.ID}, Key: &intent.Key}, Text: "changed revision"})
			must(t, e)
		} else {
			intent.Operation = ports.OpStop
			_, e := store.AdmitCommand(ctx, ports.ClusterAdmission{Task: b, Kind: ports.CommandStop, Request: intent})
			must(t, e)
		}
	}
	scheduler.Authority = interrupt
	for until := time.Now().Add(20 * time.Second); interrupt.rejection == nil && time.Now().Before(until); {
		_, err := scheduler.Tick(ctx)
		if err != nil && interrupt.rejection == nil {
			t.Fatal(err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if mode == "sqlite-input" {
		requireCode(t, interrupt.rejection, ports.ErrInputPending)
	} else {
		requireCode(t, interrupt.rejection, ports.ErrNotResumable)
	}
	inputs, e := store.ClusterInputs(ctx, b.ID)
	must(t, e)
	if mode == "sqlite-stop" && len(inputs) != 0 || mode == "sqlite-input" && (len(inputs) != 1 || inputs[0].Text != "changed revision") {
		t.Fatalf("stale host receipt escaped its input gate: %+v", inputs)
	}
}

type drainAtGate struct {
	cluster.NodeAuthority
	drain func()
}

func (d *drainAtGate) WithTaskCommandInputs(ctx context.Context, l ports.LeaseCommand, fn func(context.Context, ports.ClusterTask, ports.CommandRecord, []ports.InputRecord) error) error {
	d.drain()
	return d.NodeAuthority.WithTaskCommandInputs(ctx, l, fn)
}

// Simulate failure after journal commit but before reverse settlement.
type lostSettlement struct{ cluster.NodeAuthority }

func (f *lostSettlement) SettleCommand(ctx context.Context, w ports.ClusterSettlement) error {
	return contract.Error(ports.ErrNodeUnavailable, &w.Lease.TaskID)
}

func verifyCheckRestart(t *testing.T, f *localFixture, store *sqlite.Controller, b ports.TaskBinding) {
	t.Helper()
	ctx := f.ctx
	row, e := store.ClusterTask(ctx, b.ID)
	must(t, e)
	var checkpoint struct {
		Claim struct {
			Run     ports.RunID
			KeySHA  ports.SHA256
			Expires time.Time
			Version int64
		} `json:"host_check_claim"`
	}
	must(t, json.Unmarshal(row.Snapshot.Document, &checkpoint))
	claim := checkpoint.Claim
	if claim.Run == "" || claim.Version != row.Version || claim.KeySHA == "" || !claim.Expires.After(time.Now()) {
		t.Fatal("missing durable origin claim")
	}
	must(t, store.Close())
	must(t, store.Open(ctx))
	reopened, e := store.ClusterTask(ctx, b.ID)
	must(t, e)
	if !bytes.Equal(row.Snapshot.Document, reopened.Snapshot.Document) {
		t.Fatal("claim changed on reopen")
	}
	source := row.Placement.Node
	other := source
	other.Instance = "changed"
	lease, e := store.ClaimTask(ctx, "observer", time.Minute)
	must(t, e)
	if lease == nil {
		t.Fatal("missing check reservation")
	}
	requireCode(t, store.RecordHostCheckClaim(ctx, lease, nil, other, b.ID, claim.Run, claim.KeySHA, claim.Expires), ports.ErrLeaseLost)
	requireCode(t, store.RecordHostCheckClaim(ctx, lease, nil, source, b.ID, "different", claim.KeySHA, claim.Expires), ports.ErrBindingChanged)
	must(t, store.RecordHostCheckClaim(ctx, lease, nil, source, b.ID, claim.Run, claim.KeySHA, claim.Expires))
	must(t, store.ReleaseLease(ctx, *lease))
	_, e = store.VerifyHostCheckSite(ctx, source, source, "ungranted", f.repo.Alias)
	requireCode(t, e, ports.ErrForbidden)
	_, e = store.VerifyHostCheckSite(ctx, source, source, b.Owner, "ungranted")
	requireCode(t, e, ports.ErrForbidden)
	other.Node = "other"
	_, e = store.VerifyHostCheckSite(ctx, source, other, b.Owner, f.repo.Alias)
	requireCode(t, e, ports.ErrForbidden)
}
