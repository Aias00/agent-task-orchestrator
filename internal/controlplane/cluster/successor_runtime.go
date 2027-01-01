package cluster

import (
	"context"
	"encoding/json"
	"reflect"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

// SuccessorPolicy pins the effective repository grant, including provisioned
// repositories. The mutable control epoch is checked separately at execution.
func (a Grants) SuccessorPolicy(ctx context.Context, principal ports.PrincipalID, b ports.TaskBinding, site ports.ExecutionSite) (ports.SHA256, error) {
	if _, ok := a.Principals[principal]; !ok || principal == "" || site.Authority != ports.ClusterAuthority || site.Instance == "" || b.Node == nil || site.Node != *b.Node || b.LocalTaskID == nil || b.Repository.Key == "" {
		return "", contract.Error(ports.ErrForbidden, nil)
	}
	p, err := a.principalGrant(ctx, principal)
	if err != nil {
		return "", err
	}
	if !p.Repositories[site.Node.Node][b.Repository.Alias] {
		return "", contract.Error(ports.ErrForbidden, nil)
	}
	return task.EvidenceDigest("cluster_successor_policy/v1", []any{principal, b, site, p})
}

const opBudget = "execution_budget"

func (c *NodeProxyClient) ExecutionBudget(binding ports.NodeBinding) runtime.BudgetClient {
	return func(ctx context.Context, q runtime.BudgetRequest) (runtime.BudgetResponse, error) {
		if binding.Instance == "" || binding != q.Location.Site.Node || !q.Valid() {
			return runtime.BudgetResponse{}, contract.Error(ports.ErrForbidden, nil)
		}
		return callNodeAuthority[runtime.BudgetResponse](ctx, c, binding, opBudget, q)
	}
}

// LocalExecutionBudget uses the node-authority checks in process. Its binding
// and grants come from the controller session, never from the request.
func LocalExecutionBudget(backend NodeAuthorityBackend, binding ports.NodeBinding, grants Grants) runtime.BudgetClient {
	h := NodeProxyHandler{backend: backend, budgetGrants: &grants}
	return func(ctx context.Context, q runtime.BudgetRequest) (runtime.BudgetResponse, error) {
		return h.executionBudget(ctx, binding, q)
	}
}

func (h *NodeProxyHandler) routeBudget(ctx context.Context, request nodeAuthorityRequest) (any, error) {
	q, err := decodeNodeAuthorityObject[runtime.BudgetRequest](request.Arguments)
	if err != nil {
		return nil, err
	}
	return h.executionBudget(ctx, request.Binding, q)
}

// Reconcile durable receipts after STOP. New external effects still require
// both a current placement and a live, authorized dispatch permit.
func (h *NodeProxyHandler) executionBudget(ctx context.Context, binding ports.NodeBinding, q runtime.BudgetRequest) (runtime.BudgetResponse, error) {
	loc := q.Location
	forbidden := contract.Error(ports.ErrForbidden, nil)
	source, ok := h.backend.(executionBudgetSource)
	if !ok || h.budgetGrants == nil || h.budgetGrants.Authority == nil || !q.Valid() || loc.Site.Node != binding || binding.Instance == "" {
		return runtime.BudgetResponse{}, forbidden
	}
	host, err := (RemoteBackend{Inventory: h.budgetGrants.Authority}).node(ctx, binding.Node)
	if err != nil {
		return runtime.BudgetResponse{}, err
	}
	if host.Binding != binding {
		return runtime.BudgetResponse{}, forbidden
	}
	// Persisting a historic reserve or issue receipt does not authorize
	// the effect. STOP must still permit ordered replay through settlement.
	dispatch := q.Operation == "grant" || q.Operation == "permit"
	if dispatch && !host.Ready {
		return runtime.BudgetResponse{}, contract.Error(ports.ErrNodeUnavailable, nil)
	}
	if loc.Key.Parent == "" {
		row, err := h.scopedTask(ctx, binding, loc.Key.Task)
		if err != nil {
			return runtime.BudgetResponse{}, err
		}
		if row.Placement.Node != binding || row.Placement.LocalTaskID != loc.Local || row.Task.Kind != ports.StandaloneTask || q.Run.Run != "" && row.Spec.Digest != q.Run.Head.Contract {
			return runtime.BudgetResponse{}, forbidden
		}
		if dispatch && (row.Desired != "run" || !row.Placement.Reserved) {
			return runtime.BudgetResponse{}, contract.Error(ports.ErrStopped, nil)
		}
	} else {
		p, err := h.scopedParent(ctx, binding, loc.Key.Parent, loc.Key.Child)
		if err != nil {
			return runtime.BudgetResponse{}, err
		}
		ch, err := childSnapshot(p, loc.Key.Child)
		if err != nil {
			return runtime.BudgetResponse{}, err
		}
		if ch.Task.ID != loc.Key.Task || loc.Local != loc.Key.Task || ch.Generation != loc.Key.Generation || p.Definition.Placement(loc.Key.Child, false) != binding.Node {
			return runtime.BudgetResponse{}, forbidden
		}
		if dispatch && (p.Stop || ch.RunID != nil && *ch.RunID != q.Run.Run) {
			return runtime.BudgetResponse{}, contract.Error(ports.ErrStopped, nil)
		}
	}
	ledger := source.SuccessorBudgets()
	return runtime.RouteBudget(ctx, ledger, clusterGrantCheck{*h.budgetGrants, source}, q)
}

type executionBudgetSource interface {
	SuccessorBudgets() ports.BudgetAuthority
	SuccessorInvocation(context.Context, ports.BudgetRun) (task.SuccessorIdentity, task.TakeoverSeal, error)
}

type clusterGrantCheck struct {
	Grants
	source executionBudgetSource
}

func (g clusterGrantCheck) CheckExecutionGrant(ctx context.Context, r ports.BudgetRun, stage ports.BudgetStage, member string, config ports.SHA256) (out task.ClusterDelivery, err error) {
	loc := r.Head.Location
	forbidden := contract.Error(ports.ErrForbidden, nil)
	prior, seal, err := g.source.SuccessorInvocation(ctx, r)
	if err != nil {
		return out, err
	}
	policy, err := g.SuccessorPolicy(ctx, prior.Operator, prior.Subject, loc.Site)
	if err != nil {
		return out, err
	}
	if policy != prior.Policy || loc.Key.Parent == "" && prior.Author.Config != r.Head.Contract {
		return out, forbidden
	}
	target := prior.Subject
	if loc.Key.Parent == "" {
		if target.Kind != ports.StandaloneTask || target.ID == loc.Key.Task {
			return out, forbidden
		}
		source, err := g.Authority.ClusterTask(ctx, target.ID)
		if err != nil {
			return out, err
		}
		target.ControlEpoch = source.Task.ControlEpoch
		if !reflect.DeepEqual(source.Task, target) {
			return out, forbidden
		}
		current, err := g.Authority.ClusterTask(ctx, loc.Key.Task)
		if err != nil {
			return out, err
		}
		if current.Task.Repository != target.Repository || current.Spec.Digest != r.Head.Contract {
			return out, forbidden
		}
	} else {
		if target.ParentID == nil || *target.ParentID != loc.Key.Parent || target.ID != loc.Key.Task || target.ChildName != loc.Key.Child || target.Generation == nil || *target.Generation >= loc.Key.Generation {
			return out, forbidden
		}
		p, err := g.Authority.Parent(ctx, loc.Key.Parent)
		if err != nil {
			return out, err
		}
		overlay := parent.LatestMemberHead(p, target.ChildName)
		if overlay == nil || overlay.Policy != prior.Policy || overlay.Difference != prior.Diff || overlay.Head.Contract != prior.Author.Config || overlay.Head.Location.Site != loc.Site || overlay.Head.Location.Key.Generation > loc.Key.Generation {
			return out, forbidden
		}
		ex, e := parent.Execution(p, target.ChildName, nil)
		if e != nil {
			return out, e
		}
		if ex.Frozen.Digest != r.Head.Contract || ex.Child.Generation != loc.Key.Generation || p.Stop {
			return out, forbidden
		}
		target.Generation = &loc.Key.Generation
		target.ControlEpoch = &p.Epoch
	}
	c := ports.Caller{Authority: ports.ClusterAuthority, Origin: ports.OriginCLI, Principal: prior.Operator}
	if err = task.CheckSuccessorScope(ctx, g.Grants, c, target, prior.ReplacedReviewer); err != nil {
		return out, err
	}
	slot := ports.ParticipantSlot{Role: "author", Config: config}
	proof := prior.Author
	if stage == ports.BudgetReviewCall {
		slot.Role, slot.Member = "reviewer", member
		proof = ports.RoleGrant{}
		for _, v := range prior.Reviewers {
			if v.ParticipantSlot == slot {
				proof = v
				break
			}
		}
	} else if stage != ports.BudgetWorker || member != "" || config != r.Head.Contract {
		return out, forbidden
	}
	if stage == ports.BudgetWorker && loc.Key.Parent != "" {
		// A graph rebuild may change only the integrated base. The actual
		// invocation already matched the current graph-derived contract above.
		slot.Config = prior.Author.Config
	}
	if proof != (ports.RoleGrant{ParticipantSlot: slot, Policy: policy, Principal: prior.Operator, Repository: target.Repository.Key, Site: loc.Site}) {
		return out, forbidden
	}
	if loc.Key.Parent != "" && *prior.Subject.Generation+1 != loc.Key.Generation {
		return out, nil
	}
	var src task.TakeoverSource
	digest, err := prior.Digest()
	if err != nil || task.RevalidateSource(seal, seal) != nil || json.Unmarshal(seal.Document, &src) != nil || src.Evidence.Identity != digest || src.Evidence.Policy != policy || !task.ExecutionSuccessor(src.Evidence.Location, loc) {
		return out, forbidden
	}
	out.Origin, out.Grant = prior.Subject, proof
	for _, item := range src.Handoff {
		if item.Recipient != proof.Recipient() {
			continue
		}
		if item.Role != proof.Role || item.ApprovedBy != prior.Operator {
			return task.ClusterDelivery{}, forbidden
		}
		out.Selections = append(out.Selections, item)
	}
	return out, nil
}
