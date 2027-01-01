package postgres

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

type transferGrants struct {
	b      ports.TaskBinding
	site   ports.ExecutionSite
	policy ports.SHA256
}

func (f transferGrants) Authorize(_ context.Context, q ports.AuthorityRequest) (ports.AuthorizedScope, error) {
	scope := ports.ScopeControl
	if q.Operation == ports.OpEvidence {
		scope = ports.ScopeRead
	}
	return ports.AuthorizedScope{Scope: scope, Principal: q.Caller.Principal, Task: &f.b, Repo: &f.b.Repository, Node: f.b.Node}, nil
}

func (f transferGrants) History(context.Context, ports.TaskBinding, ports.SHA256) ([]ports.Participation, ports.SHA256, error) {
	return []ports.Participation{}, f.policy, nil
}

func (f transferGrants) Grant(_ context.Context, _ ports.TaskBinding, slot ports.ParticipantSlot) (ports.RoleGrant, error) {
	return ports.RoleGrant{ParticipantSlot: slot, Principal: "fixture", Policy: f.policy, Site: f.site, Repository: f.b.Repository.Key}, nil
}

func (f transferGrants) CheckPlacement(context.Context, ports.Caller, ports.TaskBinding, ports.FrozenSpec, ports.RoleGrant) (ports.SHA256, error) {
	return f.policy, nil
}

func TestStandaloneSuccessorTransaction(t *testing.T) {
	admin, ctx := testAuthority(t)
	applyProvisioningACL(t, ctx, admin)
	s := provisioningRole(t, ctx, admin, "ato_controller")
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	// testAuthority installs the schema as the fixture administrator.
	// The SECURITY DEFINER function must have the same owner as its
	// board tables, just as it does after a real migrator bootstrap.
	_, err := admin.Pool.Exec(ctx, "ALTER FUNCTION ato_cluster.record_board_phase() OWNER TO CURRENT_USER")
	check(err)
	a := fixtureAdmission("original", "task-00000000000000000000000000000001")
	a.Frozen.Placement.LocalTaskID = "task-00000000000000000000000000000002"
	raw, err := os.ReadFile("../../../../testdata/compat/core/spec-current.golden.json")
	check(err)
	obj, err := contract.ParseObject(raw, ports.ErrInvalidJSON)
	check(err)
	obj["repo"] = a.Task.Repository.Root
	obj["repo_key"] = string(a.Task.Repository.Key)
	obj["reviewer"] = nil
	doc, err := contract.Encode(obj)
	check(err)
	spec, err := contract.ReadFrozenTask(doc, contract.SHA256(doc), a.Task.Repository, "")
	check(err)
	a.Frozen.Spec = spec
	a.Frozen.RawSpec = spec.Document
	_, err = s.AdmitCommand(ctx, a)
	check(err)
	run := ports.RunID("run-00000000000000000000000000000001")
	_, err = s.Pool.Exec(ctx, `UPDATE ato_cluster.commands SET state='acknowledged' WHERE task_id=$1`, a.Task.ID)
	check(err)
	_, err = s.Pool.Exec(ctx, `UPDATE ato_cluster.tasks SET status='blocked',reserved=false,snapshot=jsonb_build_object('status','blocked','execution',jsonb_build_object('state','idle','verified',true,'run_id',$2::text)) WHERE task_id=$1`, a.Task.ID, run)
	check(err)
	row, err := s.ClusterTask(ctx, a.Task.ID)
	check(err)
	b := row.Task
	cursor, err := s.SuccessorCursor(ctx, b)
	check(err)
	loc, err := task.ExecutionLocation(b, "execution-db")
	check(err)
	h := contract.SHA256([]byte("evidence"))
	head := ports.BudgetHead{Location: loc, Fence: 1, Contract: spec.Digest}
	limits, err := task.SuccessorBudgetPolicy(spec, nil)
	check(err)
	policy, err := task.EvidenceDigest("budget_policy/v1", limits)
	check(err)
	event := ports.BudgetEvent{Step: ports.BudgetPrepare, Receipt: 1, Evidence: h, Run: ports.BudgetRun{Run: run, Head: head, Kind: ports.RunInitial, Owner: "owner", OwnerEpoch: 1}}
	history := ports.BudgetHistory{Source: head, Policy: limits, Runs: []ports.BudgetRunHistory{{Run: run, Prepared: 1, Settled: 3, Limits: policy, Spec: spec.Digest, Receipts: h, Stage: h, Events: []ports.BudgetEvent{event}}}}
	history.Digest, err = task.EvidenceDigest("budget_history/v1", []any{head, limits, history.Runs})
	check(err)
	tx, err := s.Pool.Begin(ctx)
	check(err)
	snapshot, err := s.BudgetQuery(ctx, tx).SeedBudget(history)
	check(tx.Rollback(ctx))
	check(err)
	c := ports.Caller{Authority: ports.ClusterAuthority, Principal: "fixture", Origin: ports.OriginCLI}
	grants := transferGrants{b: b, site: loc.Site, policy: h}
	old := ports.TaskRecord{Summary: ports.TaskSummary{Task: b, State: "blocked"}, Spec: spec}
	change := contract.SuccessorChange{Agent: json.RawMessage(`{"kind":"claude"}`)}
	w, err := task.FreezeSuccessor(ctx, grants, grants, c, b, old, change, h, h)
	check(err)
	participants, err := task.EvidenceDigest("successor_inventory/v1", []ports.Participation{})
	check(err)
	zero := ports.Revision(0)
	binding := task.StallBinding{Task: b.ID, Run: run, Base: spec.Base, Revision: &zero, InputRevision: &zero, InputDigest: contract.SHA256([]byte("[]"))}
	v := task.SourceVersion{LastEvent: 3, Run: h, Stage: h, Decisions: h, Checks: h, Reviews: h, History: h, Budget: snapshot.Cursor, Idle: h, JournalCursor: 1, Placement: h}
	ref := task.SourceRef{Source: loc, Run: run, Event: 3, Kind: "blocker", Field: "message", Content: h, Redaction: 1}
	evidence := task.TakeoverEvidence{Location: loc, Binding: binding, State: "blocked", Version: v, Spec: spec.Digest, Policy: h, Identity: w.Digest, Participants: participants, Materials: binding.InputDigest, References: []task.SourceRef{ref}, NoDispatchProof: 3, AbsenceProof: 3, AbsenceReason: "before_snapshot", ProductStatus: "absent"}
	public := map[string]any{"binding": binding, "state": "blocked"}
	view, err := json.Marshal(map[string]any{"stall_diagnosis": public, "takeover_brief": public, "exportable": true})
	check(err)
	seal, err := task.BindSource(task.StallFacts{StallEvidence: task.StallEvidence{Binding: binding, State: "blocked"}}, evidence, ports.EvidenceView{Target: b, Section: ports.EvidenceStallDiagnosis, Document: view}, nil)
	check(err)
	req := ports.RequestIntent{Caller: c, Operation: "successor_create", Key: "replace", TaskID: &b.ID, Digest: h}
	frozen := task.FrozenTransfer{Intent: h, Preview: seal, Current: seal, Witness: w, Change: change, Old: old, ExpectedVersion: snapshot.Version}
	x := task.ClusterTransfer{Request: req, Frozen: frozen, Cursor: cursor, Head: head, Seed: &history}
	stale := x
	stale.Frozen.ExpectedVersion++
	if _, err = s.CommitStandaloneSuccessor(ctx, stale); !ports.Is(err, ports.ErrStaleRequest) {
		t.Fatalf("stale version: %v", err)
	}
	var count int
	check(s.Pool.QueryRow(ctx, "SELECT (SELECT count(*) FROM ato_cluster.tasks)+(SELECT count(*) FROM ato_cluster.budget_group)").Scan(&count))
	if count != 1 {
		t.Fatal("failed transfer retained target or ledger")
	}
	receipt, err := s.CommitStandaloneSuccessor(ctx, x)
	check(err)
	repeat, err := s.CommitStandaloneSuccessor(ctx, x)
	check(err)
	lookup, err := s.ClusterSuccessorReceipt(ctx, c, req.Key)
	check(err)
	if receipt != repeat || repeat != lookup || receipt.Group != snapshot.Group || receipt.Version != snapshot.Version+1 {
		t.Fatal("inconsistent successor receipt")
	}
	if _, err = s.ClusterSuccessorReceipt(ctx, ports.Caller{Principal: "other"}, req.Key); !ports.Is(err, ports.ErrNotFound) {
		t.Fatal("lookup crossed principals", err)
	}
	if _, err = s.SuccessorCursor(ctx, b); !ports.Is(err, ports.ErrBindingChanged) {
		t.Fatal("old source not fenced", err)
	}
	command, err := s.PendingCommand(ctx, receipt.Target)
	check(err)
	if command == nil || command.ID != receipt.Command {
		t.Fatal("missing command")
	}
	cmdDigest, err := contract.ClusterCommandDigest(command.TaskID, string(command.Kind), command.Version, command.Payload)
	check(err)
	var submit task.SuccessorSubmit
	check(json.Unmarshal(command.Payload, &submit))
	if cmdDigest != command.Digest || submit.Run != receipt.Run || submit.Head.Location.Key.Task != receipt.Target {
		t.Fatal("command not bound to receipt")
	}
	target, err := s.ClusterTask(ctx, receipt.Target)
	check(err)
	snap, prior, err := s.SuccessorHead(ctx, target.Task)
	check(err)
	if snap == nil || snap.Head != submit.Head || prior.Operator != c.Principal {
		t.Fatal("lost source identity")
	}
}
