package task

import (
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

const (
	stallInspect  = "inspect_retained_evidence"
	stallWait     = "wait_environment_and_recheck"
	stallScope    = "revisit_design_or_scope"
	stallSession  = "same_worker_fresh_session"
	stallTakeover = "consider_worker_takeover"
)

func (d *StallDiagnosis) constrain(reason string) {
	if !slices.Contains(d.Constraints, reason) {
		d.Constraints = append(d.Constraints, reason)
	}
}

func (d *StallDiagnosis) remaining(scope string, used, limit *int) *int {
	if used == nil || limit == nil || *used < 0 || *limit < 1 {
		if used != nil || limit != nil {
			d.gap(scope, "incomplete_or_invalid_counter", false, nil)
		}
		return nil
	}
	if *used > *limit {
		d.gap(scope, "counter_exceeds_limit", false, nil)
	}
	left := max(0, *limit-*used)
	return &left
}

func (d *StallDiagnosis) budgets() {
	c := d.Retry.StallCounters
	d.RemainingBudget = StallBudget{
		StallCounters:    c,
		VerificationLeft: d.remaining("verification_budget", c.VerificationFailures, c.MaxAttempts),
		ExecutionLeft:    d.remaining("execution_budget", c.ExecutionFailures, c.MaxExecutionFailures),
		ReviewLeft:       d.remaining("review_budget", c.ReviewReworks, c.MaxReviewRounds),
	}
	if c.ReviewApplicable != nil && !*c.ReviewApplicable {
		// The stage also carries a default review limit without a reviewer.
		d.RemainingBudget.ReviewLeft = nil
	}
}

func (d *StallDiagnosis) decide(category, action string) StallDiagnosis {
	d.Category = category
	d.SummaryReasons = append(d.SummaryReasons, category)
	if !d.Historical {
		d.RecommendedAction = action
	}
	return *d
}

func (d *StallDiagnosis) reconcile(reason string) StallDiagnosis {
	if !slices.ContainsFunc(d.Missing, func(g StallGap) bool { return g.Critical }) {
		d.gap("snapshot", reason, true, nil)
	}
	d.Attribution = ports.VerificationUnknown
	d.constrain("reconciliation_required")
	d.SummaryReasons = append(d.SummaryReasons, reason)
	return d.decide("reconcile_first", "reconcile_state")
}

func (d *StallDiagnosis) observeProduct() StallDiagnosis {
	r := d.Revalidation
	d.constrain("product_revalidation")
	if r.Failures < 1 || !oneOf(string(r.Last), string(ports.ErrBusy), string(ports.ErrNodeTimeout),
		string(ports.ErrNodeUnavailable), string(ports.ErrClusterUnavailable)) {
		return d.reconcile("unconfirmed_product_read")
	}
	if r.MaxAttempts != nil {
		if *r.MaxAttempts < 1 || (r.Failures < *r.MaxAttempts) != (r.Next != nil) {
			return d.reconcile("inconsistent_observation_schedule")
		}
	} else if r.Next == nil {
		d.gap("revalidation", "observation_limit_unknown", false, nil)
		return d.decide("environment", stallInspect)
	}
	if r.Next != nil {
		d.SummaryReasons = append(d.SummaryReasons, "observation_scheduled")
		return d.decide("environment", stallWait)
	}
	d.SummaryReasons = append(d.SummaryReasons, "observation_retries_exhausted", "confirm_before_resuming_product_observation")
	return d.decide("environment", stallInspect)
}

func repeatedCategory(kind string) string {
	switch kind {
	case "review_blocker":
		return "review_loop"
	case "checks":
		return "check_loop"
	case "guardrail":
		return "guardrail_loop"
	case "execution_failure":
		return "execution_loop"
	}
	return ""
}

// RepeatedLimitReached is shared with the runtime pause gate. The stage
// already contains the effective limit; a missing observation has no default.
func RepeatedLimitReached(kind string, streak, limit int) bool {
	return streak > 0 && kind != "" && limit > 0 && streak >= limit
}

func (d *StallDiagnosis) repeatedLimit() bool {
	r := d.Retry
	if r.Streak == nil || r.MaxNoProgress == nil {
		if r.RepeatedKind != "" || d.Reason == "REPEATED_NO_PROGRESS" {
			d.gap("retry", "missing_threshold_or_streak", false, nil)
		}
		return false
	}
	return RepeatedLimitReached(r.RepeatedKind, *r.Streak, *r.MaxNoProgress)
}

// A stage may retain the previous failure while another stage blocks. Only
// the counter governing the actual pause can impose a budget constraint.
func (d *StallDiagnosis) failureKind() string {
	if d.invalidatedBatch() {
		return "checks"
	}
	switch d.Reason {
	case "REVIEW_CHANGES_REQUESTED":
		return "review_blocker"
	case "WORKER_FAILED":
		return "execution_failure"
	case "REPEATED_NO_PROGRESS":
		return d.Retry.RepeatedKind
	case "CHECKS_FAILED", ports.ErrVerificationEnvironment:
		return "checks"
	case ports.ErrGuardrailViolation:
		return "guardrail"
	}
	if d.Verification != nil {
		if d.Verification.Guardrail != nil {
			return "guardrail"
		}
		return "checks"
	}
	if d.Reason == "" && d.State == "blocked" {
		switch d.Stage {
		case "review":
			return "review_blocker"
		case "verify":
			if d.FailureEvent > 0 || d.Diagnostic != nil {
				return "checks"
			}
		case "implement":
			return "execution_failure"
		}
	}
	return ""
}

func (d *StallDiagnosis) activeBudget(kind string) (*int, string) {
	b := d.RemainingBudget
	switch kind {
	case "review_blocker":
		return b.ReviewLeft, "review_budget"
	case "checks", "guardrail":
		return b.VerificationLeft, "verification_budget"
	case "execution_failure":
		return b.ExecutionLeft, "execution_budget"
	}
	return nil, ""
}

func (d *StallDiagnosis) loopAdvice(f StallFacts) string {
	switch d.Retry.RepeatedKind {
	case "review_blocker":
		return d.repairAdvice(true, false)
	case "checks":
		return d.repairAdvice(false, f.RepairEligible)
	case "guardrail":
		return stallScope
	case "execution_failure":
		if d.Author == nil || slices.ContainsFunc(d.Missing, func(g StallGap) bool {
			return oneOf(g.Scope, "identity", "execution", "history") && d.affectsRecent(g, 1)
		}) {
			return stallInspect
		}
		if f.PersistentWorkerFault {
			return stallTakeover
		}
		if f.SessionFault {
			return stallSession
		}
		d.gap("execution", "fault_origin_unconfirmed", false, nil)
	}
	return stallInspect
}

// Absence of a run needs an explicit snapshot kind. Never infer a parent
// from an empty run field or promote a question's planned run to execution.
func (d *StallDiagnosis) bindSnapshot(dependencyHold bool) {
	b := d.Binding
	unstarted := b.ParentGraph && b.Child == "" || b.Undispatched && b.Child != "" || b.PlannedRun != ""
	needsRun := b.Attempt > 0 || b.Dispatch > 0 || d.Verification != nil ||
		!unstarted && d.Revalidation == nil && !dependencyHold && oneOf(string(d.State), "blocked", "running", "failed")
	if b.Run != "" {
		d.Binding.PlannedRun = ""
	}
	if b.Task == "" || b.Revision == nil || b.Child != "" && b.Generation == nil || b.Run == "" && needsRun {
		d.gap("binding", "missing_snapshot_identity", true, nil)
	}
	q := d.Question
	if q == nil || q.Closed || TerminalState(string(d.State)) {
		d.Question = nil
		return
	}
	expected := b.Run
	if expected == "" {
		expected = b.PlannedRun
	}
	if !b.sameTarget(q.Ref) || q.Ref.Run != expected || q.ID == "" || b.Run == "" && q.Ref.Event < 1 {
		d.Question = nil
		d.gap("question", "unbound_question", true, &q.Ref)
		return
	}
	d.constrain("pending_question")
}

// DiagnoseStall projects one immutable, normalized observation. The caller
// owns authorization, version fences, history joins and redaction. No ledger
// counts, decisions, retry state or question answers are advanced here.
func DiagnoseStall(f StallFacts) StallDiagnosis {
	d := StallDiagnosis{
		StallEvidence: f.StallEvidence, Attribution: ports.VerificationUnknown,
		Constraints: []string{}, SummaryReasons: []string{}, AlternativeActions: []string{},
		RecommendedAction: "none",
		Policy:            f.Policy.Effective(), FailureEvent: f.FailureEvent,
		SessionFault: f.SessionFault, PersistentWorkerFault: f.PersistentWorkerFault, RepairEligible: f.RepairEligible,
	}
	if f.Policy == "" && f.Verification != nil {
		d.Policy = f.Verification.Policy.Effective()
	}
	if f.Diagnostic != nil {
		d.Diagnostic = &StallDiagnostic{Code: f.Diagnostic.Code, ExitCode: f.Diagnostic.ExitCode}
	}
	d.Missing = slices.Clone(f.Missing)
	if d.Missing == nil {
		d.Missing = []StallGap{}
	}
	d.budgets()
	d.history(f.Rounds, f.Reviews)
	d.participants(f.Reviewers)
	d.bindSnapshot(f.DependencyHold)
	// Recovery moves the observation into history. The current pin and its
	// dependents still require a matching product even after recovery.
	active := d.Revalidation != nil
	conflict := d.RetainedProduct != "" && d.Binding.Product != "" && d.Binding.Product != d.RetainedProduct
	if conflict || active && d.RetainedProduct == "" {
		d.gap("product", "unconfirmed_retained_product", active, &StallEvidenceRef{StallBinding: d.Binding, Source: "revalidation"})
		d.RetainedProduct, d.Revalidation, d.AffectedDependents = "", nil, nil
	}
	if f.Verification != nil && !d.boundVerification(f.FailureEvent) {
		d.Verification = nil
		d.gap("verification", "unbound_decision", true, nil)
	}
	if f.Reason == "REPEATED_NO_PROGRESS" {
		phase := f.Retry.RepeatedKind
		contradiction := f.Stage == "review" && phase != "review_blocker" ||
			f.Stage == "verify" && !oneOf(phase, "guardrail", "checks") ||
			f.Stage == "implement" && phase != "execution_failure"
		if contradiction || f.Retry.Progress != nil && *f.Retry.Progress {
			d.gap("retry", "inconsistent_pause", true, nil)
		}
	}
	if f.StopRequested || f.State == "stop_requested" || f.State == "stopping" {
		d.Question = nil
		d.RepairEligible = false
		d.constrain("stop_requested")
	}
	if f.State == "" || UnknownActionState(string(f.State), &f.Reason) || f.State == "reconciling" ||
		UnknownActionState(string(f.Uncertainty), &f.Uncertainty) ||
		f.Reason == ports.ErrBindingChanged || slices.ContainsFunc(d.Missing, func(g StallGap) bool { return g.Critical }) {
		d.gap("snapshot", "state_or_binding_unconfirmed", true, nil)
		return d.reconcile("uncertain_snapshot")
	}
	if slices.Contains(d.Constraints, "stop_requested") {
		return d.decide("not_stalled", "none")
	}
	if f.Reason == ports.ErrProductChanged {
		d.constrain("product_changed")
	}
	if f.Reason == ports.ErrInputPending {
		d.constrain("input_pending")
		return d.decide("unknown", "none")
	}
	if NeedsManualAcceptance(string(f.State), &f.Reason) {
		d.constrain("awaiting_acceptance")
		return d.decide("unknown", "none")
	}
	if f.Binding.Child != "" && !f.DependencyHold && f.Revalidation == nil {
		switch f.State {
		case "invalidating", "invalidated", "resetting", "resuming", "launching", "retry_pending", "pending", "queued", "waiting_input":
			d.constrain(string(f.State))
			return d.decide("not_stalled", "none")
		}
	}
	if f.Revalidation != nil {
		return d.observeProduct()
	}
	if f.DependencyHold {
		d.constrain("dependency_hold")
		if len(f.WaitingFor) == 0 {
			d.gap("dependencies", "upstream_unavailable", false, nil)
		}
		return d.decide("dependency_wait", "none")
	}
	if f.VerificationOnly {
		d.constrain("verification_only")
	}
	if TerminalState(string(f.State)) || f.State == "passed" {
		return d.decide("not_stalled", "none")
	}
	if f.State != "blocked" && f.State != "failed" && d.Question == nil && d.Verification == nil {
		return d.decide("not_stalled", "none")
	}
	return d.pauseAdvice(f)
}

func (d *StallDiagnosis) pauseAdvice(f StallFacts) StallDiagnosis {
	kind := d.failureKind()
	repeated := d.repeatedLimit() && kind == d.Retry.RepeatedKind
	category := ""
	if repeated && d.State == "blocked" {
		category = repeatedCategory(kind)
		d.constrain("repeated_limit_reached")
		d.SummaryReasons = append(d.SummaryReasons, kind)
	}
	left, dimension := d.activeBudget(kind)
	if kind == "review_blocker" && f.Retry.ReviewApplicable != nil && !*f.Retry.ReviewApplicable {
		return d.reconcile("review_not_configured")
	}
	if dimension != "" && left == nil {
		d.gap(dimension, "remaining_unknown", false, nil)
	}
	exhausted := left != nil && *left == 0
	if exhausted {
		d.constrain(dimension + "_exhausted")
		if category == "" {
			category = "budget_exhausted"
		}
	}
	if oneOf(kind, "checks", "guardrail") {
		if result, handled := d.verificationAdvice(f, kind, category); handled {
			return result
		}
	}
	if category == "" {
		category = "unknown"
	}
	if d.Question != nil {
		if d.Question.Kind == ports.ReviewBudgetQuestion && kind == "review_blocker" && exhausted &&
			f.Reason == "REVIEW_CHANGES_REQUESTED" && !f.VerificationOnly && *f.Retry.ReviewReworks == *f.Retry.MaxReviewRounds {
			return d.decide(category, "decide_review_budget")
		}
		return d.decide(category, stallInspect)
	}
	if exhausted || left == nil || f.VerificationOnly || !repeated || category == "unknown" {
		return d.decide(category, stallInspect)
	}
	if f.Reason != "REPEATED_NO_PROGRESS" || f.State != "blocked" {
		d.gap("retry", "pause_not_confirmed", false, nil)
		return d.decide(category, stallInspect)
	}
	return d.decide(category, d.loopAdvice(f))
}
