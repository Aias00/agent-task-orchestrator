package parent

import (
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

// parallelReadyChild summarizes declared access against active children and
// earlier choices in this round. Unknown scopes can coexist with known hits.
type parallelReadyChild struct {
	Name             string
	WriteOverlap     bool
	ReadWriteOverlap bool
	ScopeUnknown     bool
	ReadScopeUnknown bool
}

// parallelReadyOrder ranks fresh dispatch candidates after observation. The
// caller still checks admission at dispatch and uses c.order for recovery.
func (c *checkpoint) parallelReadyOrder(verified map[string]bool) ([]parallelReadyChild, error) {
	plan, err := contract.AnalyzeParallelPlan(c.snapshot.Definition.Children)
	if err != nil {
		return nil, err
	}
	return c.rankReady(c.readyCandidates(verified, plan.Priority)), nil
}

func (c *checkpoint) readyCandidates(verified map[string]bool, priority []string) []parallelReadyChild {
	facts := make(map[string]task.DependencyFact, len(c.order))
	for _, name := range c.order {
		facts[name] = task.DependencyFact{Child: c.child(name), ObservedCurrent: verified[name], Stopped: c.snapshot.Stop}
	}

	var ready []parallelReadyChild
	// Final is outside the parallel plan. Its gate requires every child.
	for _, name := range append(priority, Final) {
		state := facts[name].Child.State
		if state != "pending" && state != "retry_pending" {
			continue
		}
		def := c.definitions[name]
		if _, ok := task.DependencyGate(def, facts, c.snapshot.Stop); !ok {
			continue
		}
		worker := def.Spec.Contract
		ready = append(ready, parallelReadyChild{Name: name,
			ScopeUnknown: worker.ExpectedWritePaths == nil, ReadScopeUnknown: worker.ExpectedReadPaths == nil})
	}
	return ready
}

func (c *checkpoint) rankReady(ready []parallelReadyChild) []parallelReadyChild {
	for _, name := range c.order {
		if occupies(c.child(name).State) {
			c.compareReadyScopes(ready, name)
		}
	}

	// Keep plan priority within each group. Once all remaining candidates
	// overlap, fall back to the first so a scope hint never removes work.
	ordered := make([]parallelReadyChild, 0, len(ready))
	for len(ready) > 0 {
		i := slices.IndexFunc(ready, func(child parallelReadyChild) bool {
			return !child.WriteOverlap && !child.ReadWriteOverlap
		})
		if i < 0 {
			i = 0
		}
		next := ready[i]
		ordered = append(ordered, next)
		ready = slices.Delete(ready, i, i+1)
		c.compareReadyScopes(ready, next.Name)
	}
	return ordered
}

func (c *checkpoint) compareReadyScopes(ready []parallelReadyChild, peer string) {
	other := c.definitions[peer].Spec.Contract
	for i := range ready {
		child := &ready[i]
		comparison := contract.CompareScopes(c.definitions[child.Name].Spec.Contract, other)
		child.ScopeUnknown = child.ScopeUnknown || comparison.Status == "scope_unknown"
		child.ReadScopeUnknown = child.ReadScopeUnknown || comparison.ReadScopeUnknown
		// A missing write declaration can mask a known read/write hit in Status.
		for _, hit := range comparison.Overlaps {
			switch hit.Kind {
			case "potential_write_overlap":
				child.WriteOverlap = true
			case "read_write_overlap":
				child.ReadWriteOverlap = true
			}
		}
	}
}
