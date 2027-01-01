// Package notice projects settled task facts into bounded intervention messages.
package notice

import (
	"encoding/json"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// BlockerSignal compares admitted facts independently of their rendered summary.
// The caller supplies the occurrence, destination and responsibility bindings.
func BlockerSignal(code ports.ErrorCode, facts ports.NoticeEvidence) ports.SHA256 {
	if facts.Reason != code {
		return ""
	}
	e := Normalize(facts)
	var checkpoint string
	if checkpoints[facts.Checkpoint] != "" {
		checkpoint = facts.Checkpoint
	}
	e.Reason = ""
	if e == (ports.NoticeEvidence{}) && checkpoint == "" {
		return ""
	}
	fields := []any{e.Worker, e.Checks, e.Policy, e.ReviewBudget, e.Landing, e.Repeat, checkpoint}
	if e.ReadOnlyFailure != "" {
		fields = append(fields, e.ReadOnlyFailure)
	}
	if e.RetryExhausted {
		fields = append(fields, "transport_retries_exhausted")
	}
	signal, _ := contract.Digest(fields)
	return signal
}

// HostCheckSignal tracks changes in the required action. Observing the
// checker process does not change the lease or its responsible party.
func HostCheckSignal(g ports.HostCheckGuidance) []any {
	phase := g.Phase
	if g.State == ports.HostHandoffClaimed && phase == "host_check_running" {
		phase = "host_check_claimed"
	}
	return []any{g.Open, g.State, phase, g.Owner, g.Assignee, g.HostResult}
}

// WorkerReport receives only the detail admitted to worker_finished.
// Version 1 identifies a category. Its other fields do not bind a gap to an object.
func WorkerReport(d *ports.WorkerBlockerDetails) string {
	if d == nil || d.Version != 1 || len(d.Missing) == 0 {
		return ""
	}
	switch d.Category {
	case "permission", "missing_evidence", "missing_interface", "dependency":
		return d.Category
	}
	return ""
}

// DecisionTopic uses the action policy's recorded operation. Clarification
// topics require a structured binding that the question text does not supply.
func DecisionTopic(q ports.Question) string {
	if q.Kind == "action_policy" {
		switch q.Reason {
		case "ACTION_POLICY_APPROVAL:" + string(ports.PolicyHostCheck):
			return "host_check"
		case "ACTION_POLICY_APPROVAL:" + string(ports.PolicyGitPublication):
			return "git_publication"
		case "ACTION_POLICY_APPROVAL:" + string(ports.PolicyTaskAdmission):
			return "task_admission"
		}
		return "policy"
	}
	return ""
}

func ValidDecisionTopic(topic string) bool {
	return decisions[topic] != ""
}

// RunFacts requires a settled blocker and rejects STOP and partial records.
func RunFacts(run *ports.RunRecord, reason *ports.ErrorCode) ports.NoticeEvidence {
	if run == nil || run.State != ports.RunSettled || run.Stop || run.FinishedAt == nil ||
		run.Outcome == nil || *run.Outcome != "blocked" || reason == nil || !ports.Equal(run.Reason, reason) {
		return ports.NoticeEvidence{}
	}
	return Settled(run.Stage, &run.Binding.RunID, *reason)
}

// Settled reads the optional projection from the stage written with settlement.
// A retry, a reason change or a legacy stage cannot inherit a previous report.
func Settled(raw ports.JSONDocument, run *ports.RunID, reason ports.ErrorCode) ports.NoticeEvidence {
	var doc struct {
		Run   ports.RunID          `json:"run_id"`
		State string               `json:"state"`
		Facts ports.NoticeEvidence `json:"notice_evidence"`
	}
	if run == nil || *run == "" || len(raw) > 64<<10 || json.Unmarshal(raw, &doc) != nil ||
		doc.Run != *run || doc.State != "blocked" || doc.Facts.Reason != reason {
		return ports.NoticeEvidence{}
	}
	return Normalize(doc.Facts)
}

// Normalize removes unrelated facts before they cross the run boundary.
func Normalize(f ports.NoticeEvidence) ports.NoticeEvidence {
	out := ports.NoticeEvidence{Reason: f.Reason, RetryExhausted: f.RetryExhausted}
	switch f.Reason {
	case "MUTATION_VIOLATION":
		switch f.ReadOnlyFailure {
		case "fingerprint_changed", "verification_error", "missing_witness", "baseline_mismatch":
			out.ReadOnlyFailure = f.ReadOnlyFailure
		default:
			return ports.NoticeEvidence{}
		}
	case ports.ErrForbidden:
		if f.Policy == ports.PolicyHostCheck || f.Policy == ports.PolicyGitPublication {
			out.Policy = f.Policy
		}
	case ports.ErrLandingRepairBlocked:
		if landingStages[f.Landing] != "" {
			out.Landing = f.Landing
		}
		fallthrough
	case "WORKER_BLOCKED":
		if workerReports[f.Worker] != "" {
			out.Worker = f.Worker
		}
	case "REVIEW_CHANGES_REQUESTED", "REVIEW_FEEDBACK_TOO_LARGE", "REVIEW_BLOCKED", "REVIEW_REQUIRED":
		out.ReviewBudget = f.Reason == "REVIEW_CHANGES_REQUESTED" && f.ReviewBudget
		if f.Checks == "passed" {
			out.Checks = f.Checks
		}
	case "REPEATED_NO_PROGRESS":
		if repeatedStages[f.Repeat] != "" {
			out.Repeat = f.Repeat
		}
	case "WORKER_FAILED":
		if f.Repeat == "repair_exhausted" {
			out.Repeat = f.Repeat
		}
	case "CHECKS_FAILED":
		if f.Checks == "failed" {
			out.Checks = f.Checks
		}
	default:
		if !out.RetryExhausted {
			return ports.NoticeEvidence{}
		}
	}
	return out
}

func TransportRecovery(run *ports.RunRecord) *ports.NoticeRecovery {
	var d struct {
		Run      ports.RunID           `json:"run_id"`
		Recovery *ports.NoticeRecovery `json:"transport_recovery"`
	}
	if run == nil || run.Stop || json.Unmarshal(run.Stage, &d) != nil || d.Run != run.Binding.RunID ||
		d.Recovery == nil || d.Recovery.Event <= 0 || d.Recovery.Failures < 1 || d.Recovery.Limit < d.Recovery.Failures {
		return nil
	}
	switch d.Recovery.State {
	case "scheduled":
		if run.State != ports.RunRunning || d.Recovery.Next == nil || d.Recovery.Failures >= d.Recovery.Limit {
			return nil
		}
	case "retrying":
		if run.State != ports.RunRunning || d.Recovery.Failures >= d.Recovery.Limit {
			return nil
		}
	case "exhausted":
		if run.State != ports.RunSettled || d.Recovery.Failures != d.Recovery.Limit || run.Reason == nil || *run.Reason != d.Recovery.Reason {
			return nil
		}
	case "resolved", "interrupted":
	default:
		return nil
	}
	d.Recovery.Remaining = d.Recovery.Limit - d.Recovery.Failures
	if len(d.Recovery.Reason) > 80 || strings.ContainsFunc(string(d.Recovery.Reason), func(c rune) bool {
		return !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_')
	}) {
		d.Recovery.Reason = ""
	}
	return d.Recovery
}

// Observation carries only public enums across the DAG checkpoint.
// Parent incidents can outlive the run which supplied their evidence.
type Observation struct {
	Run        ports.RunID          `json:"run_id"`
	Generation ports.Generation     `json:"generation"`
	Evidence   ports.NoticeEvidence `json:"facts"`
}

// ReadObservation isolates optional evidence from the authoritative checkpoint.
// A typed decoder can populate some fields even when it returns an error.
func ReadObservation(raw []byte, run *ports.RunID, generation ports.Generation, reason ports.ErrorCode) ports.NoticeEvidence {
	var o Observation
	if len(raw) == 0 || len(raw) > 4096 || json.Unmarshal(raw, &o) != nil {
		return ports.NoticeEvidence{}
	}
	return o.For(run, generation, reason)
}

func (o Observation) For(run *ports.RunID, generation ports.Generation, reason ports.ErrorCode) ports.NoticeEvidence {
	if run == nil || *run == "" || *run != o.Run || o.Generation != generation || o.Evidence.Reason != reason {
		return ports.NoticeEvidence{}
	}
	return Normalize(o.Evidence)
}
