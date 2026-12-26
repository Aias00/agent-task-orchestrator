package observer

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestEvaluateInterventionShadowAllDocumentedScenarios(t *testing.T) {
	taskID := ports.TaskID("task-11111111111111111111111111111111")

	cases := []struct {
		name           string
		sample         ports.InterventionSample
		wantAction     ports.InterventionAction
		wantRule       string
		wantNewFact    bool
		wantCheckScope bool
	}{
		{
			name: "explicit progress query answered even when unchanged",
			sample: ports.InterventionSample{
				SourceRef:              "feishu:msg-1",
				Channel:                "feishu_chat",
				TaskID:                 &taskID,
				Owner:                  "alice",
				Authorized:             true,
				ExplicitProgressQuery:  true,
				OnlyElapsedTimeChanged: true,
			},
			wantAction:     ports.InterventionReply,
			wantRule:       "explicit_progress_query",
			wantNewFact:    false,
			wantCheckScope: true,
		},
		{
			name: "group chatter vague mention returns no_reply without task creation",
			sample: ports.InterventionSample{
				SourceRef:                  "feishu:msg-2",
				Channel:                    "feishu_chat",
				Authorized:                 true,
				HasVerifiableLinkOrRequest: false,
			},
			wantAction:     ports.InterventionNoReply,
			wantRule:       "unverified_group_chatter",
			wantNewFact:    false,
			wantCheckScope: false,
		},
		{
			name: "follow-up on bot link replies even without keyword match",
			sample: ports.InterventionSample{
				SourceRef:                  "feishu:msg-3",
				Channel:                    "feishu_chat",
				TaskID:                     &taskID,
				Authorized:                 true,
				FollowupOnBotLink:          true,
				HasVerifiableLinkOrRequest: false,
			},
			wantAction:     ports.InterventionReply,
			wantRule:       "followup_bot_link",
			wantNewFact:    true,
			wantCheckScope: true,
		},
		{
			name: "same running host check with elapsed time only updates workbench",
			sample: ports.InterventionSample{
				SourceRef:              "obs:sample-1",
				Channel:                "observer_progress",
				NotificationMode:       "normal",
				TaskID:                 &taskID,
				Authorized:             true,
				SameHostCheckRunning:   true,
				OnlyElapsedTimeChanged: true,
			},
			wantAction:     ports.InterventionUpdateWorkbench,
			wantRule:       "running_check_elapsed_only",
			wantNewFact:    false,
			wantCheckScope: false,
		},
		{
			name: "same running host check respects explicit verbose periodic report",
			sample: ports.InterventionSample{
				SourceRef:              "obs:sample-2",
				Channel:                "observer_progress",
				NotificationMode:       "verbose",
				TaskID:                 &taskID,
				Authorized:             true,
				SameHostCheckRunning:   true,
				OnlyElapsedTimeChanged: true,
				PeriodicVerboseDue:     true,
			},
			wantAction:     ports.InterventionNotify,
			wantRule:       "respect_explicit_verbose_periodic",
			wantNewFact:    false,
			wantCheckScope: false,
		},
		{
			name: "first check failure with active rework updates workbench",
			sample: ports.InterventionSample{
				SourceRef:        "obs:sample-3",
				Channel:          "observer_progress",
				NotificationMode: "normal",
				TaskID:           &taskID,
				Authorized:       true,
				FirstCheckFailed: true,
				ReworkActive:     true,
			},
			wantAction:     ports.InterventionUpdateWorkbench,
			wantRule:       "first_failure_rework_active",
			wantNewFact:    true,
			wantCheckScope: true,
		},
		{
			name: "rework escalating into explicit blocker triggers notify",
			sample: ports.InterventionSample{
				SourceRef:        "obs:sample-4",
				Channel:          "observer_alert",
				NotificationMode: "quiet",
				TaskID:           &taskID,
				Authorized:       true,
				FirstCheckFailed: true,
				ReworkActive:     true,
				ExplicitBlocker:  true,
			},
			wantAction:     ports.InterventionNotify,
			wantRule:       "guardrail_explicit_blocker",
			wantNewFact:    true,
			wantCheckScope: true,
		},
		{
			name: "open human question never suppressed even in quiet mode",
			sample: ports.InterventionSample{
				SourceRef:        "obs:sample-5",
				Channel:          "observer_alert",
				NotificationMode: "quiet",
				TaskID:           &taskID,
				Authorized:       true,
				HasOpenQuestion:  true,
			},
			wantAction:     ports.InterventionNotify,
			wantRule:       "guardrail_human_decision",
			wantNewFact:    true,
			wantCheckScope: true,
		},
		{
			name: "pending manual acceptance never suppressed",
			sample: ports.InterventionSample{
				SourceRef:                  "obs:sample-6",
				Channel:                    "observer_alert",
				NotificationMode:           "quiet",
				TaskID:                     &taskID,
				Authorized:                 true,
				HasPendingManualAcceptance: true,
			},
			wantAction:     ports.InterventionNotify,
			wantRule:       "guardrail_human_decision",
			wantNewFact:    true,
			wantCheckScope: true,
		},
		{
			name: "confirmed failure never suppressed",
			sample: ports.InterventionSample{
				SourceRef:        "obs:sample-7",
				Channel:          "observer_alert",
				NotificationMode: "quiet",
				TaskID:           &taskID,
				Authorized:       true,
				ConfirmedFailure: true,
			},
			wantAction:     ports.InterventionNotify,
			wantRule:       "guardrail_confirmed_failure",
			wantNewFact:    true,
			wantCheckScope: true,
		},
		{
			name: "execution_unknown never suppressed or auto-retried",
			sample: ports.InterventionSample{
				SourceRef:        "obs:sample-8",
				Channel:          "observer_alert",
				NotificationMode: "quiet",
				TaskID:           &taskID,
				Authorized:       true,
				ExecutionUnknown: true,
			},
			wantAction:     ports.InterventionNotify,
			wantRule:       "guardrail_execution_unknown",
			wantNewFact:    true,
			wantCheckScope: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := EvaluateInterventionShadow(tc.sample)
			if rec.PolicyVersion != InterventionShadowPolicyVersion {
				t.Fatalf("policy_version = %q, want %q", rec.PolicyVersion, InterventionShadowPolicyVersion)
			}
			if rec.SourceRef != tc.sample.SourceRef {
				t.Fatalf("source_ref = %q, want %q", rec.SourceRef, tc.sample.SourceRef)
			}
			if rec.Relevance.AuthorizesAction {
				t.Fatal("shadow relevance must never authorize dispatch, resume, approval, or sending")
			}
			if rec.Relevance.CheckWarranted != tc.wantCheckScope {
				t.Fatalf("check_warranted = %v, want %v", rec.Relevance.CheckWarranted, tc.wantCheckScope)
			}
			if rec.FactCheck.HasNewFact != tc.wantNewFact {
				t.Fatalf("has_new_fact = %v, want %v", rec.FactCheck.HasNewFact, tc.wantNewFact)
			}
			if rec.Action != tc.wantAction || rec.MatchedRule != tc.wantRule {
				t.Fatalf("got action=%q rule=%q, want action=%q rule=%q", rec.Action, rec.MatchedRule, tc.wantAction, tc.wantRule)
			}
			if rec.Reason == "" || rec.BaselineAction == "" {
				t.Fatalf("expected non-empty reason and baseline_action: %+v", rec)
			}
		})
	}
}

func TestEvaluateInterventionBatchSequence(t *testing.T) {
	taskID := ports.TaskID("task-22222222222222222222222222222222")
	// Acceptance sequence: two unchanged samples stay quiet/workbench -> human question alerts -> direct query replies.
	recs := EvaluateInterventionBatch([]ports.InterventionSample{
		{SourceRef: "s1", Channel: "observer_progress", NotificationMode: "normal", TaskID: &taskID, Authorized: true, SameHostCheckRunning: true, OnlyElapsedTimeChanged: true},
		{SourceRef: "s2", Channel: "observer_progress", NotificationMode: "normal", TaskID: &taskID, Authorized: true, SameHostCheckRunning: true, OnlyElapsedTimeChanged: true},
		{SourceRef: "s3", Channel: "observer_alert", NotificationMode: "normal", TaskID: &taskID, Authorized: true, HasOpenQuestion: true},
		{SourceRef: "s4", Channel: "feishu_chat", TaskID: &taskID, Authorized: true, ExplicitProgressQuery: true, OnlyElapsedTimeChanged: true},
	})
	want := []ports.InterventionAction{
		ports.InterventionUpdateWorkbench,
		ports.InterventionUpdateWorkbench,
		ports.InterventionNotify,
		ports.InterventionReply,
	}
	for i, w := range want {
		if recs[i].Action != w {
			t.Fatalf("step %d action = %q, want %q", i, recs[i].Action, w)
		}
	}
}
