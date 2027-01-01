package runtime

import (
	"context"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

func (r *execution) verificationLedger() ports.VerificationDispositionTx {
	if ledger, ok := r.engine.Runs.(ports.VerificationDispositionTx); ok {
		return ledger
	}
	ledger, _ := r.engine.Verify.(ports.VerificationDispositionTx)
	return ledger
}

func (r *execution) fingerprintPolicy() bool {
	return r.task.Spec.Contract.VerificationPolicy == ports.VerificationFingerprintV1
}

func (r *execution) decideVerification(ctx context.Context, p ports.Product, dispatch *ports.EventRef, guardrail, eligible bool) (ports.VerificationDisposition, error) {
	ledger := r.verificationLedger()
	if ledger == nil {
		if r.fingerprintPolicy() {
			return ports.VerificationDisposition{}, invalid(ports.ErrUnsupportedCapability)
		}
		return ports.VerificationDisposition{RepairAuthorized: eligible}, nil
	}
	call, cancel := short(ctx)
	defer cancel()
	if err := r.flushEffects(call); err != nil {
		return ports.VerificationDisposition{}, err
	}
	disposition, err := ledger.DecideVerification(call, ports.VerificationDecision{Run: r.binding, Product: p.ID, Ledger: r.engine.ExecutionBudgetAuthority(),
		Input: r.inputs, Dispatch: dispatch, Guardrail: guardrail, RepairEligible: eligible})
	if err == nil {
		err = r.flushEffects(call)
	}
	return disposition, err
}

func (r *execution) guardrailFailure(ctx context.Context, p ports.Product, violations []task.GuardrailViolation, feedback *string) (bool, error) {
	track := &r.retry
	if !r.verificationOnly() {
		track.VerificationFailures++
		track.Category = "verification_repair"
	}
	details, err := document(violations)
	if err != nil {
		return false, err
	}
	*feedback = "Guardrail violations detected: " + string(details)
	if !r.verificationOnly() && !r.fingerprintPolicy() {
		track.failure("guardrail", r.failureKey(ctx, string(details)), violations)
	}
	eligible := !r.verificationOnly() && track.VerificationFailures < track.MaxAttempts
	if !r.fingerprintPolicy() {
		eligible = eligible && !track.repeatedLimit()
	}
	decision, err := r.decideVerification(ctx, p, nil, true, eligible)
	if err != nil {
		return false, err
	}
	if !r.fingerprintPolicy() && !r.verificationOnly() {
		if paused, err := r.repeatedPause(ctx, feedback); paused {
			return false, err
		}
	}
	if !decision.RepairAuthorized {
		return false, r.block(ctx, ports.ErrGuardrailViolation, "Inspect the protected changes in the task diff.")
	}
	err = r.progress(ctx, "verify")
	return err == nil, err
}

func (r *execution) checkFailure(ctx context.Context, p ports.Product, checks ports.CheckSet, feedback *string) (bool, error) {
	if checks.Failure != nil {
		if _, err := r.decideVerification(ctx, p, checks.Dispatch, false, false); err != nil {
			return false, err
		}
		return false, invalid(*checks.Failure)
	}
	track := &r.retry
	environment := r.fingerprintPolicy() && slices.ContainsFunc(checks.Receipts, func(c ports.CheckReceipt) bool {
		return c.Diagnostic != nil && c.Diagnostic.ExitCode == -1 && ports.IsCheckEnvironmentCode(c.Diagnostic.Code)
	})
	if !environment {
		track.VerificationFailures++
		track.Category = "verification_repair"
	} else {
		track.Category = "verification_environment"
	}
	*feedback = checkFeedback(checks)
	eligible := !environment && !r.verificationOnly() && track.VerificationFailures < track.MaxAttempts
	legacyRetry := eligible && !r.fingerprintPolicy()
	if legacyRetry {
		failed := []string{}
		for _, c := range checks.Receipts {
			if c.State != "passed" {
				failed = append(failed, c.Criterion)
			}
		}
		track.failure("checks", string(p.ID)+":"+strings.Join(strings.Fields(*feedback), " "), failed)
		eligible = !track.repeatedLimit()
	}
	decision, err := r.decideVerification(ctx, p, checks.Dispatch, false, eligible)
	if err != nil {
		return false, err
	}
	if legacyRetry {
		if paused, err := r.repeatedPause(ctx, feedback); paused {
			return false, err
		}
	}
	if decision.Action == "host_recheck" {
		return false, r.block(ctx, ports.ErrVerificationEnvironment, "Restore the execution host prerequisites, then recheck the retained candidate.")
	}
	if !decision.RepairAuthorized {
		if decision.Reason == "diagnosis_required" {
			*feedback += "\nInspect the retained invocation and diagnostic evidence before deciding whether to recheck."
		}
		return false, r.block(ctx, "CHECKS_FAILED", *feedback)
	}
	if r.fingerprintPolicy() {
		*feedback = r.verificationRepairFeedback(checks, *feedback)
	}
	err = r.progress(ctx, "verify")
	return err == nil, err
}

func (r *execution) verificationRepairFeedback(checks ports.CheckSet, feedback string) string {
	var commands strings.Builder
	commands.WriteString("Failed command argv in the task worktree:\n")
	for _, receipt := range checks.Receipts {
		if receipt.Diagnostic == nil {
			continue
		}
		index := receipt.Diagnostic.CommandIndex - 1
		if index < 0 || index >= len(receipt.Invocations) {
			continue
		}
		if argv, err := document(receipt.Invocations[index].Argv); err == nil {
			commands.WriteString(receipt.Criterion + ": " + r.text(string(argv), 1200) + "\n")
		}
	}
	return bounded(commands.String(), 2000) + feedback
}
