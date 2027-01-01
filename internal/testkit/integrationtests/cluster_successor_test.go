package integrationtests

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
)

type clusterSuccessorLauncher struct {
	launchFunc
	ledger ports.BudgetAuthority
}

func (l clusterSuccessorLauncher) ExecutionBudgetAuthority() ports.BudgetAuthority { return l.ledger }

// Older nodes implement only the pre-transfer RPC surface.
type legacyTransferNode struct{ ports.NodeRPC }

func TestClusterStandaloneSuccessor(t *testing.T) {
	requireGitIntegration(t)
	pool, ctx := privatePostgres(t)
	f := newMaintenanceNode(t)
	codec := contract.Codec{Exec: platform.Executor{}, ATOHome: filepath.Join(f.root, "ato-state")}
	raw, err := contract.Encode(map[string]any{"schema_version": 1, "repo": f.repo.Alias, "base_ref": string(f.spec.Base), "worker_contract": map[string]any{
		"objective": "Exercise replacement", "scope": "test fixture", "authorization": "no publishing", "max_attempts": 3,
		"acceptance": []map[string]any{{"id": "review", "kind": "manual", "description": "look at fixture"}},
	}})
	must(t, err)
	f.spec, err = codec.NormalizeTask(ctx, ports.SpecNormalization{Repository: f.repo, Source: ports.SpecSource{RepoAlias: f.repo.Alias, RawSpec: raw}})
	must(t, err)
	a := publicationTestAuthority(t, ctx, pool, f, codec)
	local := f.node.Runtime.(cluster.LocalNodeRuntime)
	local.Git.CanonicalJSON = codec.CanonicalJSON
	local.GitAuthority = a
	grants := cluster.Grants{Authority: a, Principals: map[ports.PrincipalID]cluster.PrincipalGrant{"fixture": {Scopes: map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeControl: true}, Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{f.node.Binding.Node: {f.repo.Alias: true}}}}}
	ledger := successorProxy(t, a, grants, f.node.Binding)
	revoked := successorProxy(t, a, cluster.Grants{Authority: a}, f.node.Binding)
	calls := 0
	engine := &runtime.Executor{Rows: f.store, Runs: f.store, Material: f.store, Control: f.store, Verify: f.store, Proof: f.store, Worktrees: local.Git, Products: local.Git, Publication: f.store, Inspector: f.process, Locks: platform.Locks{}, Codec: codec, StateRoot: f.root, RuntimeRoot: filepath.Join(f.root, "runtime"), Workers: map[ports.ProviderKind]ports.WorkerAdapter{ports.ProviderCodex: fixtureWorkerFunc(func(req ports.WorkerRequest) ports.WorkerResult {
		calls++
		if strings.Contains(req.Prompt, "Selected predecessor evidence") != (calls == 2) {
			t.Error("incorrect evidence selection")
		}
		return ports.WorkerResult{Reported: true, Status: ports.WorkerBlocked, Blocker: "missing fixture detail", Summary: "blocked", NextStep: "check fixture"}
	})}}
	engine.Workers[ports.ProviderClaude] = engine.Workers[ports.ProviderCodex]
	engine.RecheckExecutionGrant = f.queries.RecheckExecutionGrant
	engine.SuccessorMaterial = f.queries.SuccessorMaterial
	engine.EffectAuthority = ledger
	f.app.Executor = engine
	f.app.NodeStore = true
	f.app.Preflight = func(context.Context, ports.FrozenSpec) error { return nil }
	local.Launcher = clusterSuccessorLauncher{ledger: ledger, launchFunc: launchFunc{launch: func(c context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
		f.launches = append(f.launches, p)
		row, e := f.store.Run(c, p.RunID)
		must(t, e)
		identity, e := f.process.Identify(c, os.Getpid())
		must(t, e)
		p.LaunchToken = contract.SHA256([]byte(p.RunID))
		must(t, f.store.ReserveRunLaunch(c, ports.LaunchIntent{Run: row.Binding, Spec: p.Frozen.Digest, Token: p.LaunchToken, Launcher: identity}))
		must(t, f.store.MarkRunStarted(c, ports.RunClaim{TaskID: p.Task.ID, RunID: p.RunID, LaunchToken: p.LaunchToken, Identity: identity}))
		if row.Preparation.Admission != nil {
			gate := runtime.Launcher{Rows: f.store, Runs: f.store, EffectAuthority: ledger}
			must(t, gate.ConfirmPreparation(c, p.Task.ID, p.RunID, identity, row.Preparation.Admission))
			r, e := f.store.PreparedBudgetRun(c, p.Task.ID, p.RunID)
			must(t, e)
			if _, e = revoked.CheckExecutionGrant(c, r, ports.BudgetWorker, "", r.Head.Contract); !ports.Is(e, ports.ErrForbidden) {
				t.Errorf("revoked operator accepted: %v", e)
			}
			if _, e = ledger.CheckExecutionGrant(c, r, ports.BudgetReviewCall, "", r.Head.Contract); !ports.Is(e, ports.ErrForbidden) {
				t.Errorf("author used as reviewer: %v", e)
			}
			wrong := r.Head.Location
			wrong.Local = taskOne
			if _, e = ledger.ReadBudget(c, wrong); !ports.Is(e, ports.ErrForbidden) {
				t.Errorf("foreign placement accepted: %v", e)
			}
		}
		must(t, engine.Execute(c, p))
		return ports.LaunchReceipt{State: ports.EffectApplied}, nil
	}}}
	f.node.Runtime, f.node.Authority = local, a
	original := f.task()
	original.RawSpec = raw
	caller := ports.Caller{Principal: "fixture", Authority: ports.ClusterAuthority, Origin: ports.OriginCLI}
	_, err = a.AdmitCommand(ctx, ports.ClusterAdmission{Kind: ports.CommandSubmit, Task: original.Task, Frozen: &original, Request: ports.RequestIntent{Operation: ports.OpSubmit, Key: "submit", Digest: contract.SHA256([]byte("submit")), Caller: caller}})
	must(t, err)
	tick := func(owner ports.OwnerID) {
		t.Helper()
		s := cluster.Scheduler{Authority: a, Nodes: f.rpc, Owner: owner, LeaseDuration: time.Minute, RPCTimeout: 30 * time.Second}
		worked, e := s.Tick(ctx)
		must(t, e)
		if !worked {
			t.Fatal("no claim")
		}
	}
	tick("initial")
	row, err := a.ClusterTask(ctx, taskOne)
	must(t, err)
	if calls != 1 || row.Status != "blocked" || row.Placement.Reserved {
		t.Fatalf("source not settled: calls=%d, state=%s reservation=%v", calls, row.Status, row.Placement.Reserved)
	}
	svc := cluster.Service{Authority: a, NodesRPC: f.rpc, Auth: grants, RPCTimeout: 30 * time.Second}
	req := task.SuccessorRequest{Task: taskOne, Agent: json.RawMessage(`{"kind":"claude"}`)}
	if _, e := svc.Successor(ctx, caller, "preview", req); !ports.Is(e, ports.ErrExecutionUnknown) {
		t.Fatal("live executor accepted", e)
	}
	f.process.disposition = ports.ProcessAbsent
	preview, err := svc.Successor(ctx, caller, "preview", req)
	must(t, err)
	pv := preview.(task.SuccessorPreview)
	if len(pv.HandoffOptions) == 0 {
		t.Fatal("missing handoff options")
	}
	req.HandoffRefs = []task.HandoffRef{{Recipient: "author", Ref: pv.HandoffOptions[0]}}
	preview, err = svc.Successor(ctx, caller, "preview", req)
	must(t, err)
	pv = preview.(task.SuccessorPreview)
	req.Expected = &pv.Expected
	req.Request = "transfer"
	before, err := a.SuccessorCursor(ctx, row.Task)
	must(t, err)
	old := svc
	old.NodesRPC = legacyTransferNode{f.rpc}
	if _, e := old.Successor(ctx, caller, "create", req); !ports.Is(e, ports.ErrUnsupportedCapability) {
		t.Fatal("legacy node accepted a transfer", e)
	}
	direct := local
	direct.Launcher = clusterSuccessorLauncher{}
	f.node.Runtime = direct
	if _, e := svc.Successor(ctx, caller, "create", req); !ports.Is(e, ports.ErrUnsupportedCapability) {
		t.Fatal("unconfigured direct node accepted a transfer", e)
	}
	f.node.Runtime = local
	afterRejected, err := a.SuccessorCursor(ctx, row.Task)
	must(t, err)
	var rows int
	must(t, pool.QueryRow(ctx, "SELECT (SELECT count(*) FROM ato_cluster.tasks)+(SELECT count(*) FROM ato_cluster.budget_group)").Scan(&rows))
	if afterRejected != before || rows != 1 || len(f.launches) != 1 {
		t.Fatal("a rejected transfer mutated the source or scheduled a target")
	}
	result, err := svc.Successor(ctx, caller, "create", req)
	must(t, err)
	receipt := result.(task.ClusterSuccessorReceipt)
	replay, err := svc.Successor(ctx, caller, "create", req)
	must(t, err)
	if receipt != replay.(task.ClusterSuccessorReceipt) {
		t.Fatal("replay changed receipt")
	}
	f.process.disposition = ports.ProcessLive
	tick("next")
	if len(f.launches) != 2 || f.launches[1].RunID != receipt.Run {
		t.Fatal("wrong launch count or run")
	}
	run, err := f.store.Run(ctx, receipt.Run)
	must(t, err)
	if run.Preparation == nil || run.Preparation.Admission == nil || run.Preparation.Admission.Group != receipt.Group || run.Preparation.Admission.Head.Location.Key.Task != receipt.Target {
		t.Fatal("launch missing budget binding")
	}
	if calls != 2 {
		t.Fatalf("worker calls %d, expected one invocation per generation", calls)
	}
	pending, err := f.store.PendingBudgetRuns(ctx, run.Preparation.Admission.Head.Location.Local)
	must(t, err)
	if len(pending) != 0 {
		t.Fatal("unfinished budget delivery")
	}
	after, err := ledger.ReadBudget(ctx, run.Preparation.Admission.Head.Location)
	must(t, err)
	if after.Group != receipt.Group || after.Open != 0 || after.Uncertain != 0 || after.Version <= receipt.Version {
		t.Fatalf("unexpected ledger version %d", after.Version)
	}

	// A second transfer uses the same group. Lose the first apply RPC after
	// the controller records dispatch_unknown but before the node sees it.
	f.process.disposition = ports.ProcessAbsent
	second := task.SuccessorRequest{Task: receipt.Target, Agent: json.RawMessage(`{"kind":"codex"}`)}
	preview, err = svc.Successor(ctx, caller, "preview", second)
	must(t, err)
	pv = preview.(task.SuccessorPreview)
	second.Expected = &pv.Expected
	second.Request = "transfer-again"
	result, err = svc.Successor(ctx, caller, "create", second)
	must(t, err)
	next := result.(task.ClusterSuccessorReceipt)
	if next.Group != receipt.Group || next.Version <= after.Version {
		t.Fatal("chain reset")
	}
	// Stop before the first node contact. Explicit resume must still use
	// the original intent and the inherited ledger.
	stopKey, resumeKey := ports.RequestKey("stop-before-start"), ports.RequestKey("resume-after-stop")
	_, err = svc.Stop(ctx, caller, ports.Mutation{Target: ports.TaskTarget{TaskID: next.Target}, Key: &stopKey})
	must(t, err)
	tick("before-start")
	if calls != 2 {
		t.Fatal("stop launched the successor")
	}
	_, err = svc.Resume(ctx, caller, ports.ResumeRequest{Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: next.Target}, Key: &resumeKey}})
	must(t, err)
	lease, err := a.ClaimTask(ctx, "lost-rpc", time.Minute)
	must(t, err)
	if lease == nil || lease.TaskID != next.Target {
		t.Fatal("missing reservation")
	}
	cmd, err := a.PendingCommand(ctx, next.Target)
	must(t, err)
	if cmd == nil || cmd.ID == next.Command || cmd.Kind != ports.CommandResume {
		t.Fatal("missing submission")
	}
	cmd.State = ports.CommandUnknown
	must(t, a.SettleCommand(ctx, ports.ClusterSettlement{Lease: *lease, Command: cmd}))
	must(t, a.ReleaseLease(ctx, *lease))
	f.process.disposition = ports.ProcessLive
	tick("restore")
	if calls != 3 || len(f.launches) != 3 || f.launches[2].RunID != next.Run {
		t.Fatal("interrupted submission not recovered once")
	}
}
