package parent

import (
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
)

// DependencyEvidence describes the persisted checkpoint without turning a pin
// into a fresh observation. The scheduler obtains the latter from the owner.
func DependencyEvidence(p ports.ParentSnapshot, ch ports.ChildSnapshot) []ports.DependencyExplanation {
	facts := make(map[string]task.DependencyFact, len(p.Children))
	for _, d := range p.Children {
		facts[d.Task.ChildName] = task.DependencyFact{Child: d, Stopped: p.Stop}
	}
	def := task.FinalDefinition(p.Definition)
	if ch.Task.ChildName != Final {
		for _, child := range p.Definition.Children {
			if child.Name == ch.Task.ChildName {
				def = child
				break
			}
		}
	}
	rows, _ := task.DependencyGate(def, facts, p.Stop)
	if ch.Manifest == nil || p.Stop {
		return rows
	}
	for i, name := range def.DependsOn {
		if rows[i].Reason == "dependency_unobserved" && !matchesDependencyPin(ch.Manifest, facts[name].Child) {
			rows[i].Reason = "product_binding_changed"
		}
	}
	return rows
}

func matchesDependencyPin(m *ports.IntegrationManifest, up ports.ChildSnapshot) bool {
	if m == nil || up.Artifact == nil || !artifactMatches(up, *up.Artifact) {
		return false
	}
	a := up.Artifact
	count := 0
	for _, dep := range m.Dependencies {
		if dep.ChildName != up.Task.ChildName {
			continue
		}
		if dep.TaskID != a.TaskID || dep.RunID != a.RunID || dep.Generation != a.Generation ||
			dep.ProductID != a.ProductID || dep.Commit != a.Commit || dep.Tree != a.Tree {
			return false
		}
		count++
	}
	return count == 1
}

// ApplyAcceptanceEvidence projects the authoritative DAG acceptance for its
// exact run, generation, manifest and pinned product.
func ApplyAcceptanceEvidence(p ports.ParentSnapshot, ch ports.ChildSnapshot, rows []ports.CriterionEvidence) {
	if p.Stop || ch.State != "passed" || ch.Artifact == nil || ch.Manifest == nil ||
		!artifactMatches(ch, *ch.Artifact) || !accepts(ch, *ch.Artifact, *ch.Manifest) {
		return
	}
	approval := ch.Approval
	for i := range rows {
		if rows[i].Criterion.Kind != ports.ManualCriterion {
			continue
		}
		reason := "human_decision"
		rows[i].State, rows[i].Reason = "passed", &reason
		rows[i].Source = &ports.ProofRef{Source: ports.ProofHuman, Binding: ports.ProofBinding{
			TaskID: ch.Task.ID, ProductID: &approval.ProductID, RunID: &approval.RunID,
			Generation: &approval.Generation, Base: &ch.Manifest.Base,
		}}
	}
}
