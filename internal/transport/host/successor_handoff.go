package host

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

func deliverable(ref task.SourceRef) bool {
	switch ref.Kind {
	case "blocker", "failed_criterion", "failed_command", "diff_ref", "handoff":
		return true
	}
	return false
}

func (q *LocalQueries) handoffReader(c ports.Caller, origin ports.TaskBinding) sqlite.HandoffAccess {
	return sqlite.HandoffAccess{Store: q.Store, Origin: origin, Policy: func(ctx context.Context, target ports.ExecutionLocation, g ports.RoleGrant, sel task.HandoffSelection, leaf string) (ports.SHA256, string, error) {
		if err := q.authorize(ctx, c, ports.OpEvidence, &ports.TaskTarget{TaskID: origin.ID}, nil); err != nil {
			return "", "", err
		}
		if !deliverable(sel.Ref) || g.Principal != c.Principal || g.Repository != origin.Repository.Key || sel.ApprovedBy != c.Principal || g.Site != target.Site {
			return "", "", contract.Error(ports.ErrForbidden, nil)
		}
		if !q.handoffAllowed(ctx, leaf) {
			return "", "", contract.Error(ports.ErrForbidden, nil)
		}
		perm, err := task.EvidenceDigest("successor_leaf/v1", []any{origin, sel.Ref, g, c.Principal})
		return perm, leaf, err
	}}
}

func (q *LocalQueries) selectHandoff(ctx context.Context, c ports.Caller, read *task.StandaloneSuccessorRead, w task.SuccessorWitness, refs []task.HandoffRef) error {
	origin := read.Record.Summary.Task
	reader := q.handoffReader(c, origin)
	grants := map[string]ports.RoleGrant{w.Author.Recipient(): w.Author}
	for _, g := range w.Reviewers {
		grants[g.Recipient()] = g
	}
	seen := make(map[task.HandoffRef]bool)
	for _, item := range refs {
		g, ok := grants[item.Recipient]
		if !ok || !slices.Contains(read.Evidence.References, item.Ref) || !deliverable(item.Ref) || seen[item] {
			return contract.Error(ports.ErrInvalidEvidence, nil)
		}
		seen[item] = true
		sel := task.HandoffSelection{Ref: item.Ref, ApprovedBy: c.Principal, Recipient: item.Recipient, Role: g.Role}
		_, perm, leaf, err := reader.ProjectLeaf(ctx, g, sel)
		if err != nil {
			return err
		}
		sel.Permission = perm
		sel.Projection = contract.SHA256([]byte(leaf))
		read.Selections = append(read.Selections, sel)
	}
	return nil
}

func (q *LocalQueries) successorLeaves(ctx context.Context, c ports.Caller, access successorAccess, run ports.BudgetRun, w task.SuccessorWitness, g ports.RoleGrant) ([]task.AttachmentItem, error) {
	if err := w.RecheckInvocation(ctx, q.Auth, access, c, g); err != nil {
		return nil, err
	}
	seal, intent, err := q.Store.SuccessorSeal(ctx, run)
	if err != nil {
		return nil, err
	}
	var source task.TakeoverSource
	if json.Unmarshal(seal.Document, &source) != nil || source.Evidence.Identity != w.Digest {
		return nil, contract.Error(ports.ErrStateCorrupt, nil)
	}
	if len(source.Handoff) == 0 {
		return nil, nil
	}
	reader := q.handoffReader(c, access.target)
	bound, err := task.BindHandoff(ctx, reader, seal, g, run.Head.Location, w, intent)
	if err != nil {
		return nil, err
	}
	return task.DeliverHandoff(ctx, reader, seal, g, run.Head.Location, w, intent, bound)
}

func (q *LocalQueries) SuccessorMaterial(ctx context.Context, run ports.BudgetRun, stage ports.BudgetStage, member string, config ports.SHA256) (ports.JSONDocument, error) {
	var items []task.AttachmentItem
	var err error
	switch {
	case run.Head.Location.Site.Authority == ports.ClusterAuthority:
		items, err = q.clusterMaterial(ctx, run, stage, member, config)
	case run.Head.Location.Key.Parent != "":
		items, err = q.memberInvocation(ctx, run, stage, member, config)
	default:
		items, err = q.standaloneInvocation(ctx, run, stage, member, config)
	}
	if err != nil || len(items) == 0 {
		return nil, err
	}
	type evidence struct {
		Kind, Field, Text string
		Digest            ports.SHA256
	}
	var approved []evidence
	for _, item := range items {
		approved = append(approved, evidence{item.Ref.Kind, item.Ref.Field, item.Text, item.Ref.Content})
	}
	return json.Marshal(approved)
}

func (q *LocalQueries) handoffAllowed(ctx context.Context, leaf string) bool {
	if q.rejectNodeHandoff != nil && q.rejectNodeHandoff([]byte(leaf)) || q.App != nil && q.App.RejectMaterial != nil && q.App.RejectMaterial([]byte(leaf)) {
		return false
	}
	var tokens []string
	if cfg, ok := auth.ConfigFromContext(ctx); ok {
		tokens = cfg.ProtectedTokens()
	}
	obs := task.StallObservation{Goal: leaf}
	presentation.SanitizeStall(&obs, tokens...)
	return leaf != "" && obs.Goal == leaf && leaf != "[redacted]"
}
