package presentation

import (
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func HideAcceptanceSources(criteria []ports.CriterionEvidence) {
	for i := range criteria {
		criteria[i].Provenance = []ports.AcceptanceSource{{Kind: "unknown", State: "forbidden"}}
	}
}

// BindAcceptanceSources requires an authorized input read and the authority's
// frozen criterion definitions. It adds reference data to existing proofs.
func BindAcceptanceSources(criteria []ports.CriterionEvidence, id, evidenceTask ports.TaskID, spec ports.FrozenSpec,
	list ports.InputListView, inputErr error, suggestions map[string]ports.AcceptanceSource,
) {
	inputState := ""
	switch {
	case inputErr != nil:
		inputState = "unavailable"
		code := contract.PublicError(inputErr).Code
		if code == ports.ErrForbidden || code == ports.ErrNotFound {
			inputState = "forbidden"
		}
	case list.TaskID != id || list.HasMore || int(list.StoredRevision) != len(list.Items):
		inputState = "unavailable"
	}
	var revisions map[string][]ports.AcceptanceSource
	if inputState == "" {
		revisions = acceptanceRevisions(id, spec.Digest, list.Items)
	}
	declared := make(map[string]ports.Criterion, len(spec.Contract.Acceptance))
	for _, c := range spec.Contract.Acceptance {
		declared[c.ID] = c
	}
	for i := range criteria {
		row := &criteria[i]
		criterion, ok := declared[row.Criterion.ID]
		initial := ports.AcceptanceSource{Kind: "unknown", State: "unknown"}
		row.Provenance = []ports.AcceptanceSource{initial}
		if !ok || criterion.Kind != row.Criterion.Kind || criterion.Description != row.Criterion.Description {
			continue
		}
		if criterion.ContractSource == "task_contract" && contract.ValidSHA(spec.Digest) {
			row.Provenance[0] = ports.AcceptanceSource{Kind: "task_contract", State: "verified", Task: id, Spec: spec.Digest}
		}
		if inputState != "" {
			row.Provenance = append(row.Provenance, ports.AcceptanceSource{Kind: "input_revision", State: inputState})
		}
		for _, rev := range revisions[criterion.ID] {
			if proof := row.Source; rev.Revision != nil && proof != nil && proof.Source == ports.ProofHostCheck && proof.Event != nil &&
				proof.Binding.TaskID == evidenceTask && proof.Event.TaskID == evidenceTask && record.Equal(proof.Event.RunID, proof.Binding.RunID) &&
				proof.Binding.Input != nil && proof.Binding.Input.Ref != nil && proof.Binding.Input.Ref.TaskID == evidenceTask &&
				record.Equal(proof.Binding.Input.Ref.RunID, proof.Binding.RunID) {
				covered := rev.State == "verified" && *rev.Revision <= proof.Binding.Input.Revision
				rev.Covered = &covered
			}
			row.Provenance = append(row.Provenance, rev)
		}
		if suggestion, ok := suggestions[criterion.ID]; ok && suggestion.Kind == "worker_suggestion" &&
			suggestion.Task == evidenceTask && suggestion.Event > 0 && contract.ValidID(string(suggestion.Run), "run") {
			suggestion.Task = id
			row.Provenance = append(row.Provenance, suggestion)
		}
	}
}

func acceptanceRevisions(id ports.TaskID, spec ports.SHA256, inputs []ports.InputRecord) map[string][]ports.AcceptanceSource {
	revisions := make(map[string][]ports.AcceptanceSource)
	inactive := make(map[string]string)
	for i, in := range inputs {
		if record.VerifyInput(contract.Codec{}, in, id, ports.Revision(i+1)) != nil {
			continue
		}
		if in.Withdraws != "" {
			inactive[in.Withdraws] = "withdrawn"
		}
		if in.Supersedes != "" {
			inactive[in.Supersedes] = "superseded"
		}
	}
	for i, in := range inputs {
		ref := in.SourceRef
		if !contract.AcceptanceInputReference(ref) || !contract.ValidToken(ref.Locator) {
			continue
		}
		if ref.Project != string(id) || record.VerifyInput(contract.Codec{}, in, id, ports.Revision(i+1)) != nil ||
			ref.ExcerptSHA256 != contract.SHA256([]byte(in.Text)) {
			revisions[ref.Locator] = append(revisions[ref.Locator], ports.AcceptanceSource{Kind: "input_revision", State: "invalid_binding"})
			continue
		}
		state := "verified"
		switch {
		case inactive[in.ID] != "":
			state = inactive[in.ID]
		case ref.Checksum != string(spec):
			state = "stale_spec"
		}
		revisions[ref.Locator] = append(revisions[ref.Locator], ports.AcceptanceSource{Kind: "input_revision",
			State: state, Task: id, InputID: in.ID, Revision: &in.Revision, Digest: in.Digest})
	}
	return revisions
}
