package runtime

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestMergeEvalIntervalsParallelBranchesAndMissingBounds(t *testing.T) {
	base := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
	end20 := base.Add(20 * time.Minute)
	end30 := base.Add(30 * time.Minute)

	// Two concurrent branches starting together: 20m and 30m -> 30m wall-clock, 50m cumulative.
	timing := MergeEvalIntervals([]ports.RunEvalInterval{
		{Branch: "child-a", Category: "execution", StartAt: &base, EndAt: &end20},
		{Branch: "child-b", Category: "execution", StartAt: &base, EndAt: &end30},
		{Branch: "child-c", Category: "host_check", StartAt: &base}, // missing end bound
	})

	if timing.WallClockSeconds != 1800 {
		t.Fatalf("wall_clock_seconds = %v, want 1800", timing.WallClockSeconds)
	}
	if timing.BranchCumulativeSeconds != 3000 {
		t.Fatalf("branch_cumulative_seconds = %v, want 3000", timing.BranchCumulativeSeconds)
	}
	if timing.MissingIntervals != 1 {
		t.Fatalf("missing_intervals = %d, want 1", timing.MissingIntervals)
	}
	if timing.ByCategorySeconds["human_wait"] != 0 {
		t.Fatalf("unexpected human_wait without question: %v", timing.ByCategorySeconds)
	}
	if timing.PrimaryWaitCategory != "execution" {
		t.Fatalf("primary_wait_category = %q, want execution", timing.PrimaryWaitCategory)
	}
}

func TestEvaluateFirstPassSeparatesExcludedRuns(t *testing.T) {
	tr, fa := true, false
	res := EvaluateFirstPass([]RunEvalCheckSample{
		{RunKind: ports.RunInitial, EnteredChecks: true, AllPassed: &tr},
		{RunKind: ports.RunInitial, EnteredChecks: true, AllPassed: &fa},
		{RunKind: ports.RunInitial, EnteredChecks: false},
		{RunKind: ports.RunInitial, EnteredChecks: true, AllPassed: nil},
		{RunKind: ports.RunRecheck, EnteredChecks: true, AllPassed: &tr},
	})
	if res.EvaluatedRuns != 2 || res.PassedFirstPass != 1 {
		t.Fatalf("first_pass = %+v", res)
	}
	if res.PassRate == nil || *res.PassRate != 0.5 {
		t.Fatalf("pass_rate = %v, want 0.5", res.PassRate)
	}
	if res.NotEnteredChecks != 1 || res.UnknownConclusion != 1 || res.RecheckOnly != 1 {
		t.Fatalf("excluded counts = %+v", res)
	}
}

func TestEvaluateReworkProgressionTracksResolvedAndPossibleRepeats(t *testing.T) {
	rounds := EvaluateReworkProgression([]RunEvalReworkInput{
		{
			Round:          1,
			FailedCriteria: []string{"test-auth", "test-lint"},
			ReceiptIDs:     []string{"rcpt-1"},
			Findings: []ports.Finding{
				{Severity: "blocker", Category: "security", File: "auth.go", Title: "Missing   scope check"},
				{Severity: "blocker", Category: "correctness", File: "lint.go", Title: "Unchecked error"},
				{Severity: "minor", Category: "style", File: "auth.go", Title: "Minor naming"},
			},
		},
		{
			Round:          2,
			FailedCriteria: []string{"test-auth", "test-race"},
			ReceiptIDs:     []string{"rcpt-2"},
			Findings: []ports.Finding{
				{Severity: "blocker", Category: "security", File: "auth.go", Title: "missing scope check"},
				{Severity: "blocker", Category: "correctness", File: "store.go", Title: "Lost update"},
			},
		},
	})
	if len(rounds) != 2 {
		t.Fatalf("len(rounds) = %d, want 2", len(rounds))
	}
	r2 := rounds[1]
	if r2.PreviousRound != 1 {
		t.Fatalf("r2.PreviousRound = %d, want 1", r2.PreviousRound)
	}
	if !slices.Equal(r2.ResolvedCriteria, []string{"test-lint"}) || !slices.Equal(r2.NewCriteria, []string{"test-race"}) {
		t.Fatalf("r2 criteria diff = resolved:%v new:%v", r2.ResolvedCriteria, r2.NewCriteria)
	}
	if r2.BlockingFindings != 2 || r2.AdvisoryFindings != 0 || r2.ResolvedBlockers != 1 {
		t.Fatalf("r2 finding counts = %+v", r2)
	}
	if !slices.Equal(r2.PossibleRepeatBlockers, []string{"missing scope check"}) {
		t.Fatalf("possible_repeat_blockers = %v", r2.PossibleRepeatBlockers)
	}
	if !slices.Equal(r2.NewBlockers, []string{"Lost update"}) {
		t.Fatalf("new_blockers = %v", r2.NewBlockers)
	}
	if !slices.Equal(r2.ReceiptIDs, []string{"rcpt-2"}) {
		t.Fatalf("receipt_ids = %v", r2.ReceiptIDs)
	}
}

func TestDeduplicateToolCallsPairsStartAndComplete(t *testing.T) {
	runID := ports.RunID("run-" + strings.Repeat("3", 32))
	enc := func(v any) ports.JSONDocument {
		raw, _ := json.Marshal(v)
		return raw
	}
	events := []ports.Event{
		{Ref: ports.EventRef{ID: 1, RunID: &runID}, Kind: "worker_protocol_activity", Detail: enc(map[string]any{"attempt": 1, "dispatch_id": 10, "stream": "s1", "phase": "started", "call": "c1"})},
		{Ref: ports.EventRef{ID: 2, RunID: &runID}, Kind: "worker_protocol_activity", Detail: enc(map[string]any{"attempt": 1, "dispatch_id": 10, "stream": "s1", "phase": "completed", "call": "c1"})},
		{Ref: ports.EventRef{ID: 3, RunID: &runID}, Kind: "worker_protocol_activity", Detail: enc(map[string]any{"attempt": 1, "dispatch_id": 10, "stream": "s1", "phase": "started", "call": "c2"})},
		{Ref: ports.EventRef{ID: 4, RunID: &runID}, Kind: "worker_protocol_activity", Detail: enc(map[string]any{"attempt": 1, "dispatch_id": 10, "stream": "s1", "phase": "failed", "call": "c2"})},
	}
	if got := DeduplicateToolCalls(events); got != 2 {
		t.Fatalf("DeduplicateToolCalls = %d, want 2", got)
	}
}

func TestEvaluateInterventionSamplesPrecisionRecallAndDestinations(t *testing.T) {
	q := EvaluateInterventionSamples([]ports.RunEvalInterventionLabel{
		// Should alert & selected & delivered to two distinct authorized destinations -> NOT duplicate.
		{OccurrenceID: "occ-1", Destination: "dest-alice", Expected: "alert", Selected: true, Delivered: true, DeliveryAttempts: 1},
		{OccurrenceID: "occ-1", Destination: "dest-bob", Expected: "alert", Selected: true, Delivered: true, DeliveryAttempts: 1},
		// Should alert but missed.
		{OccurrenceID: "occ-2", Destination: "dest-alice", Expected: "alert", Selected: false},
		// Should quiet but woke up with duplicate delivery and wrong reply.
		{OccurrenceID: "occ-3", Destination: "dest-alice", Expected: "quiet", Selected: true, Delivered: true, DeliveryAttempts: 2, WrongReply: true},
		// Should quiet & stayed quiet.
		{OccurrenceID: "occ-4", Destination: "dest-alice", Expected: "quiet", Selected: false},
		// Unlabeled sample with delivery failure: never counted as correct.
		{OccurrenceID: "occ-5", Destination: "dest-alice", Expected: "", Selected: true, DeliveryFailed: true},
	})
	if q.ShouldAlertTotal != 3 || q.MissedAlerts != 1 {
		t.Fatalf("alert stats = %+v", q)
	}
	if q.ShouldQuietTotal != 2 || q.FalseWakeups != 1 {
		t.Fatalf("quiet stats = %+v", q)
	}
	if q.DuplicateDeliveries != 1 {
		t.Fatalf("duplicate_deliveries = %d, want 1 (distinct destinations must not count)", q.DuplicateDeliveries)
	}
	if q.SelectedButDeliveryFailed != 1 || q.WrongReplyContent != 1 || q.UnlabeledCount != 1 {
		t.Fatalf("secondary counters = %+v", q)
	}
}

type pagedEvalRows struct {
	ports.TaskRows
	pages [][]ports.Event
	calls int
}

func (r *pagedEvalRows) Events(_ context.Context, _ ports.TaskID, _ *ports.EventID, _ int) ([]ports.Event, error) {
	if r.calls >= len(r.pages) {
		return nil, nil
	}
	p := r.pages[r.calls]
	r.calls++
	return p, nil
}

func TestReadRunEvalEndToEndDedupesUsageAndPreservesGaps(t *testing.T) {
	taskID := ports.TaskID("task-" + strings.Repeat("5", 32))
	runID := ports.RunID("run-" + strings.Repeat("6", 32))
	gen := ports.Generation(1)
	attempt1 := ports.Attempt(1)
	t0 := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	enc := func(v any) ports.JSONDocument {
		raw, _ := json.Marshal(v)
		return raw
	}

	evDispatch := ports.Event{Ref: ports.EventRef{ID: 10, TaskID: taskID, RunID: &runID}, Kind: "worker_dispatch_open", OccurredAt: t0, Detail: enc(map[string]any{"attempt": 1})}
	evResolved := ports.Event{Ref: ports.EventRef{ID: 11, TaskID: taskID, RunID: &runID}, Kind: "worker_dispatch_resolved", OccurredAt: t0.Add(5 * time.Minute), Detail: enc(map[string]any{"dispatch_id": 10})}
	evCheckOpen := ports.Event{Ref: ports.EventRef{ID: 12, TaskID: taskID, RunID: &runID}, Kind: "verification_dispatch_open", OccurredAt: t0.Add(6 * time.Minute), Detail: enc(map[string]any{"attempt": 1})}
	evCheckDone := ports.Event{Ref: ports.EventRef{ID: 13, TaskID: taskID, RunID: &runID}, Kind: "checks_finished", OccurredAt: t0.Add(7 * time.Minute), Detail: enc(map[string]any{"attempt": 1, "passed": false, "failed_criteria": []string{"unit"}, "dispatch_id": 12})}
	// Cumulative usage: latest value (500) replaces earlier (200); missing sample counted without forcing 0.
	evUsage1 := ports.Event{Ref: ports.EventRef{ID: 14, TaskID: taskID, RunID: &runID}, Kind: "worker_usage", OccurredAt: t0.Add(3 * time.Minute), Detail: enc(map[string]any{"provider": "codex", "source": "cli", "scope": "turn", "mode": "cumulative", "total_tokens": 200})}
	evUsage2 := ports.Event{Ref: ports.EventRef{ID: 15, TaskID: taskID, RunID: &runID}, Kind: "worker_usage", OccurredAt: t0.Add(4 * time.Minute), Detail: enc(map[string]any{"provider": "codex", "source": "cli", "scope": "turn", "mode": "cumulative", "total_tokens": 500})}
	evUsageMissing := ports.Event{Ref: ports.EventRef{ID: 16, TaskID: taskID, RunID: &runID}, Kind: "worker_usage", OccurredAt: t0.Add(4 * time.Minute), Detail: enc(map[string]any{"provider": "codex", "source": "cli", "scope": "turn"})}
	// Notification lifecycle with missing ChannelAckTime (preserved as nil gap).
	evNoticeEnq := ports.Event{Ref: ports.EventRef{ID: 17, TaskID: taskID, RunID: &runID}, Kind: "notification_enqueued", OccurredAt: t0.Add(7 * time.Minute), Detail: enc(map[string]any{"notice_id": "n-1", "state": "pending"})}
	evNoticeIntent := ports.Event{Ref: ports.EventRef{ID: 18, TaskID: taskID, RunID: &runID}, Kind: "notification_dispatch_intent", OccurredAt: t0.Add(7*time.Minute + 5*time.Second), Detail: enc(map[string]any{"notice_id": "n-1", "state": "sending"})}

	rows := &pagedEvalRows{
		pages: [][]ports.Event{
			// Include a duplicate event ID (15) to verify deduplication never double-counts.
			{evDispatch, evResolved, evCheckOpen, evCheckDone, evUsage1, evUsage2, evUsage2, evUsageMissing, evNoticeEnq, evNoticeIntent},
		},
	}
	mat := contextManifestMaterial{}
	taskRec := ports.TaskRecord{Summary: ports.TaskSummary{Task: ports.TaskBinding{ID: taskID, Generation: &gen}}}
	runRec := ports.RunRecord{Binding: ports.RunBinding{RunID: runID}, Kind: ports.RunInitial}
	checks := []ports.CheckReceipt{{
		Proof: ports.ProofRef{
			ReceiptID: "rcpt-unit-1",
			Binding:   ports.ProofBinding{RunID: &runID, Attempt: &attempt1},
		},
	}}

	report, err := ReadRunEval(t.Context(), rows, mat, taskRec, &runRec, nil, checks)
	if err != nil {
		t.Fatalf("ReadRunEval failed: %v", err)
	}
	// Note: 1 minute silent gap between t0+5m and t0+6m has no question, so human_wait must remain 0.
	if report.Timing.ByCategorySeconds["human_wait"] != 0 {
		t.Fatalf("silent gap falsely attributed to human_wait: %+v", report.Timing)
	}
	if report.Timing.ByCategorySeconds["execution"] != 300 || report.Timing.ByCategorySeconds["host_check"] != 60 {
		t.Fatalf("timing categories = %+v", report.Timing)
	}
	if report.FirstPass.EvaluatedRuns != 1 || report.FirstPass.PassedFirstPass != 0 {
		t.Fatalf("first_pass = %+v", report.FirstPass)
	}
	if len(report.Rework) != 1 || !slices.Equal(report.Rework[0].ReceiptIDs, []string{"rcpt-unit-1"}) {
		t.Fatalf("rework = %+v", report.Rework)
	}
	if report.Usage.ProviderTotalTokens == nil || *report.Usage.ProviderTotalTokens != 500 {
		t.Fatalf("provider_total_tokens = %v, want 500", report.Usage.ProviderTotalTokens)
	}
	if report.Usage.MissingUsageSamples != 1 || report.Usage.EstimatedCost != nil {
		t.Fatalf("usage = %+v", report.Usage)
	}
	if len(report.Notifications) != 1 || report.Notifications[0].DecisionTime == nil || report.Notifications[0].SendIntentTime == nil || report.Notifications[0].ChannelAckTime != nil {
		t.Fatalf("notifications = %+v", report.Notifications)
	}
}
