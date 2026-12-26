package observer

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestDispatchCircuitBreakerTripsOnSlidingWindowFailureRateAndIdlesAgents(t *testing.T) {
	maxTok := int64(1_000_000)
	maxAttempts := 50
	env := ports.BudgetEnvelope{
		ScopeID:          "parent-1",
		MaxTotalTokens:   &maxTok,
		MaxTotalAttempts: &maxAttempts,
	}
	policy := ports.CircuitBreakerPolicy{
		WindowSize:          6,
		MinSamples:          4,
		MaxFailureRate:      0.50,
		MaxConsecutiveFails: 3,
		MaxNoProgressStreak: 4,
	}

	// Healthy window stays open.
	okRes := EvaluateDispatchCircuitBreaker(env, ports.BudgetConsumption{UsedTokens: 1000, UsedAttempts: 4}, policy, ports.CircuitBreakerSignal{
		RecentOutcomes: []string{"passed", "passed", "failed", "passed"},
	})
	if okRes.State != "open" || !okRes.AllowNewDispatches || okRes.KeepExcessAgentsIdle {
		t.Fatalf("expected healthy gate open, got %+v", okRes)
	}

	// Systemic failure spike (3 consecutive failures, 60% failure rate) pauses new dispatches.
	tripped := EvaluateDispatchCircuitBreaker(env, ports.BudgetConsumption{UsedTokens: 2000, UsedAttempts: 5}, policy, ports.CircuitBreakerSignal{
		RecentOutcomes: []string{"passed", "passed", "failed", "failed", "failed"},
	})
	if tripped.State != "paused_for_review" || tripped.AllowNewDispatches || !tripped.KeepExcessAgentsIdle || !tripped.RequiresHumanReview {
		t.Fatalf("expected paused_for_review idling excess agents, got %+v", tripped)
	}
	if !tripped.StopAndReconcileUnaffected {
		t.Fatal("STOP and EXECUTION_UNKNOWN reconciliation must remain unaffected when circuit trips")
	}
	if len(tripped.TrippedReasons) < 2 {
		t.Fatalf("expected both failure_rate and consecutive_failures reasons, got %v", tripped.TrippedReasons)
	}
}

func TestDispatchCircuitBreakerBudgetEnvelopeAndHumanReset(t *testing.T) {
	maxCost := 25.0
	maxAttempts := 10
	env := ports.BudgetEnvelope{
		ScopeID:          "proj-a",
		MaxEstimatedCost: &maxCost,
		MaxTotalAttempts: &maxAttempts,
	}
	policy := ports.CircuitBreakerPolicy{
		MaxNoProgressStreak: 3,
		PauseOnDeadWorkers:  2,
	}

	// Cost ceiling hit + no_progress_streak -> paused_for_review.
	res := EvaluateDispatchCircuitBreaker(env, ports.BudgetConsumption{UsedCost: 26.5, UsedAttempts: 4}, policy, ports.CircuitBreakerSignal{
		NoProgressStreak:    3,
		DeadWorkerProcesses: 2,
	})
	if res.State != "paused_for_review" || len(res.TrippedReasons) != 3 {
		t.Fatalf("expected 3 independent reasons (cost, no_progress, dead_workers), got %+v", res)
	}

	// Explicit human reset allows resuming under controlled review.
	reset := EvaluateDispatchCircuitBreaker(env, ports.BudgetConsumption{UsedCost: 26.5, UsedAttempts: 4}, policy, ports.CircuitBreakerSignal{
		NoProgressStreak:    3,
		DeadWorkerProcesses: 2,
		HumanResetApproved:  true,
	})
	if reset.State != "open" || !reset.AllowNewDispatches {
		t.Fatalf("expected human reset to reopen gate, got %+v", reset)
	}
}
