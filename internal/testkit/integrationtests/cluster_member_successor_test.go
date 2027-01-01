package integrationtests

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func TestClusterMemberSuccessor(t *testing.T) {
	requireGitIntegration(t)
	runUnifiedDAG(t, true, "successor")
}

func checkMemberSuccessorProxy(t *testing.T, f *maintenanceFixture, service cluster.Service, caller ports.Caller, env localGitParentEnv, tick func() ports.ParentSnapshot, launches func() []ports.RunPreparation) {
	t.Helper()
	ctx := t.Context()
	engine := env.executor
	engine.RecheckExecutionGrant = f.queries.RecheckExecutionGrant
	engine.SuccessorMaterial = f.queries.SuccessorMaterial
	got := 0
	worker := workflowFixtureWorker(func(_ context.Context, req ports.WorkerRequest) (ports.WorkerResult, error) {
		got++
		if strings.Contains(req.Prompt, "Selected predecessor evidence") != (got == 2) {
			t.Error("wrong predecessor evidence")
		}
		return ports.WorkerResult{Status: ports.WorkerBlocked, Reported: true, Summary: "blocked", Blocker: "missing fixture", NextStep: "inspect"}, nil
	})
	engine.Workers[ports.ProviderCodex] = worker
	engine.Workers[ports.ProviderClaude] = worker
	execute := func(i int) {
		t.Helper()
		if len(launches()) != i+1 {
			t.Fatalf("expected launch %d, got %d", i+1, len(launches()))
		}
		p := launches()[i]
		row, err := f.store.Run(ctx, p.RunID)
		must(t, err)
		identity, err := f.process.Identify(ctx, os.Getpid())
		must(t, err)
		p.LaunchToken = contract.SHA256([]byte(p.RunID))
		must(t, f.store.ReserveRunLaunch(ctx, ports.LaunchIntent{Run: row.Binding, Spec: p.Frozen.Digest, Token: p.LaunchToken, Launcher: identity}))
		must(t, f.store.MarkRunStarted(ctx, ports.RunClaim{TaskID: p.Task.ID, RunID: p.RunID, LaunchToken: p.LaunchToken, Identity: identity}))
		if i > 0 {
			gate := runtime.Launcher{Rows: f.store, Runs: f.store, EffectAuthority: engine.EffectAuthority}
			must(t, gate.ConfirmPreparation(ctx, p.Task.ID, p.RunID, identity, row.Preparation.Admission))
		}
		if i == 0 {
			must(t, engine.Execute(ctx, p))
			return
		}
		// Lose the controller reply after it commits the terminal event. The
		// local row remains settled and still references this run as active.
		proxy := engine.EffectAuthority.(runtime.BudgetClient)
		var committed ports.BudgetDecision
		engine.EffectAuthority = runtime.BudgetClient(func(c context.Context, q runtime.BudgetRequest) (runtime.BudgetResponse, error) {
			out, err := proxy(c, q)
			if err == nil && q.Event != nil && q.Event.Step == ports.BudgetClose {
				committed = out.Decision
				return runtime.BudgetResponse{}, contract.Error(ports.ErrClusterUnavailable, nil)
			}
			return out, err
		})
		if err = engine.Execute(ctx, p); !ports.Is(err, ports.ErrClusterUnavailable) || committed.Run.Run != p.RunID {
			t.Fatalf("expected lost close reply, got %v", err)
		}
		engine.EffectAuthority = proxy
		pending, err := f.store.PendingBudgetRuns(ctx, p.Task.ID)
		must(t, err)
		if len(pending) != 1 || pending[0] != committed.Run {
			t.Fatal("pending terminal event missing")
		}
		node := host.Services{Executor: engine, Node: f.node, Local: f.store}
		must(t, node.ReconcileNodeBudgets(ctx))
		must(t, node.ReconcileNodeBudgets(ctx))
		snapshot, err := proxy.ReadBudget(ctx, committed.Head.Location)
		must(t, err)
		if snapshot.Version != committed.Version || snapshot.Cursor != committed.Cursor {
			t.Fatal("replay changed committed receipt")
		}
	}
	tick()
	execute(0)
	before := tick()
	if before.Children[0].State != "blocked" {
		t.Fatalf("state %s", before.Children[0].State)
	}
	f.process.disposition = ports.ProcessAbsent
	req := task.SuccessorRequest{Task: before.Task.ID, Child: before.Children[0].Task.ID, Agent: ports.JSONDocument(`{"kind":"claude"}`)}
	result, err := service.Successor(ctx, caller, "preview", req)
	must(t, err)
	preview := result.(task.SuccessorPreview)
	if len(preview.HandoffOptions) == 0 {
		t.Fatal("missing historical options")
	}
	req.HandoffRefs = []task.HandoffRef{{Recipient: "author", Ref: preview.HandoffOptions[0]}}
	result, err = service.Successor(ctx, caller, "preview", req)
	must(t, err)
	preview = result.(task.SuccessorPreview)
	req.Expected = &preview.Expected
	req.Request = "replace-member"
	result, err = service.Successor(ctx, caller, "create", req)
	must(t, err)
	receipt := result.(parent.MemberReceipt)
	replay, err := service.Successor(ctx, caller, "create", req)
	must(t, err)
	if replay.(parent.MemberReceipt).Group != receipt.Group || replay.(parent.MemberReceipt).Version != receipt.Version {
		t.Fatal("replay changed ledger")
	}

	f.process.disposition = ports.ProcessLive
	after := tick()
	if after.Children[0].Generation != 1 || after.Children[1].Generation != 1 || after.Final.Generation != 1 || after.Children[0].Task.ID != req.Child {
		t.Fatal("graph replacement drift")
	}
	execute(1)
	after = tick()
	if got != 2 || after.Children[0].State != "blocked" {
		t.Fatalf("worker calls %d, state %s", got, after.Children[0].State)
	}
	pending, err := f.store.PendingBudgetRuns(ctx, req.Child)
	must(t, err)
	if len(pending) != 0 {
		t.Fatal("unresolved budget deliveries")
	}
	location := after.Graph[0].Successor.Head.Location
	sibling := location
	sibling.Key.Task, sibling.Local, sibling.Key.Child = after.Children[1].Task.ID, after.Children[1].Task.ID, after.Children[1].Task.ChildName
	if _, err = engine.EffectAuthority.ReadBudget(ctx, sibling); !ports.Is(err, ports.ErrForbidden) {
		t.Fatalf("other node accessed member: %v", err)
	}
	snapshot, err := engine.EffectAuthority.ReadBudget(ctx, location)
	must(t, err)
	if snapshot.Group != receipt.Group || snapshot.Open != 0 || snapshot.Version <= receipt.Version {
		t.Fatal("missing execution receipts")
	}
}
