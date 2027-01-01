package cluster

import (
	"context"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

type standaloneAuthority interface {
	SuccessorCursor(context.Context, ports.TaskBinding) (ports.SHA256, error)
	SuccessorHead(context.Context, ports.TaskBinding) (*ports.BudgetSnapshot, task.SuccessorIdentity, error)
	ClusterSuccessorReceipt(context.Context, ports.Caller, ports.RequestKey) (task.ClusterSuccessorReceipt, error)
	CommitStandaloneSuccessor(context.Context, task.ClusterTransfer) (task.ClusterSuccessorReceipt, error)
}

func (s Service) Successor(ctx context.Context, c ports.Caller, action string, r task.SuccessorRequest) (any, error) {
	bad := contract.Error(ports.ErrUsage, nil)
	if !contract.ValidID(string(r.Task), "task") || r.Child != "" && !contract.ValidID(string(r.Child), "task") {
		return nil, bad
	}
	switch action {
	case "preview":
		if r.Expected != nil || r.Request != "" || r.Agent == nil {
			return nil, bad
		}
	case "create":
		if r.Expected == nil || r.Expected.Task != r.Task || r.Agent == nil || !contract.ValidRequestKey(string(r.Request)) {
			return nil, bad
		}
	case "lookup":
		if r.Expected != nil || r.Agent != nil || r.Reviewer != nil || len(r.HandoffRefs) != 0 || !contract.ValidRequestKey(string(r.Request)) {
			return nil, bad
		}
	default:
		return nil, bad
	}
	if r.Child != "" {
		return s.memberSuccessor(ctx, c, action, r)
	}
	store, ok := s.Authority.(standaloneAuthority)
	grants, enabled := s.Auth.(interface {
		SuccessorPolicy(context.Context, ports.PrincipalID, ports.TaskBinding, ports.ExecutionSite) (ports.SHA256, error)
	})
	if !ok || !enabled {
		return nil, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	scope, err := s.authorize(ctx, c, ports.OpEvidence, &ports.TaskTarget{TaskID: r.Task}, nil, nil)
	if err != nil {
		return nil, err
	}
	if scope.Task == nil || scope.Task.ID != r.Task || scope.Task.Kind != ports.StandaloneTask {
		return nil, contract.Error(ports.ErrParentTaskControl, &r.Task)
	}
	b := *scope.Task
	if action != "lookup" {
		if err = task.CheckSuccessorScope(ctx, s.Auth, c, b, r.Reviewer != nil); err != nil {
			return nil, err
		}
	}
	digest, err := task.EvidenceDigest("successor_args/v1", r)
	if err != nil {
		return nil, err
	}
	if action != "preview" {
		receipt, e := store.ClusterSuccessorReceipt(ctx, c, r.Request)
		if e == nil {
			if receipt.Source != r.Task || action == "create" && receipt.Digest != digest {
				return nil, contract.Error(ports.ErrRequestConflict, nil)
			}
			if _, e = s.authorize(ctx, c, ports.OpEvidence, &ports.TaskTarget{TaskID: receipt.Target}, nil, nil); e != nil {
				return nil, e
			}
			return receipt, nil
		}
		if action == "lookup" || !ports.Is(e, ports.ErrNotFound) {
			return nil, e
		}
	}
	if err = s.ActionPolicy.Require(ports.PolicyTaskAdmission, &b.ID); err != nil {
		return nil, err
	}
	cursor, err := store.SuccessorCursor(ctx, b)
	if err != nil {
		return nil, err
	}
	snap, prior, err := store.SuccessorHead(ctx, b)
	if err != nil {
		return nil, err
	}
	var head *ports.BudgetHead
	if snap != nil {
		head = &snap.Head
	}
	change := contract.SuccessorChange{Agent: r.Agent, Reviewer: r.Reviewer}
	src, err := s.readSuccessorNode(ctx, b, change, head, r.HandoffRefs...)
	if err != nil {
		return nil, err
	}
	if snap != nil {
		src.Snapshot = *snap
	}
	if err = task.CheckTransferBudget(src.Snapshot); err != nil {
		return nil, err
	}
	current, err := store.SuccessorCursor(ctx, b)
	if err != nil {
		return nil, err
	}
	if current != cursor {
		return nil, contract.Error(ports.ErrStaleRequest, &b.ID)
	}
	e := src.Evidence
	e.Version.Budget = src.Snapshot.Cursor
	e.Version.Placement, err = task.EvidenceDigest("cluster_standalone_placement/v1", []any{e.Version.Placement, cursor})
	if err != nil {
		return nil, err
	}
	policy, err := grants.SuccessorPolicy(ctx, c.Principal, b, e.Location.Site)
	if err != nil {
		return nil, err
	}
	history := append([]ports.Participation{}, prior.Inventory...)
	history = append(history, src.Inventory...)
	access := successorAccess{target: b, principal: c.Principal, site: e.Location.Site, policy: policy, lineage: e.Version.History, history: history, spec: src.Spec}
	view, err := successorView(b, src.Observation)
	if err != nil {
		return nil, err
	}
	read := task.StandaloneSuccessorRead{Record: src.Record, Facts: src.Observation.Facts, Evidence: e, Projection: view, Policy: policy}
	if len(r.HandoffRefs) != 0 {
		w, err := task.FreezeSuccessor(ctx, s.Auth, access, c, b, src.Record, change, e.Version.History, policy)
		if err != nil {
			return nil, err
		}
		read.Selections, err = clusterSelections(c, b, w, e, src.Projections, r.HandoffRefs)
		if err != nil {
			return nil, err
		}
	}
	if action == "preview" {
		expected, err := read.Preview(ctx, s.Auth, access, c, change)
		if err != nil {
			return nil, err
		}
		diff, err := contract.FreezeSuccessor(src.Record.Spec, src.Record.Reviewer, change, policy)
		if err != nil {
			return nil, err
		}
		out := task.SuccessorPreview{Expected: expected, BudgetVersion: src.Snapshot.Version}
		for _, field := range diff.Changes {
			out.Fields = append(out.Fields, field.Path)
		}
		for _, ref := range e.References {
			if clusterDeliverable(ref) {
				out.HandoffOptions = append(out.HandoffOptions, ref)
			}
		}
		return out, nil
	}
	seal, w, err := read.Confirm(ctx, s.Auth, access, c, change, *r.Expected)
	if err != nil {
		return nil, err
	}
	intent, err := task.EvidenceDigest("successor_request/v1", []any{c.Authority, c.Principal, r.Request})
	if err != nil {
		return nil, err
	}
	req := ports.RequestIntent{Caller: c, Operation: "successor_create", Key: r.Request, TaskID: &r.Task, Digest: digest}
	transfer := task.FrozenTransfer{Intent: intent, Current: seal, Preview: seal, Old: src.Record, Change: change, Witness: w, ExpectedVersion: src.Snapshot.Version}
	contract.NoteIntent(ctx, req)
	if err = contract.CheckWritePolicy(ctx); err != nil {
		return nil, err
	}
	return store.CommitStandaloneSuccessor(ctx, task.ClusterTransfer{Frozen: transfer, Request: req, Seed: src.Seed, Head: src.Snapshot.Head, Cursor: cursor})
}

func clusterDeliverable(ref task.SourceRef) bool {
	switch ref.Kind {
	case "blocker", "failed_criterion", "failed_command", "diff_ref", "handoff":
		return true
	}
	return false
}

func clusterSelections(c ports.Caller, b ports.TaskBinding, w task.SuccessorWitness, e task.TakeoverEvidence, projections []ports.SHA256, refs []task.HandoffRef) ([]task.HandoffSelection, error) {
	bad := contract.Error(ports.ErrInvalidEvidence, nil)
	if len(projections) != len(refs) {
		return nil, bad
	}
	grants := map[string]ports.RoleGrant{w.Author.Recipient(): w.Author}
	for _, g := range w.Reviewers {
		grants[g.Recipient()] = g
	}
	seen := make(map[task.HandoffRef]bool)
	var selections []task.HandoffSelection
	for i, item := range refs {
		g, ok := grants[item.Recipient]
		if !ok || !slices.Contains(e.References, item.Ref) || !clusterDeliverable(item.Ref) || seen[item] || !contract.ValidSHA(projections[i]) {
			return nil, bad
		}
		seen[item] = true
		perm, err := task.EvidenceDigest("successor_leaf/v1", []any{b, item.Ref, g, c.Principal})
		if err != nil {
			return nil, err
		}
		selections = append(selections, task.HandoffSelection{Ref: item.Ref, ApprovedBy: c.Principal, Recipient: item.Recipient, Role: g.Role, Projection: projections[i], Permission: perm})
	}
	return selections, nil
}
