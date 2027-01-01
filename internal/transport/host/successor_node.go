package host

import (
	"context"
	"reflect"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
)

// ReadSuccessorNode runs under the node task lock. Only the authenticated
// controller receives this private record; no node response grants permissions.
func (h *RuntimeHost) ReadSuccessorNode(ctx context.Context, q cluster.SuccessorNodeRequest) (out cluster.SuccessorNodeRead, err error) {
	b := q.Target
	if h.Node == nil || b.Node == nil || *b.Node != *h.Node || b.LocalTaskID == nil {
		return out, contract.Error(ports.ErrBindingChanged, &b.ID)
	}
	store := h.Queries.Store
	site := store.TakeoverSite(*h.Node)
	read, err := store.ReadPlacedTakeoverSource(ctx, b, site)
	if err != nil {
		return out, err
	}
	if err = h.Queries.checkSuccessorExit(ctx, read); err != nil {
		return out, err
	}
	local := b
	local.ID = *b.LocalTaskID
	obs, err := h.Queries.stallObservation(ctx, local, nil)
	if err != nil {
		return out, err
	}
	if obs.Facts.Binding.Revision == nil || !reflect.DeepEqual(stallFence(obs), read.Snapshot.Version) {
		return out, contract.Error(ports.ErrStaleRequest, &b.ID)
	}
	if !obs.BindSource(local, b) {
		return out, contract.Error(ports.ErrBindingChanged, &b.ID)
	}
	obs.Facts.Binding = read.Evidence.Binding
	read.Task.Spec.Repo = b.Repository
	// Placement is validated against the derived contract. The controller
	// independently rebuilds it with its own current policy and grants.
	next, err := contract.FreezeSuccessor(read.Task.Spec, read.Task.Reviewer, q.Change, read.Evidence.Version.History)
	if err != nil {
		return out, err
	}
	if h.App.Preflight == nil {
		return out, contract.Error(ports.ErrUnsupportedCapability, &b.ID)
	}
	if next.Reviewer != nil {
		next.Spec.Reviewer = next.Reviewer
	}
	if err = h.App.Preflight(ctx, next.Spec); err != nil {
		return out, err
	}
	out = cluster.SuccessorNodeRead{Record: read.Task, Observation: obs, Evidence: read.Evidence, Inventory: read.Inventory, Spec: next.Spec.Digest}
	if q.Head == nil {
		head := ports.BudgetHead{Location: read.Evidence.Location, Contract: read.Task.Spec.Digest, Fence: 1}
		history, e := store.ReadBudgetHistory(ctx, head, read.Snapshot.Version)
		if e != nil {
			return out, e
		}
		out.Seed = &history
		out.Snapshot, err = sqlite.PreviewBudget(ctx, history)
		if err != nil {
			return out, err
		}
	} else {
		if q.Head.Location != read.Evidence.Location || q.Head.Contract != read.Task.Spec.Digest {
			return out, contract.Error(ports.ErrBindingChanged, &b.ID)
		}
		out.Snapshot.Head = *q.Head
	}
	for _, sel := range q.HandoffRefs {
		if !deliverable(sel.Ref) || !slices.Contains(read.Evidence.References, sel.Ref) {
			return out, contract.Error(ports.ErrInvalidEvidence, nil)
		}
		digest, err := store.ProjectTakeoverRef(ctx, b, site, sel.Ref, func(leaf string) bool { return h.Queries.handoffAllowed(ctx, leaf) })
		if err != nil {
			return out, err
		}
		out.Projections = append(out.Projections, digest)
	}
	return out, store.CheckStallVersion(ctx, local.ID, read.Snapshot.Version)
}

// The private execution RPC returns the recipient-specific references only
// after the live dispatch permission check. Read each field again here.
func (q *LocalQueries) clusterSuccessorLeaves(ctx context.Context, run ports.BudgetRun, d task.ClusterDelivery) ([]task.AttachmentItem, error) {
	if len(d.Selections) == 0 {
		return nil, nil
	}
	g := d.Grant
	loc := run.Head.Location
	denied := contract.Error(ports.ErrForbidden, nil)
	if loc.Site.Authority != ports.ClusterAuthority || loc.Site != g.Site || d.Origin.Node == nil || *d.Origin.Node != loc.Site.Node || g.Repository != d.Origin.Repository.Key || g.Principal == "" {
		return nil, denied
	}
	reader := sqlite.HandoffAccess{Store: q.Store, Origin: d.Origin, Placement: loc.Site, Policy: func(ctx context.Context, target ports.ExecutionLocation, grant ports.RoleGrant, sel task.HandoffSelection, leaf string) (ports.SHA256, string, error) {
		if !deliverable(sel.Ref) || !q.handoffAllowed(ctx, leaf) || grant != g || target != loc || sel.ApprovedBy != g.Principal {
			return "", "", denied
		}
		perm, err := task.EvidenceDigest("successor_leaf/v1", []any{d.Origin, sel.Ref, g, g.Principal})
		return perm, leaf, err
	}}
	var out []task.AttachmentItem
	for _, sel := range d.Selections {
		content, permission, leaf, err := reader.AuthorizedLeaf(ctx, loc, g, sel)
		if err != nil {
			return nil, err
		}
		if content != sel.Ref.Content || permission != sel.Permission {
			return nil, denied
		}
		out = append(out, task.AttachmentItem{Ref: sel.Ref, Text: leaf, Projection: sel.Projection, Permission: permission})
	}
	return out, nil
}
