package task

import (
	"slices"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// StatusFacts carries authorized observations used by the shared status view.
// A stale remote sample may retain its reported state and must mark Current false.
type StatusFacts struct {
	Task                    ports.TaskSummary
	RunID                   *ports.RunID
	ReportedState           string
	HasExecution            bool
	Stop                    bool
	Current                 bool
	AuthorityIdle           bool
	Source                  string
	ObservedAt              *time.Time
	StageID                 string
	NoProgressStreak        int
	OpenQuestions           int
	QuestionsKnown          bool
	ReviewBudgetOpen        bool
	Recoverable             bool
	BlockedBy               []string
	Dependencies            []ports.DependencyExplanation
	Inputs                  ports.InputProgress
	Criteria                []ports.CriterionEvidence
	ManualUnverified        bool
	ReviewerConfigured      *bool
	VerificationResponsible string
}

type StatusExplanation struct {
	ports.Explanation
	ReportedState    string
	Verified         bool
	Stop             bool
	RunID            *ports.RunID
	Responsible      string
	ReasonCategory   string
	Source           string
	At               *time.Time
	RecordedAt       time.Time
	Inputs           ports.InputProgress
	HostChecks       string
	Review           string
	ManualAcceptance string
	ActionNames      []string // Baseline names corresponding to NextActions.
}

func CompletedWithFailedChecks(t ports.TaskSummary) bool {
	return t.State == "completed" && t.Blocker != nil && *t.Blocker == "CHECKS_FAILED"
}

// LandingRepairCandidate reports whether a failed host publication can be
// continued through a landing repair pass.
func LandingRepairCandidate(h *ports.GitPublication) bool {
	return h != nil && h.Reason != nil &&
		(*h.Reason == ports.ErrLandingRepairRequired ||
			*h.Reason == ports.ErrHostGitConflict && h.Conflict != nil && h.Conflict.Category == "text_merge_conflict")
}

func Explain(f StatusFacts) StatusExplanation {
	status := string(f.Task.State)
	if status == "" {
		status = "unknown"
	}
	state := f.ReportedState
	if state == "" {
		state = "unknown"
	}
	stopped := f.Stop || status == "stopped" || status == "stop_requested"
	terminal := TerminalState(status)
	idle := oneOf(state, "idle", "stopped", "verified", "blocked") && (f.Current || f.AuthorityIdle)
	raw := ""
	if f.Task.Blocker != nil {
		raw = string(*f.Task.Blocker)
	}
	productAllowed := oneOf(status, "passed", "completed", "awaiting_acceptance")
	checks, review, manual := acceptanceStatus(f, productAllowed)
	code := valueOr(raw, "UNKNOWN")
	phase, responsible, actions := "unknown", "operator", []string{"inspect_evidence"}
	active := oneOf(state, "active", "running")

	switch {
	case f.Task.ForegroundClosure != nil:
		phase, responsible, actions, code = "completed", "", []string{}, "FOREGROUND_CLOSED"
	case offlineReason(raw):
		if raw == "NODE_UNAVAILABLE" {
			phase = "node_offline"
		}
		actions = []string{"inspect_node"}
	case !stopped && !oneOf(status, "queued", "completed") && raw == "HOST_FINALIZATION_PENDING":
		phase, responsible, code = "finalization", "execution_host", "HOST_FINALIZATION_PENDING"
	case oneOf(status, "queued", "pending", "reserved", "launching", "retry_pending") && !stopped:
		phase, responsible, code, actions = "queued", "scheduler", valueOr(raw, "QUEUED"), []string{}
		if len(f.BlockedBy) > 0 || slices.ContainsFunc(f.Dependencies, func(d ports.DependencyExplanation) bool {
			return d.Reason != "" || !oneOf(d.State, "passed", "completed")
		}) {
			phase, code = "dependency_wait", "DEPENDENCIES_PENDING"
		}
	case !terminal && (status == "waiting_input" && oneOf(f.Source, "cluster_snapshot", "parent_checkpoint", "node_read") &&
		(!f.QuestionsKnown || f.OpenQuestions == 0 && !idle) ||
		oneOf(status, "unknown", "dispatch_unknown", "reconciling", "stopping", "stop_requested") ||
		state == "unknown" && (f.RunID != nil || f.HasExecution && !oneOf(status, "passed", "completed", "stopped", "awaiting_acceptance"))):
		fallback := "EXECUTION_UNKNOWN"
		if stopped {
			fallback = "STOP_REQUESTED"
		} else {
			actions = append(actions, "stop")
		}
		code = valueOr(raw, fallback)
	case status == "stopped" || stopped && !oneOf(status, "passed", "completed"):
		phase, code = "stopped", "STOPPED"
		actions = []string{}
		if f.OpenQuestions > 0 {
			responsible, actions = "human", []string{"inspect_inbox", "answer"}
		} else if idle {
			actions = []string{"resume"}
		}
	case f.ReviewBudgetOpen && f.OpenQuestions > 0 && oneOf(status, "blocked", "waiting_input"):
		phase, responsible, review, actions = "waiting_human", "human", "awaiting_review_budget", []string{"inspect_inbox", "answer"}
		code = "REVIEW_CHANGES_REQUESTED"
	case f.OpenQuestions > 0 || oneOf(status, "waiting_input", "awaiting_acceptance"):
		phase, responsible = "waiting_human", "human"
		if status == "awaiting_acceptance" {
			code, actions = "MANUAL_REQUIRED", []string{"accept"}
		} else if f.QuestionsKnown && f.OpenQuestions == 0 && idle {
			code, responsible, actions = "ANSWER_RECORDED", "controller", []string{"resume"}
		} else {
			code, actions = valueOr(raw, "NEEDS_INPUT"), []string{"inspect_inbox", "answer"}
		}
	case oneOf(status, "passed", "completed"):
		phase, responsible, actions, code = "completed", "", []string{}, "COMPLETED"
		if f.ManualUnverified {
			manual, actions = "unknown", []string{"inspect_evidence"}
		} else if manual == "pending" {
			responsible, actions = "human", []string{"accept"}
		}
	case raw == string(ports.ErrInputPending):
		phase, responsible = "input_pending", "controller"
		if idle {
			actions = []string{"resume"}
		}
	case raw == "REPEATED_NO_PROGRESS" || active && f.NoProgressStreak > 0:
		phase, code = "no_progress", "REPEATED_NO_PROGRESS"
		if active {
			actions = append(actions, "stop")
		}
	case f.StageID == "host_finalization":
		phase, responsible = "finalization", "execution_host"
	case raw == string(ports.ErrHostCheckHandoffPending) || raw == string(ports.ErrHostCheckCapabilityMissing):
		phase, responsible = "host_checks", "execution_host"
	case raw == string(ports.ErrVerificationEnvironment):
		phase, responsible = "host_checks", "execution_host"
		if idle {
			actions = append(actions, "recheck")
		}
	case f.StageID == "verify" || oneOf(raw, "CHECKS_FAILED", "CHECKS_REQUIRED", "GUARDRAIL_VIOLATION"):
		phase, responsible, code = "host_checks", valueOr(f.VerificationResponsible, "execution_host"), valueOr(raw, "HOST_CHECKS_RUNNING")
	case status == "blocked" && !active && (raw == "REVIEW_CHANGES_REQUESTED" || oneOf(f.StageID, "review", "review_rework")):
		phase, responsible = "blocked", "operator"
		if idle {
			actions = append(actions, "resume")
		}
	case oneOf(f.StageID, "review", "review_rework") || oneOf(raw, "REVIEW_REQUIRED", "REVIEW_CHANGES_REQUESTED", "REVIEW_BLOCKED"):
		phase, responsible, code = "review", "reviewer", valueOr(raw, "REVIEW_RUNNING")
	case active && f.StageID != "":
		phase, responsible, actions, code = "worker_running", "worker", append(actions, "stop"), valueOr(raw, "WORKER_RUNNING")
	case oneOf(status, "preparing", "integrating", "resetting", "invalidating", "integration_conflict"):
		phase, responsible = "integration", "scheduler"
		if status == "integration_conflict" {
			actions = append(actions, "resolve")
		}
	case oneOf(status, "blocked", "invalidated"):
		phase = "blocked"
	case status == "running" && f.Task.Task.Kind == ports.ParentTask:
		phase, responsible, actions = "orchestrating", "scheduler", append(actions, "stop")
	}

	if !terminal && f.Recoverable && state == "unknown" {
		phase, responsible, actions = "unknown", "human", []string{"inspect_evidence", "recover"}
	}
	if phase == "review" && f.Current && active && f.StageID == "review" {
		review = "reviewing"
	}
	if code == "AUTH_BLOCKED" {
		code = "AUTH_EVIDENCE_UNKNOWN"
	}
	category := reasonCategory(code)
	if oneOf(category, "authentication", "executable", "capability") {
		responsible = "operator"
	}
	observed := "unknown"
	if f.Current {
		if active {
			observed = "active"
		} else if oneOf(state, "idle", "verified", "waiting_input", "blocked", "stopped", "settled") {
			observed = "idle"
		}
	}
	hints := make([]ports.ActionHint, 0, len(actions))
	for _, name := range actions {
		target := ports.TaskTarget{TaskID: f.Task.Task.ID}
		if name == "stop" && f.Task.Task.ParentID != nil {
			target.TaskID = *f.Task.Task.ParentID
		}
		hints = append(hints, ports.ActionHint{Operation: actionOperation(name), Reason: code, Target: target})
	}
	at := f.ObservedAt
	if at == nil && !f.Task.Updated.IsZero() {
		recorded := f.Task.Updated
		at = &recorded
	}
	return StatusExplanation{
		Explanation:   ports.Explanation{State: observed, Reason: code, Phase: phase, NextActions: hints, Dependencies: f.Dependencies},
		ReportedState: state, Verified: f.Current && observed != "unknown", Stop: stopped, RunID: f.RunID,
		Responsible: responsible, ReasonCategory: category, Source: f.Source, At: at, RecordedAt: f.Task.Updated,
		Inputs: f.Inputs, HostChecks: checks, Review: review, ManualAcceptance: manual, ActionNames: actions,
	}
}

func acceptanceStatus(f StatusFacts, productAllowed bool) (checks, review, manual string) {
	checks, review, manual = "unknown", "unknown", "unknown"
	commands, manuals, failed, commandsPassed, manualsPassed := 0, 0, 0, 0, 0
	for _, criterion := range f.Criteria {
		switch criterion.Criterion.Kind {
		case ports.CommandCriterion:
			commands++
			if criterion.State == "passed" {
				commandsPassed++
			} else if criterion.State == "failed" {
				failed++
			}
		case ports.ManualCriterion:
			manuals++
			if criterion.State == "passed" {
				manualsPassed++
			}
		}
	}
	if f.Criteria != nil {
		switch {
		case commands == 0:
			checks = "not_configured"
		case failed > 0:
			checks = "failed"
		case commandsPassed == commands:
			checks = "passed"
		default:
			checks = "pending"
		}
	}
	if f.ReviewerConfigured != nil && !*f.ReviewerConfigured {
		review = "disabled"
	}
	switch {
	case productAllowed && manuals > 0 && manualsPassed == manuals:
		manual = "accepted"
	case manuals > 0:
		manual = "pending"
	case f.Criteria != nil:
		manual = "not_configured"
	}
	return
}

func actionOperation(name string) ports.Operation {
	switch name {
	case "inspect_evidence":
		return ports.OpEvidence
	case "inspect_inbox":
		return ports.OpInbox
	case "inspect_node":
		return ports.OpNodes
	default:
		return ports.Operation(name)
	}
}

func offlineReason(reason string) bool {
	return oneOf(reason, "NODE_UNAVAILABLE", "CLUSTER_UNAVAILABLE", "NODE_TIMEOUT", "NODE_PROTOCOL_ERROR", "NODE_IDENTITY_MISMATCH", "NODE_AUTH_REQUIRED")
}

func reasonCategory(code string) string {
	switch {
	case code == "AUTH_BLOCKED":
		return "authentication"
	case code == "NODE_AUTH_REQUIRED":
		return "node_authentication"
	case oneOf(code, "INVALID_PROTOCOL", "SESSION_MISMATCH", "DSH_INVALID_FINAL_RESULT", "DSH_NOT_COMPLETED", "ACPX_BRIDGE_FAILED",
		"ACPX_PROTOCOL_ERROR", "UNSUPPORTED_PROTOCOL", "NODE_PROTOCOL_ERROR", "NODE_IDENTITY_MISMATCH") || strings.HasPrefix(code, "DSH_INVALID_"):
		return "protocol"
	case oneOf(code, "EXECUTABLE_UNAVAILABLE", string(ports.ErrProviderExecutableMismatch), string(ports.ErrProviderProbeFailed)):
		return "executable"
	case oneOf(code, "UNSUPPORTED_CAPABILITY", "SANDBOX_UNAVAILABLE"):
		return "capability"
	case offlineReason(code):
		return "connectivity"
	case code == "TIMEOUT" || strings.HasSuffix(code, "_TIMEOUT"):
		return "timeout"
	case oneOf(code, "PROCESS_ERROR", "WORKER_FAILED", "LAUNCH_FAILED"):
		return "process"
	default:
		return ""
	}
}

func oneOf(s string, options ...string) bool { return slices.Contains(options, s) }

func valueOr(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}
