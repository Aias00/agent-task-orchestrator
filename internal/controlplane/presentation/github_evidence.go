package presentation

import (
	"encoding/json"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type PRTask struct {
	Blocker        *ports.ErrorCode `json:"blocker,omitempty"`
	Task           ports.TaskID     `json:"task_id"`
	State          ports.TaskState  `json:"state"`
	Run            ports.RunID      `json:"run_id,omitempty"`
	Product        ports.ProductID  `json:"product_id,omitempty"`
	ReviewRun      ports.RunID      `json:"review_run_id,omitempty"`
	PublicationRun ports.RunID      `json:"publication_run_id,omitempty"`
	Round          int              `json:"review_round,omitempty"`
	Verdict        string           `json:"verdict,omitempty"`
	Checks         []PRHostCheck    `json:"host_checks"`
	Commit         ports.GitOID     `json:"commit,omitempty"`
	Comparison     string           `json:"comparison"`
	Accepted       bool             `json:"accepted"`
}

type PRHostCheck struct {
	Criterion string `json:"criterion"`
	State     string `json:"state"`
}

// PRTaskEvidence binds host checks to the accepted product even when the
// publication run differs from its producer. Never compare a tree with a head.
func PRTaskEvidence(row ports.TaskRecord, run *ports.RunRecord, checks []ports.CheckReceipt, criteria []ports.CriterionEvidence, review, panel ports.JSONDocument, head string) PRTask {
	binding := row.Summary.Task
	out := PRTask{Task: binding.ID, State: row.Summary.State, Blocker: row.Summary.Blocker, Comparison: "incomparable", Checks: []PRHostCheck{}}
	if task.CompletedWithFailedChecks(row.Summary) {
		out.State = "blocked"
	}
	if run == nil || run.Binding.Task.ID != out.Task || run.Binding.RunID == "" || !record.Equal(run.Binding.Task.Generation, binding.Generation) {
		return out
	}
	out.Run = run.Binding.RunID
	product := row.Product
	if product == nil || product.Run.RunID == "" || product.Run.Task.ID != out.Task || !record.Equal(product.Run.Task.Generation, binding.Generation) || !contract.ValidProduct(product.ID) {
		return out
	}
	published := row.HostGit != nil && row.HostGit.State == ports.EffectApplied &&
		row.HostGit.Candidate.Product.ID == product.ID && row.HostGit.Candidate.Product.Base == product.Base &&
		row.HostGit.Candidate.Run.Task.ID == out.Task && record.Equal(row.HostGit.Candidate.Run.Task.Generation, binding.Generation) && row.HostGit.Candidate.Run.RunID != "" &&
		record.Equal(row.HostGit.RefHead, &row.HostGit.Candidate.Commit)

	if product.Run.RunID != out.Run && (!published || row.HostGit.Candidate.Run.RunID != out.Run) {
		// A failed recheck leaves the previously settled product in the row.
		// Show only failures attributable to this run, never its predecessor's approval.
		for _, check := range checks {
			b := check.Proof.Binding
			if !check.Superseded && check.State == "failed" && check.Proof.Source == ports.ProofHostCheck &&
				b.TaskID == out.Task && record.Equal(b.RunID, &out.Run) {
				out.Checks = append(out.Checks, PRHostCheck{Criterion: check.Criterion, State: check.State})
			}
		}
		return out
	}
	out.Product = product.ID
	ready := row.Summary.State == "completed" && row.Summary.Blocker == nil && !row.Stop && !run.Stop &&
		run.State == ports.RunSettled && run.Outcome != nil && *run.Outcome == "completed" &&
		product.Base == row.Spec.Base && product.Base != "" &&
		(row.HostGit == nil || published) && (!row.Spec.Contract.CommitOnCompletion || published)
	// VerificationSnapshot has already checked attempt, inputs and check files.
	// A raw passed receipt alone cannot establish applicability.
	required := row.Spec.Contract.Acceptance
	ready = ready && len(criteria) == len(required) && (row.Spec.Reviewer == nil || row.Reviewer != nil)
	for i, c := range criteria {
		if c.Criterion.Kind == ports.CommandCriterion {
			out.Checks = append(out.Checks, PRHostCheck{Criterion: c.Criterion.ID, State: c.State})
		}
		if i >= len(required) || c.Criterion.ID != required[i].ID || c.Criterion.Kind != required[i].Kind ||
			c.State != "passed" || c.Source == nil {
			ready = false
			continue
		}
		b := c.Source.Binding
		if b.TaskID != out.Task || !record.Equal(b.ProductID, &product.ID) || !record.Equal(b.Base, &product.Base) ||
			b.RunID == nil || *b.RunID == "" {
			ready = false
			continue
		}
		switch c.Criterion.Kind {
		case ports.CommandCriterion:
			ready = ready && c.Source.Source == ports.ProofHostCheck &&
				(*b.RunID == out.Run || published && row.HostGit.Candidate.Run.RunID == out.Run && *b.RunID == product.ProducingRun)
		case ports.ManualCriterion:
			ready = ready && c.Source.Source == ports.ProofHuman && *b.RunID == out.Run &&
				row.Acceptance != nil && row.Acceptance.Task.ID == out.Task && record.Equal(row.Acceptance.Task.Generation, binding.Generation) && record.Equal(row.Acceptance.RunID, b.RunID) &&
				!task.ManualActionPending(row)
		default:
			ready = false
		}
	}
	commit := product.Commit
	if published && row.HostGit.RefHead != nil {
		commit = row.HostGit.RefHead
		out.PublicationRun = row.HostGit.Candidate.Run.RunID
	} else if commit == nil {
		commit = product.RetainedCommit
	}
	if row.Reviewer != nil {
		out.Round, out.Verdict, out.ReviewRun = prApproval(row, run, review, panel)
		ready = ready && out.Verdict == "approve"
	}

	out.Accepted = ready
	if commit != nil && contract.ValidOID(*commit) && strings.Trim(string(*commit), "0") != "" {
		out.Commit = *commit
	}
	if out.Accepted && out.Commit != "" && len(head) == len(out.Commit) && strings.Trim(head, "0") != "" && contract.ValidOID(ports.GitOID(head)) {
		out.Comparison = "diverged"
		if string(out.Commit) == head {
			out.Comparison = "aligned"
		}
	}
	return out
}

// StatusReviews binds the reviewer configuration and product. A checks-only
// recheck may retain an earlier usable approval for this same product.
func prApproval(row ports.TaskRecord, run *ports.RunRecord, review, panel ports.JSONDocument) (int, string, ports.RunID) {
	raw := review
	group := len(row.Reviewer.Members) > 0
	if group {
		raw = panel
	}
	var r struct {
		Product  ports.ProductID `json:"product_id"`
		Run      ports.RunID     `json:"run_id"`
		Round    int             `json:"round"`
		Verdict  string          `json:"verdict"`
		Current  bool            `json:"current"`
		Complete bool            `json:"complete"`
		Usable   bool            `json:"approval_usable"`
	}
	if json.Unmarshal(raw, &r) != nil || r.Product != row.Product.ID || r.Run == "" || group && !r.Complete {
		return 0, "", ""
	}
	if !r.Current {
		if run.Kind != ports.RunRecheck || run.Preparation == nil || !run.Preparation.ChecksOnly || !r.Usable {
			return 0, "", ""
		}
	} else if r.Run != row.Product.Run.RunID {
		return 0, "", ""
	}
	if r.Verdict == "approve" && !r.Usable {
		return 0, "", ""
	}
	return r.Round, r.Verdict, r.Run
}
