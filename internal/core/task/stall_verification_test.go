package task

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestStallVerification(t *testing.T) {
	for _, tc := range []struct {
		name                          string
		change                        func(*StallFacts, *ports.VerificationDisposition, *ports.VerificationIssue)
		category, action, attribution string
	}{
		{"guardrail", func(f *StallFacts, v *ports.VerificationDisposition, i *ports.VerificationIssue) {
			f.Reason = ports.ErrGuardrailViolation
			v.Guardrail, v.Dispatch = v.Dispatch, nil
			i.Criterion = "@guardrails"
			i.Code = ports.ErrGuardrailViolation
		}, "guardrail_loop", stallScope, "implementation"},
		{"environment", func(f *StallFacts, v *ports.VerificationDisposition, i *ports.VerificationIssue) {
			f.Reason = ports.ErrVerificationEnvironment
			v.Action, v.Reason = "host_recheck", "structured_host_error"
			i.Attribution = ports.VerificationHostEnvironment
		}, "environment", stallWait, "host_environment"},
		{"unknown", func(f *StallFacts, v *ports.VerificationDisposition, i *ports.VerificationIssue) {
			v.Reason = "diagnosis_required"
			i.Attribution = ports.VerificationUnknown
		}, "check_failure", stallInspect, "unknown"},
		{"unavailable", func(f *StallFacts, v *ports.VerificationDisposition, i *ports.VerificationIssue) {
			v.Reason = "verification_retry_unavailable"
			i.AutoReworks = 0
		}, "check_failure", stallInspect, "unknown"},
		{"spent", func(f *StallFacts, v *ports.VerificationDisposition, i *ports.VerificationIssue) {
			v.Reason = "verification_retry_unavailable"
			i.AutoReworks = 0
			f.Retry.VerificationFailures = pointer(3)
		}, "budget_exhausted", stallInspect, "implementation"},
		{"only", func(f *StallFacts, v *ports.VerificationDisposition, i *ports.VerificationIssue) {
			v.Reason = "verification_retry_unavailable"
			i.AutoReworks = 0
			f.VerificationOnly = true
		}, "check_failure", stallInspect, "implementation"},
		{"authorized", func(f *StallFacts, v *ports.VerificationDisposition, i *ports.VerificationIssue) {
			f.State = "running"
			f.Reason = ""
			v.Action, v.Reason, v.RepairAuthorized = "worker_rework", "verification_retry_available", true
		}, "not_stalled", "none", "implementation"},
		{"no authority", func(f *StallFacts, v *ports.VerificationDisposition, i *ports.VerificationIssue) {
			v.Action, v.Reason = "worker_rework", "verification_retry_available"
		}, "reconcile_first", "reconcile_state", "unknown"},
		{"reused authority", func(f *StallFacts, v *ports.VerificationDisposition, i *ports.VerificationIssue) {
			v.RepairAuthorized = true
		}, "reconcile_first", "reconcile_state", "unknown"},
		{"unknown pair", func(f *StallFacts, v *ports.VerificationDisposition, i *ports.VerificationIssue) {
			v.Reason = "unexpected"
		}, "reconcile_first", "reconcile_state", "unknown"},
		{"missing issue", func(f *StallFacts, v *ports.VerificationDisposition, i *ports.VerificationIssue) { v.Issues = nil }, "reconcile_first", "reconcile_state", "unknown"},
		{"missing event", func(f *StallFacts, v *ports.VerificationDisposition, i *ports.VerificationIssue) {
			f.Verification = nil
		}, "reconcile_first", "reconcile_state", "unknown"},
		{"guardrail and check", func(f *StallFacts, v *ports.VerificationDisposition, i *ports.VerificationIssue) {
			v.Guardrail = v.Dispatch
		}, "reconcile_first", "reconcile_state", "unknown"},
		{"no source", func(f *StallFacts, v *ports.VerificationDisposition, i *ports.VerificationIssue) { v.Dispatch = nil }, "reconcile_first", "reconcile_state", "unknown"},
		{"aggregate latest run", func(f *StallFacts, v *ports.VerificationDisposition, i *ports.VerificationIssue) { v.Run = "other" }, "reconcile_first", "reconcile_state", "unknown"},
		{"aggregate latest product", func(f *StallFacts, v *ports.VerificationDisposition, i *ports.VerificationIssue) { v.Product = "other" }, "reconcile_first", "reconcile_state", "unknown"},
		{"attempt", func(f *StallFacts, v *ports.VerificationDisposition, i *ports.VerificationIssue) { v.Attempt++ }, "reconcile_first", "reconcile_state", "unknown"},
		{"input", func(f *StallFacts, v *ports.VerificationDisposition, i *ports.VerificationIssue) { v.InputRevision++ }, "reconcile_first", "reconcile_state", "unknown"},
		{"event", func(f *StallFacts, v *ports.VerificationDisposition, i *ports.VerificationIssue) { f.FailureEvent++ }, "reconcile_first", "reconcile_state", "unknown"},
		{"policy", func(f *StallFacts, v *ports.VerificationDisposition, i *ports.VerificationIssue) {
			v.Policy = ports.VerificationObserveV1
		}, "reconcile_first", "reconcile_state", "unknown"},
		{"counter conflict", func(f *StallFacts, v *ports.VerificationDisposition, i *ports.VerificationIssue) { i.AutoReworks = 0 }, "reconcile_first", "reconcile_state", "unknown"},
		{"reason only", func(f *StallFacts, v *ports.VerificationDisposition, i *ports.VerificationIssue) {
			f.Verification = nil
			f.Reason = ports.ErrVerificationEnvironment
		}, "environment", stallWait, "host_environment"},
		{"structured diagnostic", func(f *StallFacts, v *ports.VerificationDisposition, i *ports.VerificationIssue) {
			f.Verification = nil
			f.Diagnostic = &ports.CheckDiagnostic{ExitCode: -1, Code: ports.ErrCheckToolMissing}
		}, "environment", stallWait, "host_environment"},
		{"observe only", func(f *StallFacts, v *ports.VerificationDisposition, i *ports.VerificationIssue) {
			f.Verification = nil
			f.Policy = ""
			f.Diagnostic = &ports.CheckDiagnostic{ExitCode: -1, Code: ports.ErrCheckToolMissing}
		}, "check_failure", stallInspect, "unknown"},
		{"wrong exit", func(f *StallFacts, v *ports.VerificationDisposition, i *ports.VerificationIssue) {
			f.Verification = nil
			f.Diagnostic = &ports.CheckDiagnostic{ExitCode: 1, Code: ports.ErrCheckToolMissing}
		}, "reconcile_first", "reconcile_state", "unknown"},
		{"legacy repeated", func(f *StallFacts, v *ports.VerificationDisposition, i *ports.VerificationIssue) {
			f.Reason = "REPEATED_NO_PROGRESS"
			f.Retry.RepeatedKind = "checks"
			f.Retry.Streak = pointer(2)
			f.Retry.MaxNoProgress = pointer(2)
			f.Policy = ports.VerificationObserveV1
			v.Policy = f.Policy
			v.Reason = "verification_retry_unavailable"
		}, "check_loop", stallInspect, "implementation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := stallFixture(t, "fingerprint")
			tc.change(&f, f.Verification, &f.Verification.Issues[0])
			d := DiagnoseStall(f)
			if d.Category != tc.category || d.RecommendedAction != tc.action || d.Attribution != tc.attribution || len(d.AlternativeActions) > 0 {
				t.Fatalf("%s/%s/%s, constraints %v gaps %v", d.Category, d.RecommendedAction, d.Attribution, d.Constraints, d.Missing)
			}
			if tc.name == "aggregate latest run" && d.Verification != nil {
				t.Fatal("exposed unrelated decision")
			}
			if tc.name == "guardrail" && (d.Verification.Guardrail == nil || d.Verification.Issues[0].Fingerprint == "") {
				t.Fatal("missing guardrail source")
			}
		})
	}
}
