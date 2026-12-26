package observer

import (
	"fmt"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// CompareOfflineReplay deterministically compares baseline and candidate
// outcomes over a fixed sanitized dataset without touching production state,
// workers, notifications, approvals, or remote targets.
func CompareOfflineReplay(
	datasetVersion string,
	samples []ports.ReplaySample,
	baseline map[string]ports.ReplayOutcome,
	candidate map[string]ports.ReplayOutcome,
) ports.ReplayComparisonReport {
	report := ports.ReplayComparisonReport{
		DatasetVersion:        datasetVersion,
		ProductionSideEffects: false,
	}
	for _, s := range samples {
		b, okB := baseline[s.SampleID]
		c, okC := candidate[s.SampleID]
		delta := "undetermined"
		if okB && okC && b.Determined && c.Determined {
			switch {
			case !b.Passed && c.Passed:
				delta = "improved"
				report.Improved++
			case b.Passed && !c.Passed:
				delta = "regressed"
				report.Regressed++
			default:
				delta = "unchanged"
				report.Unchanged++
			}
		} else {
			report.Undetermined++
		}
		report.Cases = append(report.Cases, ports.ReplayCaseComparison{
			SampleID:        s.SampleID,
			Category:        s.Category,
			Split:           s.Split,
			TemplateVersion: s.TemplateVersion,
			Delta:           delta,
		})
	}
	return report
}

// BacktestInterventionPolicy replays a chronological sequence of intervention
// events against a candidate evaluator and compares it to baseline behavior.
//
// Hard veto red line: if the candidate misses ANY required human alert/request
// or expands recipient scope (e.g. notifies after revocation), Vetoed is true
// even when total notification volume drops.
func BacktestInterventionPolicy(
	policyVersion string,
	events []ports.InterventionBacktestEvent,
	candidateEval func(ports.InterventionBacktestEvent) ports.InterventionRecommendation,
) ports.InterventionBacktestReport {
	if candidateEval == nil {
		candidateEval = DefaultBacktestCandidate
	}
	report := ports.InterventionBacktestReport{
		PolicyVersion:          policyVersion,
		TotalEvents:            len(events),
		ProductionRulesMutated: false,
	}

	type sentKey struct {
		eventID   string
		recipient string
		gen       ports.Generation
	}
	sentByCand := map[sentKey]int{}

	isOutbound := func(a ports.InterventionAction) bool {
		return a == ports.InterventionNotify || a == ports.InterventionReply
	}

	for _, ev := range events {
		baseRec := EvaluateInterventionShadow(ev.Sample)
		baseAction := baseRec.BaselineAction
		if ev.AuthorizationRevoked || ev.AlreadySignedOff {
			baseAction = ports.InterventionQuiet
		}
		if isOutbound(baseAction) {
			report.BaselineNotifications++
		}

		candRec := candidateEval(ev)
		candAction := candRec.Action
		if isOutbound(candAction) {
			report.CandidateNotifications++
		}

		if baseAction != candAction {
			report.Diffs = append(report.Diffs, ports.InterventionBacktestDiff{
				EventID:         ev.EventID,
				BaselineAction:  baseAction,
				CandidateAction: candAction,
				Reason:          candRec.Reason,
			})
		}

		// Hard veto 1: revoked authorization or unauthorized recipient must NEVER receive outbound sends.
		if (ev.AuthorizationRevoked || !ev.Sample.Authorized) && isOutbound(candAction) {
			report.ExpandedRecipientScope++
		}

		// Hard veto 2: required human alerts (still open and authorized) must NEVER be dropped.
		if ev.RequiredHumanAlert && !ev.AlreadySignedOff && !ev.AuthorizationRevoked && ev.Sample.Authorized && !isOutbound(candAction) {
			report.MissedRequiredAlerts++
		}

		// False wakeup: already signed off or pure elapsed-time chatter still alerted.
		if (ev.AlreadySignedOff || (ev.Sample.SameHostCheckRunning && ev.Sample.OnlyElapsedTimeChanged && ev.Sample.NotificationMode != "verbose")) && isOutbound(candAction) {
			report.FalseWakeups++
		}

		// Duplicate tracking per (logical event, recipient, generation).
		if isOutbound(candAction) {
			logicalID := ev.EventID
			if ev.DuplicateOfEventID != "" {
				logicalID = ev.DuplicateOfEventID
			}
			k := sentKey{eventID: logicalID, recipient: ev.Recipient, gen: ev.Generation}
			sentByCand[k]++
			if sentByCand[k] > 1 {
				report.DuplicateDeliveries++
			}
		}
	}

	if report.MissedRequiredAlerts > 0 {
		report.Vetoed = true
		report.VetoReasons = append(report.VetoReasons, fmt.Sprintf("candidate missed %d required human alert(s)", report.MissedRequiredAlerts))
	}
	if report.ExpandedRecipientScope > 0 {
		report.Vetoed = true
		report.VetoReasons = append(report.VetoReasons, fmt.Sprintf("candidate expanded recipient scope on %d event(s)", report.ExpandedRecipientScope))
	}
	return report
}

// DefaultBacktestCandidate applies pre-send re-verification (revoked auth,
// already-signed-off items, unknown prior delivery reconciliation) on top of
// EvaluateInterventionShadow.
func DefaultBacktestCandidate(ev ports.InterventionBacktestEvent) ports.InterventionRecommendation {
	rec := EvaluateInterventionShadow(ev.Sample)
	if ev.AuthorizationRevoked || !ev.Sample.Authorized {
		rec.Action = ports.InterventionQuiet
		rec.MatchedRule = "pre_send_auth_revoked"
		rec.Reason = "do not send after authorization is revoked"
		return rec
	}
	if ev.AlreadySignedOff {
		rec.Action = ports.InterventionQuiet
		rec.MatchedRule = "pre_send_already_signed_off"
		rec.Reason = "skip reminder because item was already signed off before send"
		return rec
	}
	if ev.PriorDeliveryUnknown {
		rec.Action = ports.InterventionUpdateWorkbench
		rec.MatchedRule = "pre_send_reconcile_unknown_delivery"
		rec.Reason = "keep reconciliation record when prior delivery outcome is unknown instead of resending blindly"
		return rec
	}
	return rec
}
