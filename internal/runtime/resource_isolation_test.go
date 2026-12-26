package runtime

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestObserveResourceUsageSeparatesStagesProjectsStandaloneAndUnknownPins(t *testing.T) {
	t0 := time.Date(2026, 4, 2, 10, 0, 0, 0, time.UTC)
	enc := func(v any) ports.JSONDocument {
		raw, _ := json.Marshal(v)
		return raw
	}
	taskA := ports.TaskID("task-a")
	taskStandalone := ports.TaskID("task-standalone")

	eventsA := []ports.Event{
		{Ref: ports.EventRef{ID: 1, TaskID: taskA}, Kind: "worker_dispatch_open", OccurredAt: t0},
		{Ref: ports.EventRef{ID: 2, TaskID: taskA}, Kind: "worker_dispatch_resolved", OccurredAt: t0.Add(60 * time.Second), Detail: enc(map[string]any{"dispatch_id": 1, "state": "applied"})},
		{Ref: ports.EventRef{ID: 3, TaskID: taskA}, Kind: "verification_dispatch_open", OccurredAt: t0.Add(65 * time.Second), Detail: enc(map[string]any{"source": "checks"})},
		{Ref: ports.EventRef{ID: 4, TaskID: taskA}, Kind: "checks_finished", OccurredAt: t0.Add(95 * time.Second), Detail: enc(map[string]any{"dispatch_id": 3})},
		{Ref: ports.EventRef{ID: 5, TaskID: taskA}, Kind: "verification_dispatch_open", OccurredAt: t0.Add(100 * time.Second), Detail: enc(map[string]any{"source": "reviewer"})},
		{Ref: ports.EventRef{ID: 6, TaskID: taskA}, Kind: "verification_dispatch_resolved", OccurredAt: t0.Add(120 * time.Second), Detail: enc(map[string]any{"dispatch_id": 5})},
	}
	eventsUnknown := []ports.Event{
		{Ref: ports.EventRef{ID: 10, TaskID: taskStandalone}, Kind: "worker_dispatch_open", OccurredAt: t0.Add(10 * time.Second)},
	}

	spans := append(
		ExtractResourceSpans(eventsA, "node-1", "proj-a", "repo-a", false),
		ExtractResourceSpans(eventsUnknown, "node-1", "", "repo-solo", true)...,
	)
	report := ObserveResourceUsage(spans)

	if report.StandaloneTasks != 1 {
		t.Fatalf("standalone_tasks = %d, want 1", report.StandaloneTasks)
	}
	if report.UnknownCapacityReservations != 1 {
		t.Fatalf("unknown_capacity_reservations = %d, want 1", report.UnknownCapacityReservations)
	}
	if report.MissingQueueEvents != 4 {
		t.Fatalf("missing_queue_events = %d, want 4 (queue wait must stay unknown)", report.MissingQueueEvents)
	}
	if len(report.ByNodeStage) != 3 || len(report.ByProjectStage) != 3 {
		t.Fatalf("expected 3 stages (worker/host_check/reviewer), got node=%d proj=%d", len(report.ByNodeStage), len(report.ByProjectStage))
	}
	for _, obs := range report.ByNodeStage {
		if obs.QueueWaitSeconds != nil {
			t.Fatalf("expected nil QueueWaitSeconds when queue events missing: %+v", obs)
		}
	}
}

func TestSimulateResourcePoliciesHeavyChecksVsShortTasksAndUnknownReservation(t *testing.T) {
	// Project A submits 4 heavy -race checks (100s each); Project B submits 2 short tasks (10s each)
	// at t=5s; plus 1 EXECUTION_UNKNOWN pinned slot that must stay reserved throughout.
	tok100 := int64(100)
	cost1 := 1.0
	workload := []ports.ResourceWorkloadItem{
		{ID: "pinned-unknown", ProjectID: "proj-c", NodeID: "node-1", Stage: ports.ResourceStageWorker, UnknownPinned: true},
		{ID: "a-1", ProjectID: "proj-a", NodeID: "node-1", Stage: ports.ResourceStageHostCheck, SubmitAtSec: 0, DurationSec: 100, HeavyCheck: true, ProviderTokens: &tok100, EstimatedCost: &cost1},
		{ID: "a-2", ProjectID: "proj-a", NodeID: "node-1", Stage: ports.ResourceStageHostCheck, SubmitAtSec: 0, DurationSec: 100, HeavyCheck: true, ProviderTokens: &tok100, EstimatedCost: &cost1},
		{ID: "a-3", ProjectID: "proj-a", NodeID: "node-1", Stage: ports.ResourceStageHostCheck, SubmitAtSec: 0, DurationSec: 100, HeavyCheck: true, ProviderTokens: &tok100, EstimatedCost: &cost1},
		{ID: "b-1", ProjectID: "proj-b", NodeID: "node-1", Stage: ports.ResourceStageWorker, SubmitAtSec: 5, DurationSec: 10, ProviderTokens: &tok100, EstimatedCost: &cost1},
		{ID: "b-2", ProjectID: "proj-b", NodeID: "node-1", Stage: ports.ResourceStageWorker, SubmitAtSec: 5, DurationSec: 10, ProviderTokens: &tok100, EstimatedCost: &cost1},
	}

	// NodeCapacity = 4, 1 pinned by EXECUTION_UNKNOWN -> 3 effective slots.
	baseline := ports.ResourceSimPolicy{
		Name:         "baseline-fifo",
		NodeCapacity: 4,
	}
	candidate := ports.ResourceSimPolicy{
		Name:            "heavy-cap-2",
		NodeCapacity:    4,
		HeavyCheckLimit: 2,
		ProjectShares:   map[ports.ProjectID]int{"proj-a": 2},
	}

	comp1 := CompareResourcePolicies(workload, baseline, candidate)
	comp2 := CompareResourcePolicies(workload, baseline, candidate)
	if comp1.Baseline.TotalMakespanSeconds != comp2.Baseline.TotalMakespanSeconds ||
		comp1.Candidate.TotalMakespanSeconds != comp2.Candidate.TotalMakespanSeconds {
		t.Fatal("simulation must be deterministic and reproducible")
	}
	if comp1.Baseline.UnknownPinnedReserved != 1 || comp1.Candidate.UnknownPinnedReserved != 1 {
		t.Fatalf("EXECUTION_UNKNOWN reservation must never be released: %+v", comp1)
	}
	if !comp1.Baseline.ControlChannelsUnaffected || !comp1.Candidate.ControlChannelsUnaffected {
		t.Fatal("STOP, evidence, and reconciliation channels must remain unaffected")
	}

	findProj := func(s ports.ResourceSimSummary, pid ports.ProjectID) ports.ResourceSimProjectStats {
		for _, p := range s.ByProject {
			if p.ProjectID == pid {
				return p
			}
		}
		t.Fatalf("project %s missing from %+v", pid, s)
		return ports.ResourceSimProjectStats{}
	}
	baseB := findProj(comp1.Baseline, "proj-b")
	candB := findProj(comp1.Candidate, "proj-b")
	if !(candB.AvgWaitSeconds < baseB.AvgWaitSeconds) {
		t.Fatalf("expected heavy-cap candidate to cut Project B wait: base=%.1fs cand=%.1fs", baseB.AvgWaitSeconds, candB.AvgWaitSeconds)
	}
	// Candidate delayed Project A's 3rd heavy check -> starvation visibility detects trade-off!
	if len(comp1.StarvationRisks) == 0 {
		t.Fatalf("expected starvation/wait tradeoff to be flagged for proj-a: %+v", comp1)
	}
}

func TestSimulateResourcePolicySeparatesConcurrencyQuotaAndCost(t *testing.T) {
	tok500 := int64(500)
	cost5 := 5.0
	maxTok := int64(600)
	maxCost := 100.0
	res := SimulateResourcePolicy([]ports.ResourceWorkloadItem{
		{ID: "t1", ProjectID: "p1", NodeID: "n1", Stage: ports.ResourceStageWorker, SubmitAtSec: 0, DurationSec: 10, ProviderTokens: &tok500, EstimatedCost: &cost5},
		{ID: "t2", ProjectID: "p1", NodeID: "n1", Stage: ports.ResourceStageWorker, SubmitAtSec: 0, DurationSec: 10, ProviderTokens: &tok500, EstimatedCost: &cost5},
	}, ports.ResourceSimPolicy{
		Name:              "quota-cap",
		NodeCapacity:      4,
		MaxProviderTokens: &maxTok,
		MaxEstimatedCost:  &maxCost,
	})
	if res.Completed != 1 || res.QuotaDeferred != 1 || res.BudgetBlocked != 0 {
		t.Fatalf("expected 1 completed and 1 quota_deferred independently from cost/slots, got %+v", res)
	}
}
