package task

import (
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// IdleFacts contains host observations obtained under the original task/run
// binding. A missing PID birth witness is represented as ProcessUnknown.
type IdleFacts struct {
	Run              *ports.RunRecord
	Executor         ports.ProcessDisposition
	Child            ports.ProcessDisposition
	ExecutionUnknown bool
	InputUnknown     bool
	ACPRecovery      *ports.ErrorCode
}

func IdleBlocker(f IdleFacts) ports.ErrorCode {
	if f.Run != nil {
		if f.Run.State == ports.RunLaunching || f.Executor == ports.ProcessLive {
			return ports.ErrBusy
		}
		if f.Run.Child != nil && f.Child != ports.ProcessAbsent && f.Child != ports.ProcessOther {
			return ports.ErrCleanupBlocked
		}
	}
	if f.ExecutionUnknown {
		return ports.ErrExecutionUnknown
	}
	if f.InputUnknown {
		return ports.ErrInputDeliveryUnknown
	}
	if f.ACPRecovery != nil {
		return *f.ACPRecovery
	}
	if f.Run != nil && f.Run.Executor != nil && (f.Executor == "" || f.Executor == ports.ProcessUnknown) {
		return ports.ErrExecutionUnknown
	}
	return ""
}

type ResumeFacts struct {
	Task               ports.TaskRecord
	Idle               IdleFacts
	ClusterHost        bool
	OpenQuestion       bool
	PublicationPresent bool
	PublicationPending bool
	WorktreePresent    bool
	WorktreeVerified   bool
	Draining           bool
}

func ResumeBlocker(f ResumeFacts) ports.ErrorCode {
	rec := f.Task
	switch {
	case rec.Origin.Kind == "cluster_host_git" && !f.ClusterHost:
		return ports.ErrClusterTaskConfigRequired
	case f.PublicationPresent && !f.PublicationPending, !f.WorktreePresent:
		return ports.ErrNotResumable
	}
	if code := IdleBlocker(f.Idle); code != "" {
		return code
	}
	if rec.Spec.Contract.CommitOnCompletion && f.Idle.Run != nil && f.Idle.Run.Child != nil {
		return ports.ErrCleanupBlocked
	}
	if f.OpenQuestion || !rec.LegacyAdvisoryCompletion && !slices.Contains([]ports.TaskState{"stopped", "blocked", "waiting_input"}, rec.Summary.State) {
		return ports.ErrNotResumable
	}
	if !f.WorktreeVerified {
		return ports.ErrBindingChanged
	}
	if rec.Spec.Contract.Agent.Kind == ports.ProviderDSH && rec.Summary.Blocker != nil && *rec.Summary.Blocker == ports.ErrCleanupBlocked {
		return ports.ErrCleanupBlocked
	}
	if f.Draining && !f.PublicationPending {
		return ports.ErrRuntimeDraining
	}
	return ""
}

// VerifyRunOwner is used while holding the authority's task fence. The caller
// reads the current binding and STOP from the same transaction.
func VerifyRunOwner(current, proposed ports.RunBinding, stop bool) error {
	id := current.Task.ID
	if stop {
		return contract.Error(ports.ErrStopped, &id)
	}
	if current.OwnerEpoch != nil && !equalPtr(current.OwnerEpoch, proposed.OwnerEpoch) {
		return contract.Error(ports.ErrLeaseLost, &id)
	}
	if current.Task.ID == "" || current.RunID == "" || current.Owner == "" || current.Task.ID != proposed.Task.ID ||
		current.RunID != proposed.RunID || current.Owner != proposed.Owner || current.Attempt != proposed.Attempt ||
		!equalPtr(current.OwnerEpoch, proposed.OwnerEpoch) || !equalPtr(current.Task.Generation, proposed.Task.Generation) ||
		!equalPtr(current.Task.ControlEpoch, proposed.Task.ControlEpoch) || !equalPtr(current.Task.Node, proposed.Task.Node) ||
		!equalPtr(current.Task.ParentID, proposed.Task.ParentID) || !equalPtr(current.Task.LocalTaskID, proposed.Task.LocalTaskID) ||
		current.Task.Kind != proposed.Task.Kind || current.Task.ChildName != proposed.Task.ChildName || current.Task.Owner != proposed.Task.Owner ||
		current.Task.Repository != proposed.Task.Repository {
		return contract.Error(ports.ErrBindingChanged, &id)
	}
	return nil
}

func equalPtr[T comparable](a, b *T) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

// EffectCanIssue applies to an intent owned by this caller's transaction.
// Callers must claim prepared or proved-not-issued before releasing the fence.
func EffectCanIssue(state ports.EffectState) bool {
	return state == ports.EffectPrepared || state == ports.EffectNotIssued
}

func HoldsChildSlot(state string) bool {
	return slices.Contains([]string{"reserved", "preparing", "launching", "running", "unknown", "resuming", "invalidating"}, state)
}

type DependencyFact struct {
	Child           ports.ChildSnapshot
	ObservedCurrent bool
	Stopped         bool
}

// DependencyGate derives the same inputs for preview and dispatch. Before
// changing state the scheduler reconciles missing observations and reruns it.
func DependencyGate(definition ports.ChildDefinition, facts map[string]DependencyFact, stop bool) ([]ports.DependencyExplanation, bool) {
	results := make([]ports.DependencyExplanation, 0, len(definition.DependsOn))
	ready := !stop
	for _, name := range definition.DependsOn {
		fact, ok := facts[name]
		child := fact.Child
		row := ports.DependencyExplanation{TaskID: child.Task.ID, State: child.State}
		switch {
		case !ok:
			row.State, row.Reason = "unknown", "dependency_unobserved"
		case stop || fact.Stopped:
			row.Reason = "stopped"
		case child.State != "passed":
			row.Reason = "dependency_not_passed"
		case !fact.ObservedCurrent:
			row.Reason = "dependency_unobserved"
		case child.Artifact == nil:
			row.Reason = "product_unavailable"
		case child.RunID == nil || child.Artifact.TaskID != child.Task.ID || child.Artifact.RunID != *child.RunID ||
			child.Artifact.Generation != child.Generation || child.Artifact.ChildName != name:
			row.Reason = "product_binding_changed"
		case !contract.ValidProduct(child.Artifact.ProductID) || !contract.ValidOID(child.Artifact.Commit) || !contract.ValidOID(child.Artifact.Tree):
			row.Reason = "product_unavailable"
		case child.Input.Pending || child.Input.Covered != nil && child.Input.Stored > *child.Input.Covered ||
			child.Input.Covered == nil && child.Input.Stored > 0:
			row.Reason = "input_uncovered"
		}
		ready = ready && row.Reason == ""
		results = append(results, row)
	}
	return results, ready
}

func AllocatedSlots(children []ports.ChildSnapshot, final ports.ChildSnapshot) int {
	count := 0
	for _, child := range children {
		if HoldsChildSlot(child.State) {
			count++
		}
	}
	if HoldsChildSlot(final.State) {
		count++
	}
	return count
}
