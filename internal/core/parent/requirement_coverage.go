package parent

import (
	"bytes"
	"context"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// MemberStatusAllowed uses the direct member ID so authorization must resolve
// the actual receipt owner, including for callers who can read the parent.
func MemberStatusAllowed(ctx context.Context, auth ports.Authorizer, caller ports.Caller, member ports.ChildSnapshot) bool {
	return memberReadAllowed(ctx, auth, caller, member, ports.OpStatus)
}

func MemberEvidenceAllowed(ctx context.Context, auth ports.Authorizer, caller ports.Caller, member ports.ChildSnapshot) bool {
	return memberReadAllowed(ctx, auth, caller, member, ports.OpEvidence)
}

func memberReadAllowed(ctx context.Context, auth ports.Authorizer, caller ports.Caller, member ports.ChildSnapshot, op ports.Operation) bool {
	if auth == nil || member.Task.ID == "" {
		return false
	}
	scope, err := auth.Authorize(ctx, ports.AuthorityRequest{
		Caller: caller, Operation: op, Task: &ports.TaskTarget{TaskID: member.Task.ID},
	})
	return err == nil && scope.Task != nil && requirementMemberBinding(*scope.Task, member.Task)
}

// ReadRequirementCoverage joins frozen mappings with current evidence from
// the execution hosts. All reads are observational. The scheduler's product
// and acceptance gates remain independent of this projection.
func ReadRequirementCoverage(ctx context.Context, p ports.ParentSnapshot, authority ports.ParentAuthority,
	auth ports.Authorizer, caller ports.Caller, observe func(ports.ChildSnapshot) *ports.StatusView,
) []ports.RequirementCoverage {
	criteria := p.Definition.Spec.Contract.Acceptance
	if len(criteria) == 0 {
		return nil
	}
	checkpoint := make([]ports.RequirementCoverage, 0, len(criteria))
	byID := make(map[string]int, len(criteria))
	for _, c := range criteria {
		byID[c.ID] = len(checkpoint)
		checkpoint = append(checkpoint, ports.RequirementCoverage{
			ID: c.ID, Description: c.Description, Kind: c.Kind, Status: "pending",
			Contributions: []ports.RequirementEvidence{},
		})
	}
	members := make(map[string]ports.ChildSnapshot, len(p.Children))
	for _, child := range p.Children {
		members[child.Task.ChildName] = child
	}
	observed := false
	read := func(member ports.ChildSnapshot, def ports.ChildDefinition) *ports.StatusView {
		if p.Stop || member.RunID == nil || member.Manifest == nil ||
			member.Input.Pending ||
			!slices.Contains([]string{"passed", "awaiting_acceptance", "blocked"}, member.State) ||
			!currentRequirementPins(member.Manifest, def.DependsOn, members) {
			return nil
		}
		if member.State == "blocked" && record.Get[ports.ErrorCode](record.Get[record.Object](record.Object{"child": member.Document}, "child"), "error") != "CHECKS_FAILED" {
			return nil
		}
		view := observe(member)
		if !requirementProductMatches(member, def.Spec, view) {
			return nil
		}
		observed = true
		return view
	}
	for _, def := range p.Definition.Children {
		child, exists := members[def.Name]
		if !exists || !slices.ContainsFunc(def.Spec.Contract.Acceptance, func(c ports.Criterion) bool { return len(c.CoversParent) > 0 }) ||
			!MemberStatusAllowed(ctx, auth, caller, child) {
			continue
		}
		view := read(child, def)
		for _, criterion := range def.Spec.Contract.Acceptance {
			for _, ref := range criterion.CoversParent {
				if i, ok := byID[ref]; ok {
					checkpoint[i].Contributions = append(checkpoint[i].Contributions, requirementEvidence(child, criterion, view, p.RequirementChecks))
				}
			}
		}
	}
	final := p.Final
	if final.Task.ID != "" && final.RunID != nil && MemberStatusAllowed(ctx, auth, caller, final) {
		if view := read(final, task.FinalDefinition(p.Definition)); view != nil {
			for i, criterion := range criteria {
				evidence := requirementEvidence(final, criterion, view, p.RequirementChecks)
				if evidence.Status != "pending" {
					checkpoint[i].FinalEvidence = &evidence
				}
			}
		}
	}
	// A retry, STOP, graph repair or a changed pin can race the host reads.
	// Keep only the mappings if the authority moved during collection.
	fresh := true
	if observed {
		latest, err := authority.Parent(ctx, p.Task.ID)
		fresh = err == nil && latest.Epoch == p.Epoch && latest.Stop == p.Stop &&
			latest.Definition.Digest == p.Definition.Digest && bytes.Equal(latest.Document, p.Document)
	}
	if !fresh {
		clear(p.RequirementChecks)
	}
	for i := range checkpoint {
		row := &checkpoint[i]
		if !fresh {
			row.FinalEvidence = nil
			for j, evidence := range row.Contributions {
				row.Contributions[j] = ports.RequirementEvidence{
					TaskID: evidence.TaskID, ChildKey: evidence.ChildKey, CriterionID: evidence.CriterionID, Status: "pending",
				}
			}
			continue
		}
		if row.FinalEvidence != nil {
			row.Status = row.FinalEvidence.Status
		} else if slices.ContainsFunc(row.Contributions, func(e ports.RequirementEvidence) bool { return e.Status == "passed" }) {
			row.Status = "child_evidence_final_pending"
		}
	}
	return checkpoint
}

func currentRequirementPins(manifest *ports.IntegrationManifest, deps []string, members map[string]ports.ChildSnapshot) bool {
	if !contract.ValidSHA(manifest.Digest) || !contract.ValidOID(manifest.Base) || len(manifest.Dependencies) != len(deps) {
		return false
	}
	matches := CheckpointPinMatcher(manifest)
	for _, name := range deps {
		if !matches(members[name]) {
			return false
		}
	}
	return true
}

func requirementMemberBinding(a, b ports.TaskBinding) bool {
	return a.ID == b.ID && a.Kind == b.Kind && a.ChildName == b.ChildName &&
		a.ParentID != nil && ports.Equal(a.ParentID, b.ParentID) &&
		a.Generation != nil && ports.Equal(a.Generation, b.Generation)
}

func requirementProductMatches(member ports.ChildSnapshot, spec ports.FrozenSpec, view *ports.StatusView) bool {
	if view == nil || view.RequirementProduct == nil || view.Run == nil || view.Run.State != ports.RunSettled || view.Run.Stop ||
		!requirementMemberBinding(view.Task.Task, member.Task) || !requirementMemberBinding(view.Run.Binding.Task, member.Task) ||
		member.RunID == nil || view.Run.Binding.RunID != *member.RunID ||
		!ports.Equal(member.Task.Generation, &member.Generation) {
		return false
	}
	witness := view.RequirementProduct
	if member.Task.Kind == ports.ChildTask {
		var err error
		spec, err = contract.RebaseTask(spec, member.Manifest.Base, "")
		if err != nil {
			return false
		}
	}
	if !contract.ValidProduct(witness.ID) || witness.Base != spec.Base || witness.SpecSHA != spec.Digest ||
		witness.InputRevision != member.Input.Stored {
		return false
	}
	if a := member.Artifact; a != nil {
		if !artifactMatches(member, *a) || a.ProductID != witness.ID {
			return false
		}
	} else if member.State != "blocked" {
		return false
	}
	if member.Task.Kind != ports.FinalTask {
		return true
	}
	if witness.Head != member.Manifest.Base || member.Manifest.InputTree == nil || !contract.ValidOID(*member.Manifest.InputTree) {
		return false
	}
	if member.Artifact == nil {
		return member.State == "blocked" && witness.HeadTree == *member.Manifest.InputTree
	}
	return member.Artifact.Tree == *member.Manifest.InputTree
}

func requirementEvidence(member ports.ChildSnapshot, criterion ports.Criterion, view *ports.StatusView, checks map[string]ports.RequirementVerification) ports.RequirementEvidence {
	out := ports.RequirementEvidence{TaskID: member.Task.ID, CriterionID: criterion.ID, Status: "pending"}
	if member.Task.Kind == ports.ChildTask {
		out.ChildKey = member.Task.ChildName
	}
	if view == nil {
		return out
	}
	if criterion.Kind == ports.ManualCriterion {
		if member.State == "awaiting_acceptance" {
			out.Status = "awaiting_acceptance"
		} else if member.State == "passed" && accepts(member, *member.Artifact, *member.Manifest) {
			out.Status, out.Source = "passed", ports.ProofHuman
			o := task.MemberDecision(member.Task.ID, *member.Approval)
			if saved, ok := ReadMemberDecision(member, o.ID); ok && saved.State == "recorded" &&
				saved.Occurrence.ID == o.ID && task.BindDecision(saved.Occurrence).ID == o.ID &&
				saved.ID == "decision-"+strings.TrimPrefix(o.ID, "occurrence-") {
				out.ReceiptID = saved.ID
			}
		}
	} else if receipt := currentRequirementCheck(member, criterion, view); receipt != nil {
		out.Status, out.Source, out.ReceiptID = receipt.State, ports.ProofHostCheck, receipt.Proof.ReceiptID
		if checks != nil {
			binding := receipt.Proof.Binding
			verified := ports.RequirementVerification{
				TaskID: member.Task.ID, CriterionID: criterion.ID,
				ProductID: *binding.ProductID, Base: *binding.Base, Attempt: *binding.Attempt,
				Event: receipt.Proof.Event.ID, InputRevision: binding.Input.Revision,
				InputSHA256: binding.Input.Digest, ProductInputSHA256: view.RequirementProduct.InputSHA256,
			}
			if in := view.Execution.Inputs; in.Stored == member.Input.Stored {
				verified.Selected, verified.Prepared = in.Selected, in.Prepared
			}
			checks[out.ReceiptID] = verified
		}
	}
	if out.Source != "" {
		out.RunID, out.Generation = member.RunID, &member.Generation
	}
	return out
}

func currentRequirementCheck(member ports.ChildSnapshot, criterion ports.Criterion, view *ports.StatusView) *ports.CheckReceipt {
	var latest *ports.CheckReceipt
	for i := range view.Checks {
		check := &view.Checks[i]
		if check.Criterion == criterion.ID && !check.Superseded {
			latest = check
		}
	}
	if latest == nil || (latest.State != "passed" && latest.State != "failed") ||
		latest.State == "passed" && member.State == "blocked" && member.Task.Kind != ports.FinalTask {
		return nil
	}
	proof := latest.Proof
	b := proof.Binding
	run := view.Run.Binding
	witness := view.RequirementProduct
	if proof.Source != ports.ProofHostCheck || proof.Instance == "" || proof.Event == nil ||
		proof.Event.ID <= 0 || proof.Event.SourceInstance != proof.Instance || proof.Event.TaskID != member.Task.ID ||
		!ports.Equal(proof.Event.RunID, member.RunID) ||
		b.TaskID != member.Task.ID || !ports.Equal(b.RunID, member.RunID) || b.Attempt == nil || *b.Attempt < 1 ||
		(run.Attempt > 0 && *b.Attempt != run.Attempt) ||
		!ports.Equal(b.Generation, &member.Generation) || !ports.Equal(b.Base, &witness.Base) ||
		!ports.Equal(b.ProductID, &witness.ID) || b.Input == nil || b.Input.Revision != member.Input.Stored || !contract.ValidSHA(b.Input.Digest) {
		return nil
	}
	// The ledger projection checks the latest attempt even when a
	// verification-only run has no worker handoff and its status attempt is 0.
	for _, row := range view.Criteria {
		if row.Criterion.ID != criterion.ID || row.Criterion.Kind != criterion.Kind ||
			row.Source == nil || row.Source.ReceiptID != proof.ReceiptID || !contract.ValidSHA(ports.SHA256(proof.ReceiptID)) ||
			row.Source.Event == nil || row.Source.Event.ID != proof.Event.ID {
			continue
		}
		if row.State == latest.State {
			return latest
		}
		// A failed recheck retains the old product's provenance in storage.
		// Its current negative receipt can still bind the witnessed checkout.
		if witness.FailedRecheck && latest.State == "failed" && row.State == "pending" &&
			row.Reason != nil && *row.Reason == "snapshot_mismatch" {
			return latest
		}
	}
	return nil
}
