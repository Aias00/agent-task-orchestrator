package task

import (
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// A protected path can change during checks. The resulting invalidation
// belongs to the check dispatch, unlike a pre-check guardrail verdict.
func (d *StallDiagnosis) invalidatedBatch() bool {
	v := d.Verification
	if v == nil || v.Dispatch == nil || len(v.Issues) != 1 {
		return false
	}
	i := v.Issues[0]
	return i.Criterion == "@check_batch" && i.Attribution == ports.VerificationUnknown &&
		i.Code == d.Reason && (i.Code == ports.ErrProductChanged || i.Code == ports.ErrGuardrailViolation)
}

// The attempt's worker dispatch and the check dispatch are different events.
// A check dispatch or a guardrail event, but never both, anchors a decision.
func (d *StallDiagnosis) boundVerification(event ports.EventID) bool {
	b, v := d.Binding, d.Verification
	if b.Run == "" || b.Attempt < 1 || b.Product == "" || b.InputRevision == nil || v.Event <= 0 ||
		b.Run != v.Run || b.Attempt != v.Attempt || b.Product != v.Product || *b.InputRevision != v.InputRevision {
		return false
	}
	if event < 1 || v.Event <= event {
		return false
	}
	if v.Dispatch != nil {
		return v.Guardrail == nil && *v.Dispatch == event &&
			(d.invalidatedBatch() || d.Reason != ports.ErrGuardrailViolation && d.Reason != ports.ErrProductChanged)
	}
	return v.Guardrail != nil && *v.Guardrail == event && d.Reason != ports.ErrProductChanged && d.Reason != "CHECKS_FAILED" && d.Reason != ports.ErrVerificationEnvironment
}

func (d *StallDiagnosis) invalidDecision(reason string) (StallDiagnosis, bool) {
	d.gap("verification", reason, true, nil)
	return d.reconcile(reason), true
}

// The disposition is authoritative. Accumulated counts describe the issue
// after the decision, so a count of one can also be the just-approved repair.
func (d *StallDiagnosis) verificationAdvice(f StallFacts, kind, category string) (StallDiagnosis, bool) {
	v := d.Verification
	guard := kind == "guardrail"
	loop, failure := "check_loop", "check_failure"
	if guard {
		loop, failure = "guardrail_loop", "guardrail_failure"
	}
	policy := f.Policy.Effective()
	if v != nil {
		if f.Policy != "" && v.Policy.Effective() != policy || guard != (v.Guardrail != nil) {
			return d.invalidDecision("conflicting_verification_source")
		}
		policy = v.Policy.Effective()
	}
	fingerprint := policy == ports.VerificationFingerprintV1
	if !fingerprint && policy != ports.VerificationObserveV1 {
		return d.invalidDecision("unknown_policy")
	}
	host := d.Reason == ports.ErrVerificationEnvironment || fingerprint && !guard && f.Diagnostic != nil &&
		f.Diagnostic.ExitCode == -1 && ports.IsCheckEnvironmentCode(f.Diagnostic.Code)
	if v == nil {
		if host {
			d.Attribution = ports.VerificationHostEnvironment
			d.constrain("host_recheck")
			d.gap("verification", "missing_disposition", false, nil)
			return d.decide("environment", stallWait), true
		}
		if fingerprint {
			return d.invalidDecision("required_disposition_missing")
		}
		d.SummaryReasons = append(d.SummaryReasons, "legacy_retry_evidence")
		if category == "" {
			return d.decide(failure, stallInspect), true
		}
		return StallDiagnosis{}, false
	}

	d.SummaryReasons = append(d.SummaryReasons, v.Action, v.Reason)
	if v.RepairAuthorized != (v.Action == "worker_rework") || len(v.Issues) == 0 {
		return d.invalidDecision("authorization_or_issues_inconsistent")
	}
	environment, unknown, consumed := false, false, false
	for _, issue := range v.Issues {
		if issue.Criterion == "" || issue.Fingerprint == "" || issue.AutoReworks < 0 || issue.EnvironmentRechecks < 0 {
			return d.invalidDecision("invalid_issue")
		}
		switch issue.Attribution {
		case ports.VerificationHostEnvironment:
			environment = true
		case ports.VerificationUnknown:
			unknown = true
		case ports.VerificationImplementation:
		default:
			return d.invalidDecision("unknown_issue_attribution")
		}
		if fingerprint && v.RepairAuthorized && issue.AutoReworks != 1 {
			return d.invalidDecision("invalid_authorized_rework_count")
		}
		consumed = consumed || issue.AutoReworks > 0
	}
	if host && v.Action != "host_recheck" || fingerprint && environment != (v.Action == "host_recheck") ||
		fingerprint && !environment && unknown != (v.Reason == "diagnosis_required") {
		return d.invalidDecision("conflicting_attribution")
	}
	if !unknown && !environment {
		d.Attribution = ports.VerificationImplementation
	}
	switch v.Action {
	case "host_recheck":
		if !fingerprint || v.Reason != "structured_host_error" || guard {
			return d.invalidDecision("invalid_host_recheck")
		}
		d.Attribution = ports.VerificationHostEnvironment
		d.constrain("host_recheck")
		return d.decide("environment", stallWait), true
	case "worker_rework":
		if d.invalidatedBatch() || v.Reason != "verification_retry_available" || d.VerificationOnly || category != "" ||
			oneOf(string(d.Reason), "CHECKS_FAILED", "GUARDRAIL_VIOLATION", "REPEATED_NO_PROGRESS") {
			return d.invalidDecision("contradictory_repair_authorization")
		}
		return d.decide("not_stalled", "none"), true
	case "controller_review":
		d.constrain("automatic_rework_unavailable")
		switch v.Reason {
		case "diagnosis_required":
			if !fingerprint {
				return d.invalidDecision("unsupported_diagnosis")
			}
			d.Attribution = ports.VerificationUnknown
			return d.decide(failure, stallInspect), true
		case "fingerprint_rework_consumed":
			if !fingerprint || !consumed {
				return d.invalidDecision("unconfirmed_consumption")
			}
			d.constrain("fingerprint_rework_consumed")
			if guard {
				return d.decide(loop, stallScope), true
			}
			return d.decide(loop, stallInspect), true
		case "verification_retry_unavailable":
			if fingerprint && consumed {
				return d.invalidDecision("conflicting_consumption")
			}
			if category == "" && !d.VerificationOnly {
				d.gap("verification", "retry_restriction_unknown", false, nil)
				d.Attribution = ports.VerificationUnknown
			}
			if category == "" {
				category = failure
			}
			return d.decide(category, stallInspect), true
		}
	}
	return d.invalidDecision("unknown_disposition")
}
