package parent

import (
	"context"
	"runtime"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type localDiagnosticReader interface {
	WorkerDiagnosticReceipts(context.Context, *ports.NodeBinding, map[ports.RepoAlias]ports.Repository) ([]ports.WorkerDiagnosticReceipt, error)
}

// ParallelResourceSource reads existing observations. Inventory is the
// controller's transactional inventory, never an individual node's RPC.
type ParallelResourceSource struct {
	Inventory interface {
		NodeInventory(context.Context) ([]ports.NodeObservation, error)
	}
	Local localDiagnosticReader
}

// ParallelResources is a single scheduling observation. A zero LocalParallelism
// means unknown. A remote node never inherits the controller's runtime limit.
type ParallelResources struct {
	LocalParallelism int
	LocalReceipts    []ports.WorkerDiagnosticReceipt
	Nodes            []ports.NodeObservation
	// Pressure is optional, keyed by execution node ("" for local). Only an
	// explicit remaining slot count is usable. The current sources have no
	// measurement of instantaneous CPU or memory headroom.
	Pressure map[ports.NodeID]ParallelHeadroom
}

type ParallelHeadroom struct {
	Remaining  int // Already net of any reservations at observation time.
	ObservedAt time.Time
	ExpiresAt  time.Time
}

// Read once per scheduling observation. A failed optional read leaves its
// signals unknown, including when an implementation returned partial rows.
func (s ParallelResourceSource) Read(ctx context.Context, def ports.ParentDefinition) ParallelResources {
	var out ParallelResources
	if def.Integration != nil || def.FinalExecution != nil || len(def.NodeRepositories) != 0 ||
		slices.ContainsFunc(def.Children, func(c ports.ChildDefinition) bool { return c.Execution != nil }) {
		if s.Inventory != nil {
			if nodes, err := s.Inventory.NodeInventory(ctx); err == nil {
				out.Nodes = nodes
			}
		}
		return out
	}
	out.LocalParallelism = runtime.GOMAXPROCS(0)
	if s.Local != nil {
		if receipts, err := s.Local.WorkerDiagnosticReceipts(ctx, nil, nil); err == nil {
			out.LocalReceipts = receipts
		}
	}
	return out
}

// ParallelResourceReason identifies a limit or missing observation without
// exposing any run, account or diagnostic payload. Node is empty for local
// signals and the graph limit.
type ParallelResourceReason struct {
	Signal string
	Node   ports.NodeID
}

type ParallelResourceDecision struct {
	Occupied   int
	Additional int
	Reasons    []ParallelResourceReason // Tightest bounds, including ties.
	Unknown    []ParallelResourceReason
}

func (d *ParallelResourceDecision) limit(node ports.NodeID, signal string, remaining int) {
	remaining = max(0, remaining)
	if remaining < d.Additional {
		d.Additional = remaining
		d.Reasons = nil
	}
	if remaining == d.Additional {
		d.Reasons = append(d.Reasons, ParallelResourceReason{Signal: signal, Node: node})
	}
}

func (d *ParallelResourceDecision) unknown(node ports.NodeID, signal string) {
	d.Unknown = append(d.Unknown, ParallelResourceReason{Signal: signal, Node: node})
}

// DecideParallelResources is a read-only bound on NEW reservations with the
// candidate's placement and worker. The caller supplies the graph plan's hard
// limit and a complete checkpoint. Refresh after a reservation. Dependency,
// stop, authorization and transactional slot checks still govern admission.
// A candidate's existing Observation.Quota can corroborate its own receipt.
// A checkpoint without that observation has unknown quota.
//
// For example, after the dependency gate in auto mode:
//
//	signals := source.Read(ctx, snapshot.Definition)
//	decision := DecideParallelResources(snapshot, graphLimit, name, signals, time.Now())
//	if decision.Additional == 0 {
//	    continue // try the next ready member, possibly on another node
//	}
func DecideParallelResources(p ports.ParentSnapshot, graphLimit int, name string, signals ParallelResources, now time.Time) ParallelResourceDecision {
	active, complete := CheckpointSlots(p)
	if !complete {
		return ParallelResourceDecision{Unknown: []ParallelResourceReason{{Signal: "occupancy"}}}
	}
	def := p.Definition
	limit := max(0, min(graphLimit, def.MaxParallel))
	out := ParallelResourceDecision{Occupied: active, Additional: max(0, limit-active),
		Reasons: []ParallelResourceReason{{Signal: "graph_limit"}}}

	target := def.Placement(name, false)
	// The final verifier also reserves the integration node in the same
	// transaction. It runs verification only, without a child worker.
	if name == Final {
		out.target(target, signals, now)
		if def.Integration != nil && *def.Integration != target {
			out.target(*def.Integration, signals, now)
		}
		return out
	}
	i := slices.IndexFunc(def.Children, func(c ports.ChildDefinition) bool { return c.Name == name })
	if i < 0 {
		out.limit("", "unknown_member", 0)
		return out
	}
	receipts, binding := out.target(target, signals, now)
	if quotaExhausted(&p, &def.Children[i], receipts, binding, now) {
		out.limit(target, "worker_quota", 0)
	} else {
		out.unknown(target, "worker_quota")
	}
	return out
}

func (d *ParallelResourceDecision) target(id ports.NodeID, signals ParallelResources, now time.Time) ([]ports.WorkerDiagnosticReceipt, *ports.NodeBinding) {
	var report ports.DoctorReport
	var binding *ports.NodeBinding
	if id == "" {
		// GOMAXPROCS is a total ceiling, not a measurement of idle CPUs.
		if signals.LocalParallelism > 0 {
			d.limit(id, "runtime_parallelism", signals.LocalParallelism-d.Occupied)
		} else {
			d.unknown(id, "runtime_parallelism")
		}
		report.WorkerReceipts = signals.LocalReceipts
	} else {
		i := slices.IndexFunc(signals.Nodes, func(n ports.NodeObservation) bool { return n.Binding.Node == id })
		switch {
		// Current is set against the authority clock by NodeInventory.
		case i < 0 || !signals.Nodes[i].Current:
			d.unknown(id, "node_capacity")
		case !signals.Nodes[i].Ready || signals.Nodes[i].Error != nil:
			d.limit(id, "node_unavailable", 0)
		default:
			n := signals.Nodes[i]
			binding, report = &n.Binding, n.Capabilities
			if n.Capacity < 0 || n.Reservations < 0 {
				d.unknown(id, "node_capacity")
			} else {
				// Inventory reservations already include this parent's slots.
				d.limit(id, "node_capacity", n.Capacity-n.Reservations)
			}
		}
	}
	headroom, ok := signals.Pressure[id]
	if ok && headroom.Remaining >= 0 && !headroom.ObservedAt.IsZero() && !headroom.ObservedAt.After(now) && now.Before(headroom.ExpiresAt) {
		d.limit(id, "load", headroom.Remaining)
	} else {
		d.unknown(id, "load")
	}
	storage := ports.WorkerUnknown
	if f := report.WorktreeStorage; f != nil && f.Source == ports.WorkerStorageSource && f.ObservedAt != nil && !f.ObservedAt.After(now) {
		storage = contract.WorkerFactAt(*f, now).State
	}
	if storage == ports.WorkerFailedState {
		d.limit(id, "worktree_storage", 0)
	} else if storage != ports.WorkerPassed {
		d.unknown(id, "worktree_storage")
	}
	return report.WorkerReceipts, binding
}

// A diagnostic "quota" receipt also covers sessionBudgetExceeded. Only the
// candidate's own structured account reset, joined to the exact failure event,
// can restrict a launch. The diagnostic TTL alone says nothing about scope.
func quotaExhausted(p *ports.ParentSnapshot, def *ports.ChildDefinition, receipts []ports.WorkerDiagnosticReceipt, binding *ports.NodeBinding, now time.Time) bool {
	if len(receipts) == 0 {
		return false
	}
	i := slices.IndexFunc(p.Children, func(c ports.ChildSnapshot) bool { return c.Task.ChildName == def.Name })
	if i < 0 {
		return false
	}
	child := p.Children[i]
	view := child.Observation
	if view == nil || !view.Execution.Current || view.Quota == nil || view.Run == nil ||
		!requirementMemberBinding(view.Task.Task, child.Task) || !requirementMemberBinding(view.Run.Binding.Task, child.Task) ||
		!ports.Equal(child.Task.Generation, &child.Generation) || !ports.Equal(child.RunID, &view.Run.Binding.RunID) {
		return false
	}
	worker := def.Spec.Contract.Agent
	q := view.Quota
	if q.Provider != worker.Kind || q.Code != ports.ErrProviderQuota || q.EarliestResume == nil ||
		q.Run != view.Run.Binding.RunID || q.ResumedRun != nil || !now.Before(*q.EarliestResume) {
		return false
	}
	repo := p.Definition.NotificationRepository(def.Name).Alias
	protocol := contract.WorkerProtocol(worker.Kind, worker.Transport)
	for _, raw := range receipts[:min(len(receipts), ports.WorkerReceiptLimit)] {
		if raw.Kind != "quota" || raw.Provider != worker.Kind || raw.Protocol != protocol ||
			raw.Task != child.Task.ID || raw.Run != q.Run || raw.EventID != q.Evidence || !ports.Equal(raw.Generation, &child.Generation) {
			continue
		}
		if binding == nil {
			if raw.Node != nil || raw.Repository != "" {
				continue
			}
		} else if raw.Node == nil || *raw.Node != *binding || binding.Instance == "" || raw.Repository != repo || !contract.ValidAlias(string(repo)) {
			continue
		}
		r, ok := contract.PublicWorkerReceipt(raw)
		if ok && !r.Fact.ObservedAt.After(now) && contract.WorkerFactAt(r.Fact, now).State == ports.WorkerFailedState {
			return true
		}
	}
	return false
}
