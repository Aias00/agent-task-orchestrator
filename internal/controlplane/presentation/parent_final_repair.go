package presentation

import (
	"slices"
	"sort"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

const finalRepairLimit = 5

type FinalRepairGuidance struct {
	Kind          string               `json:"kind"`
	Final         OverviewMemberStatus `json:"final"`
	RunID         *ports.RunID         `json:"run_id,omitempty"`
	Generation    ports.Generation     `json:"generation"`
	Evidence      ParentEvidenceLink   `json:"evidence"`
	ReviewSection ports.ReviewSection  `json:"review_section,omitempty"`
	ReviewState   string               `json:"review_evidence_state,omitempty"`
	ReviewID      int64                `json:"review_id,omitempty"`
	ReviewGroupID int64                `json:"group_id,omitempty"`
	Failures      []FinalRepairFailure `json:"failures,omitempty"`
	Truncated     bool                 `json:"truncated,omitempty"`
	CanRecheck    bool                 `json:"can_recheck,omitempty"`
	CanResolve    bool                 `json:"can_resolve,omitempty"`
	Reverify      bool                 `json:"reverify_final_after_rebuild,omitempty"`
}

type FinalRepairFailure struct {
	Criterion  string                 `json:"criterion_id"`
	ReceiptID  string                 `json:"receipt_id"`
	Mapping    string                 `json:"mapping"`
	Candidates []FinalRepairCandidate `json:"candidates,omitempty"`
}

type FinalRepairCandidate struct {
	Member      OverviewMemberStatus   `json:"member"`
	Downstream  []OverviewMemberStatus `json:"downstream,omitempty"`
	Retained    []OverviewMemberStatus `json:"retained,omitempty"`
	CanResume   bool                   `json:"can_resume,omitempty"`
	CanAddInput bool                   `json:"can_add_input,omitempty"`
}

// OverviewRequirementCoverage keeps status-visible mappings and requires
// evidence access before displaying results and receipt IDs.
func OverviewRequirementCoverage(rows []ports.RequirementCoverage, allowed func(ports.ActionHint) bool) []ports.RequirementCoverage {
	has := func(op ports.Operation, id ports.TaskID) bool {
		return allowed(ports.ActionHint{Operation: op, Target: ports.TaskTarget{TaskID: id}})
	}
	out := slices.Clone(rows)
	for i := range out {
		row := &out[i]
		row.Status = "pending"
		row.Contributions = []ports.RequirementEvidence{}
		for _, child := range rows[i].Contributions {
			if !has(ports.OpStatus, child.TaskID) {
				continue
			}
			if !has(ports.OpEvidence, child.TaskID) {
				child = ports.RequirementEvidence{TaskID: child.TaskID, ChildKey: child.ChildKey,
					CriterionID: child.CriterionID, Status: "pending"}
			}
			if child.Status == "passed" {
				row.Status = "child_evidence_final_pending"
			}
			row.Contributions = append(row.Contributions, child)
		}
		if row.FinalEvidence != nil {
			id := row.FinalEvidence.TaskID
			if has(ports.OpStatus, id) && has(ports.OpEvidence, id) {
				row.Status = row.FinalEvidence.Status
			} else {
				row.FinalEvidence = nil
			}
		}
	}
	return out
}

// FinalRepair uses the durable checkpoint and current requirement receipts.
// Coverage mappings describe responsibility clues for an operator's decision.
func FinalRepair(p ports.ParentSnapshot, coverage []ports.RequirementCoverage, review *ports.FinalReviewRejection,
	allowed func(ports.ActionHint) bool,
) *FinalRepairGuidance {
	final := p.Final
	has := func(op ports.Operation, id ports.TaskID) bool {
		return allowed(ports.ActionHint{Operation: op, Target: ports.TaskTarget{TaskID: id}})
	}
	if p.Stop || p.Status != "blocked" || final.Task.ID == "" ||
		!has(ports.OpStatus, final.Task.ID) || !has(ports.OpEvidence, final.Task.ID) {
		return nil
	}
	out := &FinalRepairGuidance{Final: overviewIdentity(final), RunID: final.RunID, Generation: final.Generation,
		Evidence: ParentEvidenceLink{TaskID: final.Task.ID}}
	if final.State == "integration_conflict" {
		out.Kind, out.Evidence.Section = "integration_conflict", ports.EvidenceManifest
		out.CanResolve = has(ports.OpResolve, final.Task.ID)
		return out
	}
	if final.State != "blocked" || final.RunID == nil || final.Manifest == nil || final.Input.Pending {
		return nil
	}
	switch stringField(final.Document, "error") {
	case "REVIEW_CHANGES_REQUESTED":
		out.Kind, out.Evidence.Section = "review_changes_requested", ports.EvidenceReviews
		out.ReviewState, out.ReviewSection = "unverified", ports.ReviewGroups
		if reviewer := p.Definition.Spec.Reviewer; reviewer != nil && len(reviewer.Members) == 0 {
			out.ReviewSection = ports.ReviewLegacy
		}
		if review != nil {
			out.ReviewState, out.ReviewSection = "current", ports.ReviewFindings
			out.ReviewID, out.ReviewGroupID = review.ReviewID, review.GroupID
		}
		out.Reverify = true
		return out
	case string(ports.ErrVerificationEnvironment):
		out.Kind, out.Evidence.Section = "verification_environment", ports.EvidenceChecks
		out.CanRecheck = has(ports.OpRecheck, p.Task.ID)
		return out
	case "CHECKS_FAILED":
		out.Kind, out.Evidence.Section = "checks_failed", ports.EvidenceChecks
		out.Reverify = true
		out.CanRecheck = has(ports.OpRecheck, p.Task.ID)
	default:
		return nil
	}

	members := make(map[string]ports.ChildSnapshot, len(p.Children))
	for _, ch := range p.Children {
		if ch.Task.ID != "" && has(ports.OpStatus, ch.Task.ID) {
			members[ch.Task.ChildName] = ch
		}
	}
	criteria := make(map[string]ports.Criterion, len(p.Definition.Spec.Contract.Acceptance))
	for _, criterion := range p.Definition.Spec.Contract.Acceptance {
		criteria[criterion.ID] = criterion
	}
	dependents := make(map[string][]string, len(p.Definition.Children))
	for _, def := range p.Definition.Children {
		for _, upstream := range def.DependsOn {
			dependents[upstream] = append(dependents[upstream], def.Name)
		}
	}
	for _, row := range coverage {
		criterion, known := criteria[row.ID]
		receipt := row.FinalEvidence
		if !known || criterion.Kind != ports.CommandCriterion ||
			receipt == nil || receipt.Status != "failed" || receipt.Source != ports.ProofHostCheck ||
			receipt.TaskID != final.Task.ID || receipt.CriterionID != row.ID || receipt.ReceiptID == "" ||
			!record.Equal(receipt.RunID, final.RunID) || !record.Equal(receipt.Generation, &final.Generation) {
			continue
		}
		if len(out.Failures) == finalRepairLimit {
			out.Truncated = true
			break
		}
		failure := FinalRepairFailure{Criterion: row.ID, ReceiptID: receipt.ReceiptID, Mapping: "no_visible_mapping"}
		if criterion.FinalOnly {
			failure.Mapping = "final_only"
		} else {
			addRepairCandidates(out, &failure, p, row.Contributions, members, dependents, allowed)
		}
		out.Failures = append(out.Failures, failure)
	}
	return out
}

func addRepairCandidates(out *FinalRepairGuidance, failure *FinalRepairFailure, p ports.ParentSnapshot,
	contributions []ports.RequirementEvidence, members map[string]ports.ChildSnapshot, dependents map[string][]string, allowed func(ports.ActionHint) bool,
) {
	seen := make(map[ports.TaskID]bool)
	for _, contribution := range contributions {
		ch := members[contribution.ChildKey]
		id := ch.Task.ID
		if id == "" || id != contribution.TaskID || seen[id] {
			continue
		}
		seen[id] = true
		failure.Mapping = "visible_candidates"
		if len(seen) > 1 {
			failure.Mapping = "multiple_visible_candidates"
		}
		if len(failure.Candidates) == finalRepairLimit {
			out.Truncated = true
			break
		}
		target := ports.TaskTarget{TaskID: p.Task.ID, ChildTaskID: &id}
		candidate := FinalRepairCandidate{
			Member: overviewIdentity(ch),
			CanResume: ch.State == "passed" && allowed(ports.ActionHint{Operation: ports.OpResume, Target: target}) &&
				allowed(ports.ActionHint{Operation: ports.OpResume, Target: ports.TaskTarget{TaskID: id}}),
			CanAddInput: allowed(ports.ActionHint{Operation: ports.OpInputAdd, Target: ports.TaskTarget{TaskID: id}}),
		}
		downstream := visibleRepairDescendants(ch.Task.ChildName, members, dependents)
		// Classify against the full closure before trimming either list.
		// Missing siblings make the complement unknowable to this caller.
		if len(members) == len(p.Definition.Children) {
			affected := map[ports.TaskID]bool{id: true}
			for _, item := range downstream {
				affected[item.TaskID] = true
			}
			for _, other := range p.Children {
				if affected[other.Task.ID] || other.State != "passed" || other.Manifest == nil ||
					checkpointProduct(other) == nil || inputGap(other) ||
					!allowed(ports.ActionHint{Operation: ports.OpEvidence, Target: ports.TaskTarget{TaskID: other.Task.ID}}) {
					continue
				}
				if len(candidate.Retained) == finalRepairLimit {
					out.Truncated = true
					break
				}
				candidate.Retained = append(candidate.Retained, overviewIdentity(other))
			}
		}
		if len(downstream) > finalRepairLimit {
			out.Truncated = true
			downstream = downstream[:finalRepairLimit]
		}
		candidate.Downstream = downstream
		failure.Candidates = append(failure.Candidates, candidate)
	}
}

func visibleRepairDescendants(root string, members map[string]ports.ChildSnapshot, dependents map[string][]string) []OverviewMemberStatus {
	seen := map[string]bool{root: true}
	queue := []string{root}
	var out []OverviewMemberStatus
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]
		for _, downstream := range dependents[name] {
			if seen[downstream] {
				continue
			}
			seen[downstream] = true
			queue = append(queue, downstream)
			if member, visible := members[downstream]; visible {
				out = append(out, overviewIdentity(member))
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ChildKey < out[j].ChildKey })
	return out
}
