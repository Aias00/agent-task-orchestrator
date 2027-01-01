package integrationtests

import (
	"context"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

type memberLauncher struct {
	launchFunc
	authority ports.BudgetAuthority
}

func (l memberLauncher) ExecutionBudgetAuthority() ports.BudgetAuthority { return l.authority }

func TestMemberSuccessorWorkflow(t *testing.T) {
	t.Run("blocked", func(t *testing.T) { testMemberSuccessorWorkflow(t, false) })
	t.Run("settled_stop", func(t *testing.T) { testMemberSuccessorWorkflow(t, true) })
}

func testMemberSuccessorWorkflow(t *testing.T, stopped bool) {
	requireGitIntegration(t)
	f, raw := prepareGitGraph(t, 2, "true", false, graphChild{name: "a"}, graphChild{name: "b"}, graphChild{name: "join", dependsOn: []string{"a", "b"}})
	caller := auth.LocalCaller()
	definition, err := f.executor.Codec.NormalizeParent(f.ctx, ports.SpecNormalization{Repository: f.repo, Source: ports.SpecSource{RepoAlias: f.repo.Alias, RawSpec: raw}})
	must(t, err)
	p, err := f.authority.CreateParent(f.ctx, ports.ParentAdmission{Definition: definition, Request: ports.RequestIntent{Caller: caller, Operation: ports.OpSubmit, Key: "member-switch", Digest: definition.Digest}, Origin: ports.SubmissionOrigin{Kind: "codex", SessionID: pointer(session)}})
	must(t, err)
	f.parentID = p.Task.ID
	f.queries.Auth = host.LocalTrust{Rows: f.store, Repos: f.queries.Repos, Parents: f.authority}
	f.queries.Parent = &application.ParentCommands{Service: parent.Service{Authority: f.authority, Auth: f.queries.Auth}}
	f.queries.Git = f.repoGit
	f.app.Locks = f.executor.Locks
	f.app.Worktrees = f.repoGit
	f.app.Launcher = f.engine.Backend.(parent.LocalBackend).Launcher
	f.app.Preflight = func(context.Context, ports.FrozenSpec) error { return nil }
	f.executor.Workers[ports.ProviderClaude] = workflowFixtureWorker(func(ctx context.Context, req ports.WorkerRequest) (ports.WorkerResult, error) {
		if strings.Contains(req.Prompt, "Selected predecessor evidence") != (*req.Dispatch.Run.Task.Generation == 1) {
			t.Fatal("missing historical handoff")
		}
		return f.worker.RunWorker(ctx, req)
	})
	f.executor.Workers[ports.ProviderCodex] = workflowFixtureWorker(func(ctx context.Context, req ports.WorkerRequest) (ports.WorkerResult, error) {
		if req.Dispatch.Run.Task.ChildName == "a" {
			return ports.WorkerResult{Status: ports.WorkerBlocked, Reported: true, Summary: "blocked", Blocker: "missing fixture", NextStep: "inspect"}, nil
		}
		return f.worker.RunWorker(ctx, req)
	})
	f.executor.EffectAuthority = f.authority.SuccessorBudgets()
	f.executor.RecheckExecutionGrant = f.queries.RecheckExecutionGrant
	f.executor.SuccessorMaterial = f.queries.SuccessorMaterial
	f.tick(t)
	for _, launch := range f.launched {
		row, e := f.store.Run(f.ctx, launch.RunID)
		must(t, e)
		identity, e := f.process.Identify(f.ctx, os.Getpid())
		must(t, e)
		launch.LaunchToken = contract.SHA256([]byte(launch.RunID))
		must(t, f.store.ReserveRunLaunch(f.ctx, ports.LaunchIntent{Run: row.Binding, Spec: launch.Frozen.Digest, Token: launch.LaunchToken, Launcher: identity}))
		must(t, f.store.MarkRunStarted(f.ctx, ports.RunClaim{TaskID: launch.Task.ID, RunID: launch.RunID, LaunchToken: launch.LaunchToken, Identity: identity}))
		must(t, f.executor.Execute(f.ctx, launch))
	}
	before := f.tick(t)
	if before.Children[0].State != "blocked" || before.Children[1].State != "passed" {
		t.Fatalf("states %s %s", before.Children[0].State, before.Children[1].State)
	}
	if stopped {
		must(t, f.engine.RequestStop(f.ctx, f.parentID))
		before = f.tick(t)
		if !before.Stop || before.Status != "stopped" {
			t.Fatalf("stop not settled %s", before.Status)
		}
	}
	f.process.disposition = ports.ProcessAbsent
	req := task.SuccessorRequest{Task: f.parentID, Child: before.Children[0].Task.ID, Agent: ports.JSONDocument(`{"kind":"claude"}`)}
	result, err := f.queries.Successor(f.ctx, caller, "preview", req)
	must(t, err)
	preview := result.(task.SuccessorPreview)
	if !slices.Equal(preview.Impact.Invalidated, []string{"a", "join", parent.Final}) {
		t.Fatalf("impact %+v", preview.Impact)
	}
	if len(preview.HandoffOptions) == 0 {
		t.Fatal("missing handoff options")
	}
	for _, ref := range preview.HandoffOptions {
		req.HandoffRefs = append(req.HandoffRefs, task.HandoffRef{Ref: ref, Recipient: "author"})
	}
	result, err = f.queries.Successor(f.ctx, caller, "preview", req)
	must(t, err)
	preview = result.(task.SuccessorPreview)
	req.Expected = &preview.Expected
	req.Request = "switch-a"
	stale := preview.Expected
	stale.Impact = contract.SHA256([]byte("stale"))
	bad := req
	bad.Expected = &stale
	if _, err = f.queries.Successor(f.ctx, caller, "create", bad); !ports.Is(err, ports.ErrStaleRequest) {
		t.Fatalf("stale: %v", err)
	}
	result, err = f.queries.Successor(f.ctx, caller, "create", req)
	must(t, err)
	receipt := result.(parent.MemberReceipt)
	replay, err := f.queries.Successor(f.ctx, caller, "create", req)
	must(t, err)
	if !reflect.DeepEqual(result, replay) {
		t.Fatal("different receipt")
	}
	after, err := f.authority.Parent(f.ctx, f.parentID)
	must(t, err)
	if len(after.Graph) != 1 || after.Children[0].Generation != 1 || after.Children[0].Task.ID != req.Child || after.Children[2].Generation != 1 || after.Final.Generation != 1 || !reflect.DeepEqual(after.Children[1], before.Children[1]) {
		t.Fatalf("incorrect rebuild %v %v %v", after.Children[0].Generation, after.Children[2].Generation, after.Final.Generation)
	}
	if stopped {
		if !after.Stop || after.Status != "stopped" || after.Epoch != before.Epoch {
			t.Fatal("lost STOP")
		}
		if err = f.engine.ControlLocal(f.ctx, f.parentID, parent.Control{Kind: ports.CommandResume, Fence: ports.ParentFence{ChildName: "a"}}); !ports.Is(err, ports.ErrStopped) {
			t.Fatalf("member resume cleared STOP: %v", err)
		}
		must(t, f.engine.ControlLocal(f.ctx, f.parentID, parent.Control{Kind: ports.CommandResume}))
	}
	f.process.disposition = ports.ProcessLive
	backend := f.engine.Backend.(parent.LocalBackend)
	backend.Runtime = historicalChildRuntime{ChildRuntime: &host.RuntimeHost{App: f.app, Queries: f.queries}, store: f.store}
	ledger := f.authority.SuccessorBudgets()
	backend.Launcher = memberLauncher{authority: ledger, launchFunc: launchFunc{launch: func(ctx context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
		row, e := f.store.Run(ctx, p.RunID)
		must(t, e)
		if p.Task.ID == req.Child {
			if row.Preparation == nil || row.Preparation.Admission == nil || row.Preparation.Admission.Group != receipt.Group {
				t.Fatal("missing admission")
			}
			identity, e := f.process.Identify(ctx, os.Getpid())
			must(t, e)
			p.LaunchToken = contract.SHA256([]byte(p.RunID))
			must(t, f.store.ReserveRunLaunch(ctx, ports.LaunchIntent{Run: row.Binding, Spec: p.Frozen.Digest, Token: p.LaunchToken, Launcher: identity}))
			must(t, f.store.MarkRunStarted(ctx, ports.RunClaim{TaskID: p.Task.ID, RunID: p.RunID, LaunchToken: p.LaunchToken, Identity: identity}))
			l := runtime.Launcher{Rows: f.store, Runs: f.store, EffectAuthority: ledger}
			must(t, l.ConfirmPreparation(ctx, p.Task.ID, p.RunID, identity, row.Preparation.Admission))
		}
		f.launched = append(f.launched, p)
		return ports.LaunchReceipt{State: ports.EffectApplied}, nil
	}}}
	f.engine.Backend = backend
	runGraph := func() {
		for _, want := range []string{"a", "join", parent.Final} {
			count := len(f.launched)
			var next ports.ParentSnapshot
			for i := 0; i < 4 && len(f.launched) == count; i++ {
				next = f.tick(t)
			}
			if len(f.launched) != count+1 || f.launched[count].Task.ChildName != want {
				t.Fatalf("missing %s in %s (%s %s %s) %s", want, next.Status, next.Children[0].State, next.Children[2].State, next.Final.State, next.Children[0].Document)
			}
			must(t, f.executor.Execute(f.ctx, f.launched[count]))
		}
	}
	runGraph()
	final := f.tick(t)
	if final.Status != "completed" || !slices.Equal(f.worker.calls, []string{"b", "a", "join"}) {
		t.Fatalf("status=%s calls=%v", final.Status, f.worker.calls)
	}
	if !stopped {
		must(t, f.engine.ControlLocal(f.ctx, f.parentID, parent.Control{Kind: ports.CommandResume, Fence: ports.ParentFence{ChildName: "a"}}))
		runGraph()
		rebuilt := f.tick(t)
		if rebuilt.Status != "completed" || rebuilt.Children[0].Generation != 2 || rebuilt.Children[1].Generation != 0 || rebuilt.Final.Generation != 2 {
			t.Fatal("ordinary rebuild lost graph or sibling")
		}
	}
}
