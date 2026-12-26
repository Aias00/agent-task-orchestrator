package observer

import (
	"fmt"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// EvaluateDispatchCircuitBreaker evaluates a project/parent BudgetEnvelope and
// deterministic observer failure/progress signals without invoking any AI model.
//
// When any ceiling or anomaly threshold trips (unless explicitly reset by human
// review), it transitions the dispatch gate to "paused_for_review", intentionally
// idling excess agents to prevent amplifying bad instructions while leaving
// STOP, evidence reads, and EXECUTION_UNKNOWN reconciliation unaffected.
func EvaluateDispatchCircuitBreaker(
	envelope ports.BudgetEnvelope,
	consumption ports.BudgetConsumption,
	policy ports.CircuitBreakerPolicy,
	signal ports.CircuitBreakerSignal,
) ports.DispatchGateDecision {
	decision := ports.DispatchGateDecision{
		State:                      "open",
		AllowNewDispatches:         true,
		KeepExcessAgentsIdle:       false,
		StopAndReconcileUnaffected: true,
	}

	var reasons []string

	// 1. Independent budget envelope ceilings (tokens, cost, attempts).
	if envelope.MaxTotalTokens != nil && consumption.UsedTokens >= *envelope.MaxTotalTokens {
		reasons = append(reasons, fmt.Sprintf("token_budget_exhausted: %d >= %d", consumption.UsedTokens, *envelope.MaxTotalTokens))
	}
	if envelope.MaxEstimatedCost != nil && consumption.UsedCost >= *envelope.MaxEstimatedCost {
		reasons = append(reasons, fmt.Sprintf("cost_budget_exhausted: %.4f >= %.4f", consumption.UsedCost, *envelope.MaxEstimatedCost))
	}
	if envelope.MaxTotalAttempts != nil && consumption.UsedAttempts >= *envelope.MaxTotalAttempts {
		reasons = append(reasons, fmt.Sprintf("attempt_budget_exhausted: %d >= %d", consumption.UsedAttempts, *envelope.MaxTotalAttempts))
	}

	// 2. Deterministic sliding-window failure rate & consecutive failures.
	outcomes := signal.RecentOutcomes
	if policy.WindowSize > 0 && len(outcomes) > policy.WindowSize {
		outcomes = outcomes[len(outcomes)-policy.WindowSize:]
	}
	failed := 0
	settled := 0
	for _, o := range outcomes {
		switch o {
		case "failed":
			failed++
			settled++
		case "passed":
			settled++
		}
	}
	if settled > 0 {
		rate := float64(failed) / float64(settled)
		decision.WindowFailureRate = &rate
		minSamples := max(1, policy.MinSamples)
		if policy.MaxFailureRate > 0 && settled >= minSamples && rate >= policy.MaxFailureRate {
			reasons = append(reasons, fmt.Sprintf("failure_rate_exceeded: %.2f >= %.2f (%d/%d)", rate, policy.MaxFailureRate, failed, settled))
		}
	}

	consec := 0
	for i := len(outcomes) - 1; i >= 0; i-- {
		if outcomes[i] == "failed" {
			consec++
		} else if outcomes[i] == "passed" {
			break
		}
	}
	decision.ConsecutiveFailures = consec
	if policy.MaxConsecutiveFails > 0 && consec >= policy.MaxConsecutiveFails {
		reasons = append(reasons, fmt.Sprintf("consecutive_failures: %d >= %d", consec, policy.MaxConsecutiveFails))
	}

	// 3. Deterministic observer liveness & progress signals.
	if policy.MaxNoProgressStreak > 0 && signal.NoProgressStreak >= policy.MaxNoProgressStreak {
		reasons = append(reasons, fmt.Sprintf("no_progress_streak: %d >= %d", signal.NoProgressStreak, policy.MaxNoProgressStreak))
	}
	if policy.PauseOnDeadWorkers > 0 && signal.DeadWorkerProcesses >= policy.PauseOnDeadWorkers {
		reasons = append(reasons, fmt.Sprintf("dead_worker_processes: %d >= %d", signal.DeadWorkerProcesses, policy.PauseOnDeadWorkers))
	}

	// If tripped and not explicitly reset after human review, pause new dispatches
	// and intentionally idle excess agents.
	if len(reasons) > 0 && !signal.HumanResetApproved {
		decision.State = "paused_for_review"
		decision.AllowNewDispatches = false
		decision.KeepExcessAgentsIdle = true
		decision.RequiresHumanReview = true
		decision.TrippedReasons = reasons
	}
	return decision
}
