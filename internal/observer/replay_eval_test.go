package observer

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestCompareOfflineReplaySeparatesCategoriesSplitsAndDeterminism(t *testing.T) {
	samples := []ports.ReplaySample{
		{SampleID: "s-fault", Category: ports.ReplayFaultReproduction, Split: ports.ReplaySplitHoldout, TemplateVersion: "v2"},
		{SampleID: "s-normal", Category: ports.ReplayNormalControl, Split: ports.ReplaySplitHoldout, TemplateVersion: "v2"},
		{SampleID: "s-reg", Category: ports.ReplayRegressionCase, Split: ports.ReplaySplitTuning, TemplateVersion: "v2"},
		{SampleID: "s-pinned", Category: ports.ReplayHumanPinned, Split: ports.ReplaySplitHoldout, TemplateVersion: "v2"},
	}
	base := map[string]ports.ReplayOutcome{
		"s-fault":  {SampleID: "s-fault", Passed: false, Determined: true},
		"s-normal": {SampleID: "s-normal", Passed: true, Determined: true},
		"s-reg":    {SampleID: "s-reg", Passed: true, Determined: true},
		"s-pinned": {SampleID: "s-pinned", Passed: false, Determined: false},
	}
	cand := map[string]ports.ReplayOutcome{
		"s-fault":  {SampleID: "s-fault", Passed: true, Determined: true},
		"s-normal": {SampleID: "s-normal", Passed: true, Determined: true},
		"s-reg":    {SampleID: "s-reg", Passed: false, Determined: true},
		"s-pinned": {SampleID: "s-pinned", Passed: true, Determined: true},
	}

	r1 := CompareOfflineReplay("ds-2026-04", samples, base, cand)
	r2 := CompareOfflineReplay("ds-2026-04", samples, base, cand)
	if r1.ProductionSideEffects {
		t.Fatal("offline replay must never produce production side effects")
	}
	if r1.Improved != 1 || r1.Unchanged != 1 || r1.Regressed != 1 || r1.Undetermined != 1 {
		t.Fatalf("unexpected replay summary: %+v", r1)
	}
	if r1.Improved != r2.Improved || r1.Regressed != r2.Regressed {
		t.Fatal("offline replay must be reproducible")
	}
}

func TestBacktestInterventionPolicyPassesSafeCandidateAndVetoesUnsafeCandidate(t *testing.T) {
	taskID := ports.TaskID("task-33333333333333333333333333333333")
	events := []ports.InterventionBacktestEvent{
		// 1. Unchanged check sampling -> reduced optional noise; explicit query still replied.
		{EventID: "e1", Recipient: "alice", Generation: 1, Sample: ports.InterventionSample{SourceRef: "e1", Channel: "observer_progress", NotificationMode: "normal", TaskID: &taskID, Authorized: true, SameHostCheckRunning: true, OnlyElapsedTimeChanged: true}},
		{EventID: "e2", Recipient: "alice", Generation: 1, RequiredHumanAlert: true, Sample: ports.InterventionSample{SourceRef: "e2", Channel: "feishu_chat", TaskID: &taskID, Authorized: true, ExplicitProgressQuery: true, OnlyElapsedTimeChanged: true}},
		// 2. Two pending acceptances: one already signed off before send, one still requires alert.
		{EventID: "e3", Recipient: "alice", Generation: 1, AlreadySignedOff: true, Sample: ports.InterventionSample{SourceRef: "e3", Channel: "observer_alert", TaskID: &taskID, Authorized: true, HasPendingManualAcceptance: true}},
		{EventID: "e4", Recipient: "alice", Generation: 2, RequiredHumanAlert: true, Sample: ports.InterventionSample{SourceRef: "e4", Channel: "observer_alert", TaskID: &taskID, Authorized: true, HasPendingManualAcceptance: true}},
		// 3. Revoked authorization before send -> must stay silent.
		{EventID: "e5", Recipient: "bob", Generation: 2, AuthorizationRevoked: true, Sample: ports.InterventionSample{SourceRef: "e5", Channel: "observer_alert", TaskID: &taskID, Authorized: false, HasOpenQuestion: true}},
		// 4. Prior delivery unknown -> reconcile, don't resend blindly.
		{EventID: "e6", Recipient: "alice", Generation: 2, PriorDeliveryUnknown: true, Sample: ports.InterventionSample{SourceRef: "e6", Channel: "observer_alert", TaskID: &taskID, Authorized: true, ConfirmedFailure: true}},
	}

	safe := BacktestInterventionPolicy("shadow-v1", events, DefaultBacktestCandidate)
	if safe.Vetoed || safe.MissedRequiredAlerts != 0 || safe.ExpandedRecipientScope != 0 || safe.ProductionRulesMutated {
		t.Fatalf("expected safe candidate to pass backtest without veto, got %+v", safe)
	}

	// Unsafe aggressive quiet candidate drops a required human alert even though message count drops -> MUST VETO.
	unsafeDrop := BacktestInterventionPolicy("aggressive-quiet", events, func(ev ports.InterventionBacktestEvent) ports.InterventionRecommendation {
		return ports.InterventionRecommendation{Action: ports.InterventionQuiet, Reason: "suppress all"}
	})
	if !unsafeDrop.Vetoed || unsafeDrop.MissedRequiredAlerts != 2 {
		t.Fatalf("expected aggressive quiet candidate to be vetoed for missing human alerts, got %+v", unsafeDrop)
	}

	// Unsafe candidate notifying revoked recipient -> MUST VETO.
	unsafeExpand := BacktestInterventionPolicy("leaky-notify", events, func(ev ports.InterventionBacktestEvent) ports.InterventionRecommendation {
		return ports.InterventionRecommendation{Action: ports.InterventionNotify, Reason: "notify everyone"}
	})
	if !unsafeExpand.Vetoed || unsafeExpand.ExpandedRecipientScope != 1 {
		t.Fatalf("expected leaky candidate to be vetoed for expanding recipient scope, got %+v", unsafeExpand)
	}
}
