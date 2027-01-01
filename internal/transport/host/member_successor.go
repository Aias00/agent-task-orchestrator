package host

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

func (q *LocalQueries) memberPolicy(c ports.Caller, b ports.TaskBinding, site ports.ExecutionSite) (ports.SHA256, error) {
	return task.EvidenceDigest("member_successor_policy/v1", []any{c.Principal, c.Authority, b, site, q.App.ActionPolicy.Decide(ports.PolicyTaskAdmission)})
}

func (q *LocalQueries) memberSuccessor(ctx context.Context, c ports.Caller, action string, r task.SuccessorRequest) (any, error) {
	unsupported := contract.Error(ports.ErrUnsupportedCapability, &r.Task)
	if q.Parent == nil {
		return nil, unsupported
	}
	store, ok := q.Parent.Service.Authority.(*sqlite.Parents)
	if !ok {
		return nil, unsupported
	}
	if action == "create" {
		if err := q.authorize(ctx, c, ports.OpResume, &ports.TaskTarget{TaskID: r.Task}, nil); err != nil {
			return nil, err
		}
		lease, err := store.AcquireParentLease(ctx, r.Task, true)
		if err != nil {
			return nil, err
		}
		defer lease.Release()
	}
	var source sqlite.TakeoverRead
	backend := parent.MemberBackend{Authority: store, Auth: q.Auth, View: func(b ports.TaskBinding, obs task.StallObservation) (ports.EvidenceView, error) {
		return presentation.StallView(b, obs, nil)
	}}
	backend.Read = func(ctx context.Context, p ports.ParentSnapshot, b ports.TaskBinding, change contract.SuccessorChange) (out parent.MemberRead, err error) {
		if err = q.App.ActionPolicy.Require(ports.PolicyTaskAdmission, &r.Task); err != nil {
			return out, err
		}
		source, err = q.Store.ReadTakeoverSource(ctx, b)
		if err != nil {
			return out, err
		}
		if err = q.checkSuccessorExit(ctx, source); err != nil {
			return out, err
		}
		obs, err := q.stallObservation(ctx, b, nil)
		if err != nil {
			return out, err
		}
		if obs.Facts.Binding.Revision == nil || !reflect.DeepEqual(stallFence(obs), source.Snapshot.Version) {
			return out, contract.Error(ports.ErrStaleRequest, &b.ID)
		}
		loc := source.Evidence.Location
		snapshot, err := store.MemberBudget(ctx, loc)
		if err != nil {
			return out, err
		}
		if snapshot == nil {
			if parent.LatestMemberHead(p, b.ChildName) != nil {
				return out, contract.Error(ports.ErrBindingChanged, &b.ID)
			}
			h, err := q.Store.ReadBudgetHistory(ctx, ports.BudgetHead{Location: loc, Contract: source.Task.Spec.Digest, Fence: 1}, source.Snapshot.Version)
			if err != nil {
				return out, err
			}
			out.Seed = &h
			out.Snapshot, err = sqlite.PreviewBudget(ctx, h)
			if err != nil {
				return out, err
			}
		} else {
			out.Snapshot = *snapshot
		}
		policy, err := q.memberPolicy(c, b, loc.Site)
		if err != nil {
			return out, err
		}
		out.Select = func(read *task.StandaloneSuccessorRead, w task.SuccessorWitness) error {
			return q.selectHandoff(ctx, c, read, w, r.HandoffRefs)
		}
		out.Deliverable = deliverable
		out.Policy = policy
		out.Record, out.Observation, out.Evidence = source.Task, obs, source.Evidence
		out.Access = successorAccess{target: b, site: loc.Site, principal: c.Principal, history: source.Inventory, policy: policy, lineage: source.Evidence.Version.History, validate: q.App.Preflight}
		return out, nil
	}
	backend.Commit = func(ctx context.Context, m ports.ParentTransition, t task.FrozenTransfer, seed *ports.BudgetHistory) error {
		return store.CommitMemberSuccessor(ctx, q.Store, source, m, t, seed)
	}
	return backend.Successor(ctx, c, action, r)
}

func (q *LocalQueries) RecheckMemberGrant(ctx context.Context, run ports.BudgetRun, stage ports.BudgetStage, member string, config ports.SHA256) error {
	_, err := q.memberInvocation(ctx, run, stage, member, config)
	return err
}

func (q *LocalQueries) memberInvocation(ctx context.Context, run ports.BudgetRun, stage ports.BudgetStage, member string, config ports.SHA256) ([]task.AttachmentItem, error) {
	ctx = WithoutExecutionReplicas(ctx)
	loc := run.Head.Location
	bad := contract.Error(ports.ErrBindingChanged, &loc.Local)
	if q.Parent == nil || loc.Key.Parent == "" || loc.Site.Authority != ports.LocalAuthority {
		return nil, bad
	}
	store, ok := q.Parent.Service.Authority.(*sqlite.Parents)
	if !ok {
		return nil, bad
	}
	if err := q.App.ActionPolicy.Require(ports.PolicyTaskAdmission, &loc.Local); err != nil {
		return nil, err
	}
	prior, seal, err := store.MemberGrant(ctx, run)
	if err != nil {
		return nil, err
	}
	p, err := store.Parent(ctx, loc.Key.Parent)
	if err != nil {
		return nil, err
	}
	c := auth.LocalCaller()
	if p.Stop || p.Task.Owner != c.Principal || prior.Operator != c.Principal || prior.Subject.ID != loc.Key.Task || prior.Subject.ChildName != loc.Key.Child {
		return nil, bad
	}
	var b ports.TaskBinding
	for _, ch := range p.Children {
		if ch.Task.ID == loc.Key.Task && ch.Generation == loc.Key.Generation {
			b = ch.Task
			break
		}
	}
	if b.ID == "" {
		return nil, bad
	}
	if err = task.CheckSuccessorScope(ctx, q.Auth, c, b, prior.ReplacedReviewer); err != nil {
		return nil, err
	}
	policy, err := q.memberPolicy(c, prior.Subject, loc.Site)
	if err != nil {
		return nil, err
	}
	overlay := parent.LatestMemberHead(p, b.ChildName)
	if overlay == nil || policy != prior.Policy || overlay.Policy != policy || overlay.Difference != prior.Diff || overlay.Head.Location.Site != loc.Site || overlay.Head.Location.Key.Generation > loc.Key.Generation {
		return nil, bad
	}
	row, err := q.Store.Task(ctx, loc.Local)
	if err != nil {
		return nil, err
	}
	if row.Stop || row.Spec.Digest != run.Head.Contract || row.Spec.Repo.Key != b.Repository.Key {
		return nil, bad
	}
	effective := row.Spec
	effective.Reviewer = row.Reviewer
	if err = q.App.Preflight(ctx, effective); err != nil {
		return nil, err
	}
	ex, err := parent.Execution(p, b.ChildName, nil)
	if err != nil || ex.Frozen.Digest != run.Head.Contract || prior.Subject.Generation == nil || *prior.Subject.Generation+1 != overlay.Head.Location.Key.Generation || overlay.Head.Contract != prior.Author.Config {
		return nil, bad
	}
	grant := prior.Author
	slot := ports.ParticipantSlot{Role: "author", Config: overlay.Head.Contract}
	if stage == ports.BudgetReviewCall {
		if row.Reviewer == nil {
			return nil, bad
		}
		sha, err := successorReviewDigest(row.Reviewer, member, config)
		if err != nil {
			return nil, err
		}
		slot = ports.ParticipantSlot{Role: "reviewer", Member: member, Config: sha}
		i := slices.IndexFunc(prior.Reviewers, func(g ports.RoleGrant) bool { return g.ParticipantSlot == slot })
		if i < 0 {
			return nil, bad
		}
		grant = prior.Reviewers[i]
	} else if stage != ports.BudgetWorker || member != "" || config != row.Spec.Digest {
		return nil, bad
	}
	if grant != (ports.RoleGrant{ParticipantSlot: slot, Policy: policy, Site: loc.Site, Principal: c.Principal, Repository: b.Repository.Key}) {
		return nil, bad
	}
	if overlay.Head.Location.Key.Generation < loc.Key.Generation {
		return nil, nil
	}
	var source task.TakeoverSource
	digest, err := prior.Digest()
	if err != nil || seal.Digest != overlay.Source || json.Unmarshal(seal.Document, &source) != nil || source.Evidence.Identity != digest || source.Evidence.Policy != policy || !task.ExecutionSuccessor(source.Evidence.Location, loc) {
		return nil, bad
	}
	reader := q.handoffReader(c, prior.Subject)
	var items []task.AttachmentItem
	for _, sel := range source.Handoff {
		if sel.Recipient != grant.Recipient() || sel.Role != grant.Role {
			continue
		}
		if sel.Ref.Source != source.Evidence.Location || !slices.Contains(source.Evidence.References, sel.Ref) {
			return nil, bad
		}
		content, permission, leaf, err := reader.AuthorizedLeaf(ctx, loc, grant, sel)
		if err != nil {
			return nil, err
		}
		if content != sel.Ref.Content || permission != sel.Permission {
			return nil, bad
		}
		items = append(items, task.AttachmentItem{Ref: sel.Ref, Text: leaf, Projection: sel.Projection, Permission: permission})
	}
	return items, nil
}
