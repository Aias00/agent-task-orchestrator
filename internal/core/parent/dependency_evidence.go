package parent

import (
	"context"
	"encoding/json"
	"maps"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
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

// CheckpointPinMatcher decodes the saved manifest once for a read of all
// visible providers. It neither observes the checkout nor authorizes dispatch.
func CheckpointPinMatcher(m *ports.IntegrationManifest) func(ports.ChildSnapshot) bool {
	var byName map[string]record.Object
	if m != nil && len(m.Document) != 0 && len(m.Dependencies) != 0 {
		byName = make(map[string]record.Object, len(m.Dependencies))
		for _, pin := range savedDependencyPins(m) {
			name := record.Get[string](pin, "node")
			if _, seen := byName[name]; !seen {
				byName[name] = pin
			}
		}
	}
	return func(up ports.ChildSnapshot) bool {
		if up.State != "passed" || !matchesTypedPin(m, up) {
			return false
		}
		pin, ok := byName[up.Task.ChildName]
		return len(m.Document) == 0 || ok && dependencyGenerationMatches(pin, up)
	}
}

// CheckpointSlots counts the very same states as dispatch, including an
// uncertain launch and the final verifier. A filtered graph has no total.
func CheckpointSlots(p ports.ParentSnapshot) (int, bool) {
	if p.Final.Task.ID == "" || p.Definition.MaxParallel < 1 || len(p.Children) != len(p.Definition.Children) {
		return 0, false
	}
	active := 0
	for _, child := range p.Children {
		if occupies(child.State) {
			active++
		}
	}
	if occupies(p.Final.State) {
		active++
	}
	return active, true
}

func matchesDependencyPin(m *ports.IntegrationManifest, up ports.ChildSnapshot) bool {
	if !matchesTypedPin(m, up) {
		return false
	}
	if len(m.Document) == 0 {
		return true
	}
	for _, pin := range savedDependencyPins(m) {
		if record.Get[string](pin, "node") == up.Task.ChildName {
			return dependencyGenerationMatches(pin, up)
		}
	}
	return false
}

func savedDependencyPins(m *ports.IntegrationManifest) []record.Object {
	fields := record.Get[record.Object](record.Object{"manifest": m.Document}, "manifest")
	return record.Get[[]record.Object](fields, "dependencies")
}

func matchesTypedPin(m *ports.IntegrationManifest, up ports.ChildSnapshot) bool {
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
	return count == 1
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
