package observer

import "github.com/Aias00/agent-task-orchestrator/internal/ports"

// InterventionShadowPolicyVersion identifies the deterministic shadow rule set.
const InterventionShadowPolicyVersion = "shadow-v1"

// EvaluateInterventionShadow evaluates one sample using deterministic three-step
// rules (relevance -> new fact -> action) in shadow mode. It has zero side
// effects: it never creates tasks, invokes models, sends messages, or alters
// existing quiet/normal/verbose notification modes.
func EvaluateInterventionShadow(sample ports.InterventionSample) ports.InterventionRecommendation {
	baseline := sample.BaselineAction
	if baseline == "" {
		baseline = defaultBaselineAction(sample)
	}
	rel := evaluateRelevance(sample)
	fact := evaluateNewFact(sample)

	rec := ports.InterventionRecommendation{
		SourceRef:      sample.SourceRef,
		PolicyVersion:  InterventionShadowPolicyVersion,
		Relevance:      rel,
		FactCheck:      fact,
		BaselineAction: baseline,
	}

	// Hard guardrails: open human questions, pending manual acceptance,
	// confirmed failures, execution_unknown, and explicit blockers must never
	// be suppressed by shadow scoring or quiet rules.
	switch {
	case sample.ExecutionUnknown:
		rec.Action = ports.InterventionNotify
		rec.MatchedRule = "guardrail_execution_unknown"
		rec.Reason = "preserve reconciliation and alert for EXECUTION_UNKNOWN; never auto-retry or suppress"
		return rec
	case sample.HasOpenQuestion || sample.HasPendingManualAcceptance:
		rec.Action = ports.InterventionNotify
		rec.MatchedRule = "guardrail_human_decision"
		rec.Reason = "preserve pending human question or manual acceptance alert without suppression"
		return rec
	case sample.ConfirmedFailure:
		rec.Action = ports.InterventionNotify
		rec.MatchedRule = "guardrail_confirmed_failure"
		rec.Reason = "preserve confirmed failure notification and existing todo entries"
		return rec
	case sample.ExplicitBlocker:
		rec.Action = ports.InterventionNotify
		rec.MatchedRule = "guardrail_explicit_blocker"
		rec.Reason = "explicit blocker requires re-evaluation and operator notification"
		return rec
	}

	// Explicit user progress query must always be answered under current
	// authorization, even when task progress has not changed.
	if sample.ExplicitProgressQuery {
		rec.Action = ports.InterventionReply
		rec.MatchedRule = "explicit_progress_query"
		rec.Reason = "answer explicit progress query with latest authorized evidence and gaps even when unchanged"
		return rec
	}

	// Follow-up on a link/reply previously posted by the bot in the same thread
	// must not be hidden by keyword misses.
	if sample.FollowupOnBotLink {
		rec.Action = ports.InterventionReply
		rec.MatchedRule = "followup_bot_link"
		rec.Reason = "clarify follow-up referencing bot's own prior reply in the same thread"
		return rec
	}

	// Vague chatter in an authorized group chat without a concrete request or
	// verifiable task/link should return no_reply without creating tasks or
	// expanding group read scope.
	if sample.Channel == "feishu_chat" && !sample.HasVerifiableLinkOrRequest {
		rec.Action = ports.InterventionNoReply
		rec.MatchedRule = "unverified_group_chatter"
		rec.Reason = "ignore or return no_reply for vague group chatter without request or verifiable link"
		return rec
	}

	// First check failure while rework is already active updates the workbench
	// summary; if it later turns into an explicit blocker, guardrail above fires.
	if sample.FirstCheckFailed && sample.ReworkActive {
		rec.Action = ports.InterventionUpdateWorkbench
		rec.MatchedRule = "first_failure_rework_active"
		rec.Reason = "record initial failure and active rework handler in workbench summary; re-evaluate if blocked"
		return rec
	}

	// Same host check still running with only elapsed time changing: respect
	// explicit verbose periodic cadence, otherwise update workbench only and
	// never infer a stall from quiet output.
	if sample.SameHostCheckRunning && sample.OnlyElapsedTimeChanged {
		if sample.NotificationMode == "verbose" && sample.PeriodicVerboseDue {
			rec.Action = ports.InterventionNotify
			rec.MatchedRule = "respect_explicit_verbose_periodic"
			rec.Reason = "honor explicitly selected verbose periodic progress report without inferring stall"
			return rec
		}
		rec.Action = ports.InterventionUpdateWorkbench
		rec.MatchedRule = "running_check_elapsed_only"
		rec.Reason = "update workbench only when running host check has no new evidence; do not infer stall from quiet"
		return rec
	}

	rec.Action = ports.InterventionQuiet
	rec.MatchedRule = "no_new_fact_quiet"
	rec.Reason = "no new actionable fact requires proactive interruption"
	return rec
}

// EvaluateInterventionBatch runs shadow evaluation over a slice of samples in
// order with no side effects.
func EvaluateInterventionBatch(samples []ports.InterventionSample) []ports.InterventionRecommendation {
	out := make([]ports.InterventionRecommendation, len(samples))
	for i, s := range samples {
		out[i] = EvaluateInterventionShadow(s)
	}
	return out
}

func evaluateRelevance(sample ports.InterventionSample) ports.InterventionRelevance {
	rel := ports.InterventionRelevance{
		MatchedTask:      sample.TaskID,
		MatchedOwner:     sample.Owner,
		AuthorizesAction: false, // Relevance matching never authorizes dispatch, resume, approval, or sending.
	}
	switch {
	case sample.ExecutionUnknown || sample.HasOpenQuestion || sample.HasPendingManualAcceptance || sample.ConfirmedFailure || sample.ExplicitBlocker:
		rel.CheckWarranted = true
		rel.Reason = "actionable task state or decision matches authorized task scope"
	case sample.ExplicitProgressQuery || sample.FollowupOnBotLink:
		rel.CheckWarranted = true
		rel.Reason = "direct user inquiry or thread follow-up warrants checking authorized evidence"
	case sample.Channel == "feishu_chat" && !sample.HasVerifiableLinkOrRequest:
		rel.CheckWarranted = false
		rel.Reason = "no concrete request or verifiable task link in group chatter"
	case sample.SameHostCheckRunning && sample.OnlyElapsedTimeChanged:
		rel.CheckWarranted = false
		rel.Reason = "same running host check with elapsed time change only"
	case sample.TaskID != nil || sample.Owner != "":
		rel.CheckWarranted = true
		rel.Reason = "matched task or owner warrants inspection only"
	default:
		rel.CheckWarranted = false
		rel.Reason = "no matching task or owner"
	}
	return rel
}

func evaluateNewFact(sample ports.InterventionSample) ports.InterventionFactCheck {
	switch {
	case sample.ExecutionUnknown:
		return ports.InterventionFactCheck{HasNewFact: true, FactKind: "execution_unknown", Reason: "execution outcome is unknown and requires reconciliation"}
	case sample.HasOpenQuestion || sample.HasPendingManualAcceptance:
		return ports.InterventionFactCheck{HasNewFact: true, FactKind: "human_decision", Reason: "human question or manual acceptance is open"}
	case sample.ConfirmedFailure:
		return ports.InterventionFactCheck{HasNewFact: true, FactKind: "confirmed_failure", Reason: "confirmed task failure occurred"}
	case sample.ExplicitBlocker:
		return ports.InterventionFactCheck{HasNewFact: true, FactKind: "explicit_blocker", Reason: "issue escalated into an explicit blocker"}
	case sample.FollowupOnBotLink:
		return ports.InterventionFactCheck{HasNewFact: true, FactKind: "bot_link_followup", Reason: "user followed up on a link previously sent by the bot"}
	case sample.ExplicitProgressQuery:
		return ports.InterventionFactCheck{HasNewFact: !sample.OnlyElapsedTimeChanged, FactKind: "explicit_query", Reason: "explicit user query requires response regardless of progress delta"}
	case sample.FirstCheckFailed && sample.ReworkActive:
		return ports.InterventionFactCheck{HasNewFact: true, FactKind: "rework_in_progress", Reason: "initial check failed and rework is already active"}
	case sample.SameHostCheckRunning && sample.OnlyElapsedTimeChanged:
		return ports.InterventionFactCheck{HasNewFact: false, FactKind: "elapsed_time_only", Reason: "only elapsed duration changed on the same running host check"}
	case sample.Channel == "feishu_chat" && !sample.HasVerifiableLinkOrRequest:
		return ports.InterventionFactCheck{HasNewFact: false, FactKind: "unverified_chatter", Reason: "vague chatter carries no verifiable task fact"}
	default:
		return ports.InterventionFactCheck{HasNewFact: false, FactKind: "no_change", Reason: "no new fact observed"}
	}
}

func defaultBaselineAction(sample ports.InterventionSample) ports.InterventionAction {
	if sample.ExecutionUnknown || sample.HasOpenQuestion || sample.HasPendingManualAcceptance || sample.ConfirmedFailure || sample.ExplicitBlocker {
		return ports.InterventionNotify
	}
	if sample.Channel == "feishu_chat" {
		return ports.InterventionReply
	}
	if sample.NotificationMode == "verbose" && sample.PeriodicVerboseDue {
		return ports.InterventionNotify
	}
	if sample.NotificationMode == "quiet" {
		return ports.InterventionQuiet
	}
	return ports.InterventionUpdateWorkbench
}
