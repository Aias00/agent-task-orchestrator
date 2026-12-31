package runtime

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/testkit/testfixture/successor"
)

func TestSuccessorPrepareInheritsAbsoluteWindows(t *testing.T) {
	head := successor.Source("task", ports.ExecutionSite{Authority: ports.LocalAuthority, Instance: "fixture"})
	b := ExecutionBudget{Run: ports.BudgetRun{Head: head, Run: "next", Owner: "writer", OwnerEpoch: 1, Kind: ports.RunInitial}}
	old := ports.RunPreparationMode{ReviewBudget: 3, ReviewContinuation: &ports.ReviewContinuation{Used: 2, RunID: "previous", ProductID: successor.Product("old")}}
	decision := ports.BudgetDecision{Run: b.Run, Phase: "prepared", BudgetSnapshot: ports.BudgetSnapshot{
		Group: successor.Digest("group"), Cursor: successor.Digest("cursor"), Version: 6, Head: head, Approved: 3,
		Policy:    ports.BudgetPolicy{MaxAttempts: 4, ReviewLimit: 2, Reviewer: successor.Digest("reviewer"), Verification: ports.VerificationObserveV1},
		Execution: ports.BudgetWindow{Used: 2, Limit: 4}, Verification: ports.BudgetWindow{Used: 1, Limit: 4}, Review: ports.BudgetWindow{Used: 3, Limit: 5}}}
	mode, err := b.PrepareRetry(decision, &old)
	if err != nil || mode.RetryAuthority == nil || mode.ReviewBudget != 0 || mode.ReviewContinuation == nil ||
		mode.ReviewContinuation.Used != 3 || mode.ReviewContinuation.GrantedLimit != 5 ||
		mode.ReviewContinuation.ProductID != "" || mode.ReviewContinuation.RunID != "" ||
		old.ReviewContinuation.Used != 2 || old.ReviewBudget != 3 {
		t.Fatalf("preparation %+v %v", mode, err)
	}
	stale := decision
	stale.Run.Run = "another"
	if _, err = b.PrepareRetry(stale, &old); err == nil {
		t.Fatal("other preparation accepted")
	}
	stale = decision
	stale.Open = 1
	if _, err = b.PrepareRetry(stale, &old); err == nil {
		t.Fatal("unknown effect admitted")
	}
	if !contract.ValidSHA(mode.RetryAuthority.Cursor) {
		t.Fatal("cursor lost")
	}
}

func TestSuccessorActualBudgetBranches(t *testing.T) {
	failure := ports.ErrorCode("TRANSPORT")
	reported := WorkerBudgetOutcome(ports.WorkerFailed, "", ports.EffectApplied)
	if reported.Worker != ports.WorkerFailed || reported.WorkerError != "" {
		t.Fatal(reported)
	}
	network := WorkerBudgetOutcome(ports.WorkerFailed, failure, ports.EffectApplied)
	if network.WorkerError != failure {
		t.Fatal("transport branch lost")
	}
	unknown := WorkerBudgetOutcome(ports.WorkerFailed, "", ports.EffectUnknown)
	if unknown.Worker != "" || unknown.Effect != ports.EffectUnknown {
		t.Fatal("unknown treated as a normal return")
	}
	failureResult := VerificationBudgetOutcome(ports.CheckSet{Failure: &failure}, []ports.VerificationIssue{{}}, true)
	if failureResult.Checks.Failure == nil || failureResult.Checks.RepairEligible || len(failureResult.Checks.Issues) > 0 {
		t.Fatal("batch precedence")
	}
	issues := []ports.VerificationIssue{{Attribution: ports.VerificationHostEnvironment}}
	applied := VerificationBudgetOutcome(ports.CheckSet{}, issues, true)
	issues[0].Attribution = ports.VerificationUnknown
	if applied.Checks.Issues[0].Attribution != ports.VerificationHostEnvironment {
		t.Fatal("mutable issue input")
	}
	review := FinalReviewBudgetOutcome(17, ports.ReviewVerdict{Verdict: "request_changes"})
	if review.ReviewID != 17 || review.Verdict != "request_changes" {
		t.Fatal("missing aggregate verdict")
	}
}
