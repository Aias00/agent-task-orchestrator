package task

import (
	"bytes"
	"encoding/json"
	"slices"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestStallFailureSource(t *testing.T) {
	f := stallFixture(t, "fingerprint")
	base := stallResult(t, f, "check_loop", stallInspect)
	if base.Verification.Dispatch == nil || *base.Verification.Dispatch != base.FailureEvent {
		t.Fatal("lost command dispatch")
	}
	for _, code := range []ports.ErrorCode{ports.ErrGuardrailViolation, ports.ErrProductChanged} {
		for _, policy := range []ports.VerificationPolicy{ports.VerificationFingerprintV1, ports.VerificationObserveV1} {
			t.Run(string(code)+"/"+string(policy), func(t *testing.T) {
				f := stallFixture(t, "fingerprint")
				i, err := contract.CheckBatchVerificationIssue(code)
				if err != nil {
					t.Fatal(err)
				}
				f.Reason, f.Policy = code, policy
				v := f.Verification
				v.Issues, v.Policy = []ports.VerificationIssue{i}, policy
				v.Reason = "diagnosis_required"
				if policy == ports.VerificationObserveV1 {
					v.Reason = "verification_retry_unavailable"
				}
				d := stallResult(t, f, "check_failure", stallInspect)
				if d.Verification == nil || d.Verification.Dispatch == nil || *d.Verification.Dispatch != f.FailureEvent ||
					d.Verification.Guardrail != nil || d.Verification.Reason != v.Reason || d.Attribution != "unknown" ||
					!slices.Contains(d.Constraints, "automatic_rework_unavailable") {
					t.Fatalf("batch lost: %+v", d)
				}
			})
		}
	}
	f.Reason = ports.ErrGuardrailViolation
	v := f.Verification
	v.Guardrail, v.Dispatch = v.Dispatch, nil
	v.Issues[0].Criterion = "@guardrails"
	v.Issues[0].Code = f.Reason
	stallResult(t, f, "guardrail_loop", stallScope)
	v.Dispatch = v.Guardrail
	stallResult(t, f, "reconcile_first", "reconcile_state")
	stallResult(t, StallFacts{StallEvidence: StallEvidence{Binding: f.Binding, Stage: "verify", State: "blocked"}}, "unknown", stallInspect)
}

func stallRunningDecision(t *testing.T) StallFacts {
	t.Helper()
	f := stallFixture(t, "fingerprint")
	f.State, f.Reason = "running", ""
	v := f.Verification
	v.Action, v.Reason, v.RepairAuthorized = "worker_rework", "verification_retry_available", true
	return f
}

func TestStallRunningDecision(t *testing.T) {
	for _, action := range []string{"unknown", "controller_review", "host_recheck"} {
		f := stallRunningDecision(t)
		v := f.Verification
		v.Action = action
		switch action {
		case "unknown":
			v.RepairAuthorized = false
		case "controller_review":
			v.Reason = "diagnosis_required"
			v.Issues[0].Attribution = ports.VerificationUnknown
		case "host_recheck":
			v.Reason = "structured_host_error"
			v.Issues[0].Attribution = ports.VerificationHostEnvironment
		}
		d := stallResult(t, f, "reconcile_first", "reconcile_state")
		if !slices.ContainsFunc(d.Missing, func(g StallGap) bool { return g.Scope == "verification" && g.Critical }) {
			t.Fatal(action)
		}
	}
	f := stallRunningDecision(t)
	v := f.Verification
	second := v.Issues[0]
	second.Criterion = "another"
	second.Fingerprint = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	second.AutoReworks = 0
	v.Issues = append(v.Issues, second)
	stallResult(t, f, "reconcile_first", "reconcile_state")
	v.Issues[1].AutoReworks = 1
	stallResult(t, f, "not_stalled", "none")
	v.Issues = v.Issues[:1]
	v.Issues[0].AutoReworks = 2
	stallResult(t, f, "reconcile_first", "reconcile_state")
	f.Policy, v.Policy = ports.VerificationObserveV1, ports.VerificationObserveV1
	stallResult(t, f, "not_stalled", "none")
	for _, change := range []func(*StallBinding){func(b *StallBinding) { b.Attempt++ }, func(b *StallBinding) { b.Run = "later" }} {
		f := stallRunningDecision(t)
		change(&f.Binding)
		if stallResult(t, f, "reconcile_first", "reconcile_state").Verification != nil {
			t.Fatal("reused stale authorization")
		}
	}
}

func TestStallDecisionEvidence(t *testing.T) {
	f := stallFixture(t, "fingerprint")
	f.Verification = nil
	for _, code := range []ports.ErrorCode{ports.ErrCheckToolMissing, ports.ErrCheckDirectory} {
		f.Diagnostic = &ports.CheckDiagnostic{Code: code, ExitCode: -1, FailureIDs: []string{"private"}, Probe: &ports.CheckFailureProbe{Result: "private"}}
		d := stallResult(t, f, "environment", stallWait)
		if d.Diagnostic == nil || d.Diagnostic.Code != code || d.Diagnostic.ExitCode != -1 || d.Policy != ports.VerificationFingerprintV1 ||
			d.FailureEvent != 20 || d.Binding.Run != "resume" || d.Attribution != ports.VerificationHostEnvironment {
			t.Fatal("diagnostic basis lost")
		}
		raw, err := json.Marshal(d)
		if err != nil || bytes.Contains(raw, []byte("private")) {
			t.Fatal("unsafe diagnostic")
		}
	}
	f = stallFixture(t, "execution")
	f.Historical = true
	session := stallResult(t, f, "execution_loop", "none")
	f.SessionFault = false
	f.PersistentWorkerFault = true
	worker := stallResult(t, f, "execution_loop", "none")
	if !session.SessionFault || session.PersistentWorkerFault || worker.SessionFault || !worker.PersistentWorkerFault {
		t.Fatal("lost historical cause")
	}
	f = stallFixture(t, "review")
	f.Stage, f.Retry.RepeatedKind = "verify", "checks"
	f.Retry.VerificationFailures, f.Retry.MaxAttempts = pointer(3), pointer(5)
	f.RepairEligible = true
	if !stallResult(t, f, "check_loop", stallSession).RepairEligible {
		t.Fatal("eligibility lost")
	}
}
