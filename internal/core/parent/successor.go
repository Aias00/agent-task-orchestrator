package parent

import (
	"context"
	"reflect"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

// MemberRead is assembled by the execution authority, never decoded from a
// client request. The graph is joined only after the run has been checked.
type MemberRead struct {
	Select      func(*task.StandaloneSuccessorRead, task.SuccessorWitness) error
	Deliverable func(task.SourceRef) bool
	Record      ports.TaskRecord
	Observation task.StallObservation
	Evidence    task.TakeoverEvidence
	Snapshot    ports.BudgetSnapshot
	Seed        *ports.BudgetHistory
	Access      ports.SuccessorAccess
	Policy      ports.SHA256
}

type MemberReceipt struct {
	Parent     ports.TaskID       `json:"task_id"`
	Child      ports.TaskID       `json:"child_task_id"`
	Generation ports.Generation   `json:"generation"`
	Impact     ports.GraphReceipt `json:"impact"`
	Source     ports.SHA256       `json:"takeover_source_sha256"`
	Group      ports.SHA256       `json:"budget_group_id"`
	Version    int64              `json:"budget_version"`
}

func memberReceipt(rev ports.GraphRevision) MemberReceipt {
	d := rev.Successor
	return MemberReceipt{rev.Request.Target.TaskID, *rev.Request.Target.ChildTaskID, d.Head.Location.Key.Generation, rev.Receipt, d.Source, d.Group, d.Version}
}

type MemberBackend struct {
	Authority ports.ParentAuthority
	Auth      ports.Authorizer
	Lease     *ports.TaskLease
	Read      func(context.Context, ports.ParentSnapshot, ports.TaskBinding, contract.SuccessorChange) (MemberRead, error)
	View      func(ports.TaskBinding, task.StallObservation) (ports.EvidenceView, error)
	Commit    func(context.Context, ports.ParentTransition, task.FrozenTransfer, *ports.BudgetHistory) error
}

func (a MemberBackend) Successor(ctx context.Context, caller ports.Caller, action string, r task.SuccessorRequest) (any, error) {
	bad := contract.Error(ports.ErrBindingChanged, &r.Task)
	if !contract.ValidID(string(r.Child), "task") || r.Task == r.Child {
		return nil, contract.Error(ports.ErrUsage, &r.Task)
	}
	for _, id := range []ports.TaskID{r.Task, r.Child} {
		scope, err := a.Auth.Authorize(ctx, ports.AuthorityRequest{Caller: caller, Operation: ports.OpEvidence, Task: &ports.TaskTarget{TaskID: id}})
		if err != nil {
			return nil, err
		}
		if scope.Task == nil || scope.Task.ID != id || scope.Principal != caller.Principal || scope.Task.Owner != caller.Principal || scope.Scope != ports.ScopeRead {
			return nil, contract.Error(ports.ErrForbidden, &r.Task)
		}
	}
	p, err := a.Authority.Parent(ctx, r.Task)
	if err != nil {
		return nil, err
	}
	b, err := a.Authority.ResolveMember(ctx, r.Child)
	if err != nil {
		return nil, err
	}
	if p.Mirror || p.Task.ID != r.Task || p.Task.Owner != caller.Principal || b == nil || b.Kind != ports.ChildTask || b.ID != r.Child || !ports.Equal(b.ParentID, &r.Task) {
		return nil, bad
	}
	c, err := load(p, a.Lease)
	if err != nil {
		return nil, err
	}
	name := b.ChildName
	ch := c.child(name)
	if !reflect.DeepEqual(ch.Task, *b) {
		return nil, bad
	}
	intent, err := task.EvidenceDigest("member_successor_request/v1", []any{caller.Authority, caller.Principal, r.Task, r.Request})
	if err != nil {
		return nil, err
	}
	args, err := task.EvidenceDigest("member_successor_args/v1", r)
	if err != nil {
		return nil, err
	}
	affected := c.descendants(name)
	if action != "preview" {
		for _, rev := range p.Graph {
			if rev.Successor == nil || rev.Successor.Intent != intent {
				continue
			}
			if rev.Actor != caller.Principal || rev.Receipt.Child != name || action == "create" && args != rev.Successor.Arguments {
				return nil, contract.Error(ports.ErrRequestConflict, &r.Task)
			}
			if err = authorizeImpact(ctx, a.Auth, caller, c, rev.Receipt.Invalidated, action == "create"); err != nil {
				return nil, err
			}
			return memberReceipt(rev), nil
		}
		if action == "lookup" {
			return nil, contract.Error(ports.ErrNotFound, &r.Task)
		}
	}
	if err = authorizeImpact(ctx, a.Auth, caller, c, affected, true); err != nil {
		return nil, err
	}
	if p.Stop && p.Status != "stopped" || c.hasCurrentCleanup() {
		return nil, contract.Error(ports.ErrCleanupBlocked, &r.Task)
	}
	if ch.State != "blocked" && !(ch.State == "stopped" && p.Stop) || ch.RunID == nil || ch.Manifest == nil || p.Status == "completed" || p.Status == "notifying" || len(p.Graph) >= 256 {
		return nil, contract.Error(ports.ErrNotResumable, &r.Child)
	}
	receipt, err := c.memberImpact(name, affected)
	if err != nil {
		return nil, err
	}
	change := contract.SuccessorChange{Agent: r.Agent, Reviewer: r.Reviewer}
	read, err := a.Read(ctx, p, *b, change)
	if err != nil {
		return nil, err
	}
	obs, e, snap := read.Observation, read.Evidence, read.Snapshot
	if err = task.CheckTransferBudget(snap); err != nil {
		return nil, err
	}
	if (LatestMemberHead(p, name) == nil) != (read.Seed != nil) {
		return nil, bad
	}
	ex, err := c.execution(name)
	if err != nil {
		return nil, err
	}
	if e.Binding.InputRevision == nil || *e.Binding.InputRevision != ch.Input.Stored {
		return nil, contract.Error(ports.ErrInputPending, &r.Child)
	}
	if ex.Frozen.Digest != read.Record.Spec.Digest || e.Location != snap.Head.Location || snap.Head.Contract != e.Spec || snap.Open != 0 || snap.Uncertain != 0 ||
		e.Binding.Run != *ch.RunID || e.Binding.Child != r.Child || e.Binding.Task != r.Task || !ports.Equal(e.Binding.Generation, &ch.Generation) || e.State != ports.TaskState(ch.State) {
		return nil, bad
	}
	obs.Facts.Binding = e.Binding
	g := StallGraphFacts(ctx, a.Auth, caller, p)
	g.JoinStallMember(&obs.Facts)
	if p.Stop && p.Status == "stopped" {
		obs.Facts.StopRequested = false
	}
	e.Binding = obs.Facts.Binding
	e.Version.Budget = snap.Cursor
	e.Version.GraphRevision = ports.Revision(len(p.Graph))
	e.Version.ControlEpoch = p.Epoch
	e.Version.Graph, err = task.EvidenceDigest("member_checkpoint/v1", []any{p.Definition.Digest, p.Document, p.Epoch, p.Stop})
	if err != nil {
		return nil, err
	}
	e.Version.Dependencies = receipt.Impact
	target := read.Record.Summary.Task
	view, err := a.View(target, obs)
	if err != nil {
		return nil, err
	}
	source := task.StandaloneSuccessorRead{Record: read.Record, Evidence: e, Facts: obs.Facts, Projection: view, Policy: read.Policy}
	if len(r.HandoffRefs) > 0 {
		if read.Select == nil {
			return nil, contract.Error(ports.ErrUnsupportedCapability, &r.Task)
		}
		w, err := task.FreezeSuccessor(ctx, a.Auth, read.Access, caller, target, read.Record, change, e.Version.History, read.Policy)
		if err != nil {
			return nil, err
		}
		if err = read.Select(&source, w); err != nil {
			return nil, err
		}
	}
	expected, seal, w, err := source.BindMember(ctx, a.Auth, read.Access, caller, change)
	if err != nil {
		return nil, err
	}
	expected.Child, expected.Generation, expected.GraphRevision, expected.Epoch, expected.Graph, expected.Impact = r.Child, ch.Generation, e.Version.GraphRevision, p.Epoch, e.Version.Graph, receipt.Impact
	if action == "preview" {
		out := task.SuccessorPreview{Expected: expected, BudgetVersion: snap.Version, Impact: &receipt}
		for _, ref := range e.References {
			if read.Deliverable != nil && read.Deliverable(ref) {
				out.HandoffOptions = append(out.HandoffOptions, ref)
			}
		}
		for _, field := range w.Contract.Changes {
			out.Fields = append(out.Fields, field.Path)
		}
		return out, nil
	}
	if action != "create" || r.Expected == nil || expected != *r.Expected {
		return nil, contract.Error(ports.ErrStaleRequest, &r.Task)
	}
	next := snap.Head
	next.Fence++
	next.Location.Key.Generation++
	next.Contract = w.Contract.Spec.Digest
	transfer := task.FrozenTransfer{Intent: intent, Current: seal, Preview: seal, Old: read.Record, Change: change, Witness: w, ExpectedVersion: snap.Version}
	ev := ports.BudgetEvent{Step: ports.BudgetAdvance, Receipt: e.Version.LastEvent + 1, Run: ports.BudgetRun{Head: snap.Head}, Next: &next}
	if w.Contract.Reviewer != nil {
		ev.NextReviewer = w.Contract.Reviewer.Digest
	}
	ev.Evidence, err = task.EvidenceDigest("execution_contract/v1", []any{intent, seal.Digest, w.Digest, w.Contract.DiffSHA, &next, snap.Version})
	if err != nil {
		return nil, err
	}
	transfer.Transfer = ev
	def := c.definitions[name]
	patch, err := contract.FreezeSuccessor(def.Spec, def.Spec.Reviewer, change, w.PolicySHA)
	if err != nil {
		return nil, err
	}
	rebased, err := contract.RebaseTask(patch.Spec, ex.Frozen.Base, ex.Frozen.BaseTree)
	if err != nil || rebased.Digest != next.Contract || !reflect.DeepEqual(patch.Reviewer, w.Contract.Reviewer) {
		return nil, bad
	}
	overlay := &ports.GraphSuccessor{Format: 1, Prior: snap.Head, Intent: intent, Arguments: args, Parent: p.Definition.Digest, Source: seal.Digest, Policy: w.PolicySHA, Difference: w.Contract.DiffSHA, Template: def.Spec.Digest, Replacement: patch.Spec.Digest, Agent: r.Agent, Reviewer: r.Reviewer, Head: next, Group: snap.Group, Version: snap.Version + 1}
	rev := ports.GraphRevision{Actor: caller.Principal, Key: ports.RequestKey(intent), Receipt: receipt, Successor: overlay, Request: ports.GraphRepair{Target: ports.TeamTaskTarget{TaskID: r.Task, ChildTaskID: &r.Child}, Expected: expected.GraphRevision, Epoch: p.Epoch, Generation: ch.Generation, Run: ch.RunID, Product: expected.Product, Reason: "member successor", Impact: receipt.Impact}}
	m, err := c.replaceMember(rev)
	if err != nil {
		return nil, err
	}
	if err = a.Commit(ctx, m, transfer, read.Seed); err != nil {
		return nil, err
	}
	return memberReceipt(rev), nil
}

func authorizeImpact(ctx context.Context, auth ports.Authorizer, caller ports.Caller, c *checkpoint, names []string, write bool) error {
	ops := []ports.Operation{ports.OpEvidence}
	if write {
		ops = append(ops, ports.OpResume)
	}
	for _, name := range names {
		ch := c.child(name)
		for _, op := range ops {
			scope, err := auth.Authorize(ctx, ports.AuthorityRequest{Caller: caller, Operation: op, Task: &ports.TaskTarget{TaskID: ch.Task.ID}})
			if err != nil {
				return err
			}
			if scope.Principal != caller.Principal || scope.Task == nil || scope.Task.ID != ch.Task.ID || !ports.Equal(scope.Task.ParentID, &c.snapshot.Task.ID) || scope.Task.Owner != caller.Principal || op == ports.OpEvidence && scope.Scope != ports.ScopeRead || op == ports.OpResume && scope.Scope != ports.ScopeControl {
				return contract.Error(ports.ErrForbidden, &ch.Task.ID)
			}
		}
	}
	return nil
}

// LatestMemberHead returns the last authorized binding of this logical node.
// Rebuilds keep its budget group isolated from siblings.
func LatestMemberHead(p ports.ParentSnapshot, name string) *ports.GraphSuccessor {
	for _, r := range slices.Backward(p.Graph) {
		if r.Successor != nil && r.Receipt.Child == name {
			return r.Successor
		}
	}
	return nil
}
