package presentation

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/credential"
)

// Suppress whole sensitive strings rather than returning a partial command,
// launch argument, private URI or a machine path.
var privateStallText = regexp.MustCompile(`(?i)(^|[[:space:]("'])[/~]|[a-z]:[\\/]|://|-----BEGIN|[\r\n]|\b(password|secret|token|bearer|authorization|api[_-]?key)\b`)

func stallText(value string) string {
	if len(value) > 1024 || privateStallText.MatchString(value) || credential.Contains(value) || credential.RedactAssignments(value) != value {
		return "[redacted]"
	}
	return value
}

// Sanitize before RPC and reapply at the authority before either export.
// Never serialize provider responses, question text, command argv or probes.
func SanitizeStall(o *task.StallObservation, protected ...string) {
	cleanText := func(value string) string {
		for _, token := range protected {
			if token != "" && strings.Contains(value, token) {
				return "[redacted]"
			}
		}
		return stallText(value)
	}
	f := &o.Facts
	for i := range f.Missing {
		f.Missing[i].Criterion = cleanText(f.Missing[i].Criterion)
	}
	o.Goal = cleanText(o.Goal)
	if o.Goal == "[redacted]" && !slices.ContainsFunc(f.Missing, func(g task.StallGap) bool { return g.Scope == "goal" }) {
		f.Missing = append(f.Missing, task.StallGap{Scope: "goal", Reason: "goal_redacted"})
	}
	if f.Historical {
		f.Question = nil
	}

	if f.Author != nil && cleanText(f.Author.ID) != f.Author.ID {
		f.Author.ID = ""
		f.Missing = append(f.Missing, task.StallGap{Scope: "identity", Reason: "author_redacted", Ref: &f.Author.Ref})
	}
	if f.Question != nil {
		f.Question.Kind = cleanText(f.Question.Kind)
		f.Question.Text = "请核实待答事项"
		f.Question.Options = nil
		if f.Question.Kind == ports.ReviewBudgetQuestion {
			f.Question.Text = "是否追加独立审阅轮次？"
		}
	}
	if d := f.Diagnostic; d != nil {
		f.Diagnostic = &ports.CheckDiagnostic{Code: d.Code, ExitCode: d.ExitCode, CommandIndex: d.CommandIndex}
	}
	if v := f.Verification; v != nil {
		v.Responsible = cleanText(v.Responsible)
		v.Action, v.Reason = cleanText(v.Action), cleanText(v.Reason)
		for i := range v.Issues {
			issue := &v.Issues[i]
			issue.Identifiers, issue.Probe = nil, nil
			issue.Criterion = cleanText(issue.Criterion)
			issue.ReceiptID = cleanText(issue.ReceiptID)
			issue.Basis = cleanText(issue.Basis)
			issue.ExitClass = cleanText(issue.ExitClass)
			issue.Responsible = cleanText(issue.Responsible)
		}
	}
	for i := range o.Checks {
		o.Checks[i].Criterion = cleanText(o.Checks[i].Criterion)
		switch o.Checks[i].Command {
		case "go …", "node …", "npm …", "pnpm …", "yarn …", "pytest …", "python3 …", "cargo …", "make …", "sh …", "bash …":
		default:
			o.Checks[i].Command = "command check"
		}
	}
	for i := range f.Rounds {
		r := &f.Rounds[i]
		for j, name := range r.Files {
			r.Files[j] = cleanText(name)
			if r.Files[j] != name {
				r.DiffComplete = false
				if !slices.ContainsFunc(f.Missing, func(g task.StallGap) bool {
					return g.Reason == "redacted_path" && g.Ref != nil && g.Ref.Dispatch == r.Ref.Dispatch && g.Ref.Run == r.Ref.Run
				}) {
					f.Missing = append(f.Missing, task.StallGap{Scope: "diff", Reason: "redacted_path", Ref: &r.Ref})
				}
			}
		}
	}
	for i := range f.Reviews {
		v := &f.Reviews[i]
		for j, b := range v.Blockers {
			clean := task.StallBlocker{File: cleanText(b.File), Title: cleanText(b.Title), Category: cleanText(b.Category)}
			if clean != b {
				v.Complete = false
				f.Missing = append(f.Missing, task.StallGap{Scope: "review", Reason: "redacted_finding", Ref: &v.Ref})
			}
			v.Blockers[j] = clean
		}
	}
	for i := range f.Reviewers {
		if cleanText(f.Reviewers[i].ID) != f.Reviewers[i].ID {
			f.Reviewers[i].ID = ""
			f.Missing = append(f.Missing, task.StallGap{Scope: "identity", Reason: "reviewer_redacted", Ref: &f.Reviewers[i].Ref})
		}
	}
}

type StallMember struct {
	Reason        ports.ErrorCode               `json:"reason,omitempty"`
	StopRequested bool                          `json:"stop_requested,omitempty"`
	Binding       task.StallBinding             `json:"binding"`
	State         string                        `json:"state"`
	Product       ports.ProductID               `json:"retained_product_id,omitempty"`
	Revalidation  *task.StallRevalidation       `json:"revalidation_state,omitempty"`
	Last          *task.StallRevalidation       `json:"last_revalidation,omitempty"`
	Waiting       []ports.DependencyExplanation `json:"waiting_for,omitempty"`
	Affected      []ports.TaskID                `json:"affected_dependents,omitempty"`
	Missing       []task.StallGap               `json:"missing_evidence,omitempty"`
}

type stallAttempt struct {
	task.StallDelta
	Before       ports.GitOID `json:"before_tree,omitempty"`
	After        ports.GitOID `json:"after_tree,omitempty"`
	DiffComplete bool         `json:"diff_complete"`
	ChangedFiles []string     `json:"changed_files"`
}

func stallAttempts(deltas []task.StallDelta, rounds []task.StallRound) []stallAttempt {
	attempts := make([]stallAttempt, 0, len(deltas))
	byDispatch := make(map[ports.EventID]task.StallRound, len(rounds))
	for _, r := range rounds {
		byDispatch[r.Ref.Dispatch] = r
	}
	for _, delta := range deltas {
		r := byDispatch[delta.Ref.Dispatch]
		a := stallAttempt{StallDelta: delta, Before: r.Before, After: r.After}
		a.DiffComplete = r.DiffComplete && r.Before != "" && r.After != "" && (r.Before == r.After) == (len(r.Files) == 0)
		if a.DiffComplete {
			a.ChangedFiles = append([]string{}, r.Files...)
		}
		attempts = append(attempts, a)
	}
	return attempts
}

// StallView projects the decision once. The copyable text is serialized from
// the same public object, so no field can bypass the evidence allowlist.
func StallView(target ports.TaskBinding, o task.StallObservation, members []StallMember) (ports.EvidenceView, error) {
	SanitizeStall(&o)
	d := task.DiagnoseStall(o.Facts)
	public := map[string]any{
		"binding":             d.Binding,
		"state":               d.State,
		"reason":              d.Reason,
		"stage_id":            d.Stage,
		"retry":               d.Retry,
		"verification_only":   d.VerificationOnly,
		"verification":        d.Verification,
		"policy":              d.Policy,
		"failure_event_id":    d.FailureEvent,
		"diagnostic":          d.Diagnostic,
		"pending_question":    d.Question,
		"review_history":      d.ReviewHistory,
		"review_continuation": d.Continuation,
		"retained_product_id": d.RetainedProduct,
		"revalidation_state":  d.Revalidation,
		"last_revalidation":   d.LastRevalidation,
		"affected_dependents": d.AffectedDependents,
		"waiting_for":         d.WaitingFor,
		"category":            d.Category,
		"recommended_action":  d.RecommendedAction,
		"alternative_actions": d.AlternativeActions,
		"remaining_budget":    d.RemainingBudget,
		"constraints":         d.Constraints,
		"attribution":         d.Attribution,
		"uncertainty":         d.Uncertainty,
		"repeated_kind":       d.Retry.RepeatedKind,
		"no_progress_streak":  d.Retry.Streak,
		"evidence_refs":       d.Refs,
		"missing_evidence":    d.Missing,
		"author_worker":       d.Author,
		"reviewers_to_recuse": d.ReviewersToRecuse,
		"open_blockers":       d.OpenBlockers,
		"attempt_deltas":      stallAttempts(d.AttemptDeltas, o.Facts.Rounds),
		"failed_checks":       o.Checks,
		"goal":                o.Goal,
		"event_watermark":     o.Watermark,
		"historical":          d.Historical,
		"summary_reasons":     d.SummaryReasons,
	}
	if d.Verification != nil && d.Verification.Policy.Effective() == ports.VerificationFingerprintV1 {
		issues := make([]map[string]any, 0, len(d.Verification.Issues))
		for _, issue := range d.Verification.Issues {
			var remaining *int
			if issue.Attribution == ports.VerificationImplementation {
				left := max(0, 1-issue.AutoReworks)
				remaining = &left
			}
			issues = append(issues, map[string]any{"criterion_id": issue.Criterion, "normalized_fingerprint": issue.Fingerprint,
				"auto_reworks": issue.AutoReworks, "auto_reworks_left": remaining, "environment_rechecks": issue.EnvironmentRechecks})
		}
		public["fingerprint_budget"] = issues
	}

	attribution := "证据不足，暂无法归因"
	switch d.Attribution {
	case ports.VerificationHostEnvironment:
		attribution = "已确认宿主原因"
	case ports.VerificationImplementation:
		attribution = "已确认实现原因"
	}

	public["attribution_text"] = attribution
	public["action_required"] = (slices.Contains(d.Constraints, "awaiting_acceptance") || slices.Contains(d.Constraints, "input_pending") || d.RecommendedAction != "" && d.RecommendedAction != "none") && !d.Historical
	switch {
	case d.Historical:
	case slices.Contains(d.Constraints, "stop_requested"):
		public["stop_requested"] = true
	case slices.Contains(d.Constraints, "awaiting_acceptance"):
		public["pending_decision"] = "请人工验收当前产物。"
	case slices.Contains(d.Constraints, "input_pending"):
		public["pending_decision"] = "请核实并交付待处理的任务输入。"
	case d.Question != nil:
		public["pending_decision"] = d.Question.Text
	case d.RecommendedAction == "consider_worker_takeover":
		public["pending_decision"] = "请人工确定合适的接手人及后续独立审阅者。"
	case d.RecommendedAction == "inspect_retained_evidence" && d.Author == nil &&
		slices.Contains([]string{"review_loop", "execution_loop", "check_loop"}, d.Category):
		public["pending_decision"] = "核实原作者、已参与审阅者与可用证据后，决定是否换会话或安排接手。"
	}

	public["recusal_notice"] = "接手实现的审阅者须回避后续独立审阅。身份缺失时须人工核实。"
	if members != nil {
		public["members"] = members
	}
	if d.Historical {
		public["historical_notice"] = "仅供回溯"

		public["recommended_action"] = "none"

		public["alternative_actions"] = []string{}
	}
	exportable := !slices.ContainsFunc(d.Missing, func(g task.StallGap) bool { return g.Critical || g.Scope == "binding" || g.Scope == "snapshot" })
	result := map[string]any{"stall_diagnosis": public, "exportable": exportable}
	if members != nil {
		result["members"] = members
	}
	if exportable {
		result["takeover_brief"] = public
		raw, err := json.MarshalIndent(public, "", "  ")
		if err != nil {
			return ports.EvidenceView{}, err
		}
		result["takeover_text"] = strings.TrimSpace(string(raw))
	}
	doc, err := json.Marshal(result)
	return ports.EvidenceView{Target: target, Section: ports.EvidenceStallDiagnosis, Document: doc}, err
}

func StallMembers(rows []task.StallFacts) []StallMember {
	result := make([]StallMember, 0, len(rows))
	for _, f := range rows {
		result = append(result, StallMember{Binding: f.Binding, Reason: f.Reason, StopRequested: f.StopRequested, State: string(f.State), Product: f.RetainedProduct, Revalidation: f.Revalidation, Last: f.LastRevalidation, Waiting: f.WaitingFor, Affected: f.AffectedDependents, Missing: f.Missing})
	}
	return result
}
