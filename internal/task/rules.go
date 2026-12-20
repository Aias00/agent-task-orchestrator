package task

import (
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func equalPtr[T comparable](a, b *T) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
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
