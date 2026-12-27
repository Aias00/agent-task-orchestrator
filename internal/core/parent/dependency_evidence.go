package parent

import (
	"context"
	"encoding/json"
	"maps"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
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
		if dep.TaskID != a.TaskID || dep.RunID != a.RunID ||
			dep.ProductID != a.ProductID || dep.Commit != a.Commit || dep.Tree != a.Tree {
			return false
		}
		// Hand-built manifests in callers can carry the typed binding alone.
		if len(m.Document) == 0 && dep.Generation != a.Generation {
			return false
		}
		count++
	}
	if count != 1 || len(m.Document) == 0 {
		return count == 1
	}
	fields := record.Get[record.Object](record.Object{"manifest": m.Document}, "manifest")
	for _, pin := range record.Get[[]record.Object](fields, "dependencies") {
		if record.Get[string](pin, "node") == up.Task.ChildName {
			return dependencyGenerationMatches(pin, up)
		}
	}
	return false
}

func dependencyGenerationMatches(pin record.Object, source ports.ChildSnapshot) bool {
	if raw, ok := pin["generation"]; ok {
		var generation *ports.Generation
		return json.Unmarshal(raw, &generation) == nil && generation != nil && *generation == source.Generation
	}
	// Python froze a copy of the entire artifact without a top-level
	// generation. The checkpoint still binds the artifact to its current run.
	fields := record.Get[record.Object](record.Object{"child": source.Document}, "child")
	artifact := record.Get[record.Object](fields, "artifact")
	if artifact == nil {
		return false
	}
	frozen := maps.Clone(pin)
	delete(frozen, "node")
	got, err := contract.Digest(frozen)
	want, expectedErr := contract.Digest(artifact)
	return err == nil && expectedErr == nil && got == want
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

// VisibleMemberManifest keeps the current input pin list scoped to readable
// upstream members. It leaves the authority's saved manifest intact.
func VisibleMemberManifest(ctx context.Context, auth ports.Authorizer, caller ports.Caller, p ports.ParentSnapshot, child ports.ChildSnapshot) ports.ChildSnapshot {
	if child.Manifest == nil || len(child.Manifest.Dependencies) == 0 {
		return child
	}
	members := make(map[ports.TaskID]ports.ChildSnapshot, len(p.Children))
	for _, member := range p.Children {
		members[member.Task.ID] = member
	}
	manifest := *child.Manifest
	manifest.Dependencies = nil
	for _, pin := range child.Manifest.Dependencies {
		upstream, found := members[pin.TaskID]
		if found && upstream.Task.ChildName == pin.ChildName && MemberStatusAllowed(ctx, auth, caller, upstream) &&
			memberReadAllowed(ctx, auth, caller, upstream, ports.OpEvidence) {
			manifest.Dependencies = append(manifest.Dependencies, pin)
		}
	}
	child.Manifest = &manifest
	return child
}
