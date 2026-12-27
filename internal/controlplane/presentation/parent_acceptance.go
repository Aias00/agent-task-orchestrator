package presentation

import (
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type ParentAcceptanceDetail struct {
	ReviewConfigured bool                    `json:"review_configured,omitempty"`
	Final            OverviewMemberStatus    `json:"final"`
	Version          AcceptanceVersion       `json:"version"`
	Previous         *AcceptanceVersion      `json:"previous,omitempty"`
	Changes          []string                `json:"changes,omitempty"`
	Requirements     []AcceptanceRequirement `json:"requirements"`
	Review           *AcceptanceReview       `json:"review,omitempty"`
	Difference       *ParentEvidenceLink     `json:"difference,omitempty"`
	History          *ParentEvidenceLink     `json:"history,omitempty"`
}

type AcceptanceVersion struct {
	Run        *ports.RunID     `json:"run_id"`
	Generation ports.Generation `json:"generation"`
	State      string           `json:"state"`
	Reason     string           `json:"reason,omitempty"`
	Product    ports.ProductID  `json:"product_id,omitempty"`
	Commit     ports.GitOID     `json:"commit,omitempty"`
	Tree       ports.GitOID     `json:"tree,omitempty"`
	Base       ports.GitOID     `json:"base_commit,omitempty"`
	InputTree  *ports.GitOID    `json:"input_tree,omitempty"`
}

type AcceptanceRequirement struct {
	ID          string              `json:"id"`
	Description string              `json:"description"`
	Kind        ports.CriterionKind `json:"kind"`
	State       string              `json:"state"`
	Final       AcceptanceProof     `json:"final"`
	Children    []AcceptanceProof   `json:"children,omitempty"`
}

type AcceptanceProof struct {
	Provenance []ports.AcceptanceSource `json:"provenance,omitempty"`
	TaskID     ports.TaskID             `json:"task_id"`
	ChildKey   string                   `json:"child_key,omitempty"`
	Criterion  string                   `json:"criterion"`
	State      string                   `json:"state"`
	Reason     string                   `json:"reason,omitempty"`
	Version    *AcceptanceVersion       `json:"version,omitempty"`
	EventID    *ports.EventID           `json:"event_id,omitempty"`
	Source     ports.ProofSource        `json:"source,omitempty"`
	Evidence   *ParentEvidenceLink      `json:"evidence,omitempty"`
}

type AcceptanceReview struct {
	State string     `json:"state"`
	At    *time.Time `json:"at,omitempty"`
}

func AcceptanceDetail(p ports.ParentSnapshot, allowed func(ports.ActionHint) bool) *ParentAcceptanceDetail {
	final := p.Final
	if final.Task.ID == "" || !allowed(ports.ActionHint{Operation: ports.OpEvidence, Target: ports.TaskTarget{TaskID: final.Task.ID}}) {
		return nil
	}
	v := acceptanceVersion(final)
	out := &ParentAcceptanceDetail{ReviewConfigured: p.Definition.Spec.Reviewer != nil, Final: overviewIdentity(final), Version: v,
		Requirements: []AcceptanceRequirement{}, History: &ParentEvidenceLink{TaskID: final.Task.ID, Section: ports.EvidenceHistory}}
	if previous := priorAcceptanceVersion(final); previous != nil {
		out.Previous = previous
		for _, change := range []struct{ name, before, after string }{
			{"commit", string(previous.Commit), string(v.Commit)},
			{"tree", string(previous.Tree), string(v.Tree)},
			{"integration_base", string(previous.Base), string(v.Base)},
			{"product", string(previous.Product), string(v.Product)},
		} {
			if change.before != "" && change.after != "" && change.before != change.after {
				out.Changes = append(out.Changes, change.name)
			}
		}
		if previous.Run != nil && v.Run != nil && !record.Equal(previous.Run, v.Run) {
			out.Changes = append(out.Changes, "run")
		}
	}
	if _, _, ok := AcceptanceDiffTrees(final); ok {
		out.Difference = &ParentEvidenceLink{TaskID: final.Task.ID, Section: ports.EvidenceVersionDiff}
	}
	out.Review = acceptanceReview(final, v)
	// Freeze requirement order with the parent spec. Old specs simply have no
	// explicit child coverage references.
	children := make(map[string]ports.ChildSnapshot, len(p.Children))
	for _, child := range p.Children {
		children[child.Task.ChildName] = child
	}
	for _, c := range p.Definition.Spec.Contract.Acceptance {
		proof := acceptanceProof(p, final, c, v)
		row := AcceptanceRequirement{ID: c.ID, Description: c.Description, Kind: c.Kind, State: proof.State, Final: proof}
		for _, def := range p.Definition.Children {
			child, ok := children[def.Name]
			if !ok {
				continue
			}
			var matches []ports.Criterion
			for _, criterion := range def.Spec.Contract.Acceptance {
				if slices.Contains(criterion.CoversParent, c.ID) {
					matches = append(matches, criterion)
				}
			}
			if len(matches) == 0 || !allowed(ports.ActionHint{Operation: ports.OpEvidence, Target: ports.TaskTarget{TaskID: child.Task.ID}}) {
				continue
			}
			version := acceptanceVersion(child)
			for _, criterion := range matches {
				row.Children = append(row.Children, acceptanceProof(p, child, criterion, version))
			}
		}
		if row.State == "pending" && slices.ContainsFunc(row.Children, func(child AcceptanceProof) bool { return child.State == "passed" }) {
			row.State = "child_evidence_final_pending"
		}
		out.Requirements = append(out.Requirements, row)
	}
	return out
}

func acceptanceVersion(m ports.ChildSnapshot) AcceptanceVersion {
	v := AcceptanceVersion{Run: m.RunID, Generation: m.Generation, State: m.State,
		Reason: checkpointCode(stringField(m.Document, "error"))}
	if m.Manifest != nil {
		v.Base, v.InputTree = m.Manifest.Base, m.Manifest.InputTree
	}
	if m.State == "unknown" || m.State == "invalidating" || m.State == "invalidated" || m.State == "resetting" ||
		m.State == "retry_pending" || m.State == "resuming" {
		return v
	}
	if currentArtifact(m) {
		v.Product, v.Commit, v.Tree = m.Artifact.ProductID, m.Artifact.Commit, m.Artifact.Tree
		return v
	}
	if m.State == "blocked" {
		candidate := record.Get[record.Object](publicObject(m.Document), "acceptance_candidate")
		v.Product, v.Commit, v.Tree = versionProduct(candidate, m.Task.ID, m.RunID, &m.Generation)
	}
	if bound := boundMemberObservation(m); bound != nil {
		product := publicObject(publicObject(bound.Document)["product"])
		if id := record.Get[ports.ProductID](product, "product_id"); contract.ValidProduct(id) &&
			record.Equal(record.Get[*ports.RunID](product, "run_id"), m.RunID) && (v.Product == "" || v.Product == id) {
			v.Product, v.Commit, v.Tree = id, record.Get[ports.GitOID](product, "commit"), record.Get[ports.GitOID](product, "tree")
		}
	}
	return v
}

func boundMemberObservation(m ports.ChildSnapshot) *ports.StatusView {
	v := m.Observation
	if v == nil || v.Run == nil || m.RunID == nil || v.Task.Task.ID != m.Task.ID || v.Run.Binding.Task.ID != m.Task.ID ||
		v.Run.Binding.RunID != *m.RunID || !record.Equal(v.Task.Task.Generation, &m.Generation) ||
		!record.Equal(v.Run.Binding.Task.Generation, &m.Generation) {
		return nil
	}
	return v
}

func acceptanceProof(p ports.ParentSnapshot, m ports.ChildSnapshot, c ports.Criterion, version AcceptanceVersion) AcceptanceProof {
	row := AcceptanceProof{TaskID: m.Task.ID, ChildKey: m.Task.ChildName, Criterion: c.ID, State: "pending", Version: &version,
		Evidence: &ParentEvidenceLink{TaskID: m.Task.ID, Section: ports.EvidenceTimeline}}
	if bound := boundMemberObservation(m); bound != nil {
		for _, item := range bound.Criteria {
			if item.Criterion.ID == c.ID && item.Criterion.Kind == c.Kind {
				row.Provenance = item.Provenance
				break
			}
		}
	}
	if row.Provenance == nil {
		source := ports.AcceptanceSource{Kind: "unknown", State: "unknown"}
		if c.ContractSource == "task_contract" && contract.ValidSHA(p.Definition.Digest) {
			source = ports.AcceptanceSource{Kind: "task_contract", State: "verified", Task: m.Task.ID, Spec: p.Definition.Digest}
		}
		row.Provenance = []ports.AcceptanceSource{source}
	}
	if version.Product == "" || m.State == "unknown" {
		if m.RunID != nil {
			row.Reason = "evidence_unavailable"
		}
		return row
	}
	items := []ports.CriterionEvidence{{Criterion: c}}
	if bound := boundMemberObservation(m); bound != nil {
		items = slices.Clone(bound.Criteria)
		if !slices.ContainsFunc(items, func(item ports.CriterionEvidence) bool { return item.Criterion.ID == c.ID }) {
			items = append(items, ports.CriterionEvidence{Criterion: c})
		}
	}
	parent.ApplyAcceptanceEvidence(p, m, items)
	for _, item := range items {
		if item.Criterion.ID != c.ID || item.Criterion.Kind != c.Kind || item.Source == nil {
			continue
		}
		proof := item.Source
		b := proof.Binding
		if b.TaskID != m.Task.ID || !record.Equal(b.RunID, m.RunID) || !record.Equal(b.Generation, &m.Generation) ||
			b.ProductID == nil || *b.ProductID != version.Product ||
			c.Kind == ports.CommandCriterion && (proof.Source != ports.ProofHostCheck || proof.Event == nil ||
				proof.Event.TaskID != m.Task.ID || !record.Equal(proof.Event.RunID, m.RunID)) ||
			c.Kind == ports.ManualCriterion && proof.Source != ports.ProofHuman {
			continue
		}
		if item.State == "passed" || item.State == "failed" {
			row.State, row.Source = item.State, proof.Source
			if proof.Event != nil {
				row.EventID = &proof.Event.ID
			}
			return row
		}
	}
	row.Reason = "evidence_unavailable"
	return row
}

func acceptanceReview(m ports.ChildSnapshot, v AcceptanceVersion) *AcceptanceReview {
	bound := boundMemberObservation(m)
	if bound == nil || v.Product == "" || m.State == "unknown" {
		return nil
	}
	fields := publicObject(bound.Document)
	for _, key := range []string{"review_panel", "review"} {
		review := publicObject(fields[key])
		if !record.Get[bool](review, "current") || record.Get[ports.ProductID](review, "product_id") != v.Product ||
			!record.Equal(record.Get[*ports.RunID](review, "run_id"), v.Run) {
			continue
		}
		switch verdict := record.Get[string](review, "verdict"); verdict {
		case "approve", "request_changes", "reject", "blocked":
			return &AcceptanceReview{State: verdict, At: bound.Run.FinishedAt}
		}
	}
	return nil
}

func priorAcceptanceVersion(m ports.ChildSnapshot) *AcceptanceVersion {
	history := record.Get[[]record.Object](publicObject(m.Document), "history")
	for i := len(history) - 1; i >= 0; i-- {
		entry := history[i]
		gen := record.Get[*ports.Generation](entry, "generation")
		run := record.Get[*ports.RunID](entry, "run_id")
		if gen == nil || run == nil || (*gen == m.Generation && record.Equal(run, m.RunID) && m.State != "retry_pending") {
			continue
		}
		v := &AcceptanceVersion{Run: run, Generation: *gen, State: checkpointCode(record.Get[string](entry, "state")),
			Reason: coalesce(checkpointCode(record.Get[string](entry, "error")), checkpointCode(record.Get[string](entry, "run_error")))}
		manifest := record.Get[record.Object](entry, "manifest")
		v.Base, v.InputTree = record.Get[ports.GitOID](manifest, "base_commit"), record.Get[*ports.GitOID](manifest, "input_tree")
		for _, key := range []string{"artifact", "acceptance_candidate"} {
			v.Product, v.Commit, v.Tree = versionProduct(record.Get[record.Object](entry, key), m.Task.ID, run, gen)
			if v.Product != "" {
				break
			}
		}
		return v
	}
	return nil
}

func versionProduct(raw record.Object, id ports.TaskID, run *ports.RunID, generation *ports.Generation) (ports.ProductID, ports.GitOID, ports.GitOID) {
	if run == nil || generation == nil || record.Get[ports.TaskID](raw, "task_id") != id ||
		!record.Equal(record.Get[*ports.RunID](raw, "run_id"), run) ||
		!record.Equal(record.Get[*ports.Generation](raw, "generation"), generation) {
		return "", "", ""
	}
	product := record.Get[ports.ProductID](raw, "product_id")
	if !contract.ValidProduct(product) {
		return "", "", ""
	}
	return product, record.Get[ports.GitOID](raw, "commit"), record.Get[ports.GitOID](raw, "tree")
}

// AcceptanceDiffTrees selects one pair of immutable trees from the current
// final integration and its predecessor. No user-supplied Git refs are used.
func AcceptanceDiffTrees(final ports.ChildSnapshot) (ports.GitOID, ports.GitOID, bool) {
	if final.Task.Kind != ports.FinalTask || final.State == "unknown" || final.State == "resetting" ||
		final.State == "invalidating" || final.State == "invalidated" {
		return "", "", false
	}
	// The previous and current integration trees identify the exact content
	// given to the final verifier, even when no product was approved.
	previous := priorAcceptanceVersion(final)
	if previous == nil || previous.InputTree == nil || final.Manifest == nil || final.Manifest.InputTree == nil {
		return "", "", false
	}
	before, after := *previous.InputTree, *final.Manifest.InputTree
	return before, after, contract.ValidOID(before) && contract.ValidOID(after)
}
