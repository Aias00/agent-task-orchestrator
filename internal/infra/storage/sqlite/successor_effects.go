package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

var _ ports.BudgetEffectHost = (*Local)(nil)

// recordBudgetBranch is part of the native evidence writer. Both inserts
// roll back if a local decision cannot commit. On a split authority only the
// native row and the matching pending delivery commit here.
func (s *Local) recordBudgetBranch(ctx context.Context, tx *sql.Tx, ref ports.EventRef, kind string) error {
	switch kind {
	case "worker_dispatch_open", "worker_dispatch_resolved", "question_answered", "worker_finished", "worker_failure_counted",
		"verification_dispatch_open", "verification_dispatch_resolved", "guardrail_violation",
		"review_round", "review_result_recorded", "review_call_validated", "review_round_aborted", "run_settled", "stop_observed", "run_launch_settled",
		ports.VerificationDispositionEvent, ports.VerificationRecheckEvent:
	default:
		return nil
	}
	if ref.RunID == nil {
		return nil
	}
	id, run := ref.TaskID, *ref.RunID
	var linked bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE task_id=? AND run_id=? AND kind='run_prepared'
		AND json_type(detail_json,'$.budget_admission')='object')`, id, run).Scan(&linked); err != nil || !linked && kind != "question_answered" {
		return err
	}
	var raw string
	if err := tx.QueryRowContext(ctx, "SELECT detail_json FROM events WHERE id=? AND task_id=? AND run_id=?", ref.ID, id, run).Scan(&raw); err != nil {
		return err
	}
	doc, err := record.Decode[record.Object](raw)
	if err != nil {
		return err
	}
	if kind == "stop_observed" || kind == "run_launch_settled" {
		if kind == "run_launch_settled" && record.Get[ports.EffectState](doc, "State") != ports.EffectNotIssued {
			return nil
		}
		if kind == "stop_observed" && record.Get[string](doc, "state") != "stopped" {
			return nil
		}
		// MarkRunStarted installs the executor and its budget preparation
		// together. A launch that ended before this point has no allowance
		// to close. Never look up the previous run's imported settlement.
		var unstarted bool
		if err := tx.QueryRowContext(ctx, `SELECT pid IS NULL AND pid_identity IS NULL AND NOT EXISTS (
			SELECT 1 FROM budget_delivery WHERE local_task=? AND run_id=?)
			FROM runs WHERE task_id=? AND id=?`, id, run, id, run).Scan(&unstarted); err != nil || unstarted {
			return err
		}
	}
	binding, err := s.existingLedger(ctx, tx, id, run)
	if err != nil {
		if kind != "stop_observed" && kind != "run_launch_settled" || !record.Is(err, ports.ErrBusy) {
			return err
		}
		// A STOP may beat the confirmation of a split preparation. Queue
		// its native closure behind the existing durable request. An unknown
		// launch or unresolved action cannot be cleared by that confirmation.
		var key, digest ports.SHA256
		if err = tx.QueryRowContext(ctx, `SELECT delivery_key,request_sha FROM budget_delivery
            WHERE local_task=? AND run_id=? AND instance=? AND json_extract(request,'$.Step')='prepare'
            AND decision IS NULL`, id, run, s.instance).Scan(&key, &digest); err != nil {
			return err
		}
		pending, loadErr := s.budgetDelivery(ctx, tx, key, digest)
		if loadErr != nil {
			return loadErr
		}
		binding = &pending.Event.Run
	}
	if binding == nil {
		if !linked && kind == "question_answered" {
			return nil
		}
		return record.Error(ports.ErrBindingChanged)
	}
	b := *binding
	e := ports.BudgetEvent{Run: b, Receipt: ref.ID}
	if kind == "review_call_validated" {
		dispatch := record.Get[ports.EventID](doc, "dispatch_id")
		m, err := s.issueRetry(ctx, tx, b, dispatch, ports.BudgetReviewCall)
		if err != nil {
			return err
		}
		a := m.Event.Action
		sha, err := task.EvidenceDigest("review_protocol/v1", []any{a.RoundPermit, a.Previous, a.Config, a.Member, a.Phase, a.FormatAttempt})
		if err != nil {
			return err
		}
		if err = doc.Set("call_proof", sha); err != nil {
			return err
		}
		raw, err = record.JSON(doc)
		if err != nil {
			return err
		}
		if err = affectedRow(tx, ctx, ports.ErrBindingChanged, "UPDATE events SET detail_json=? WHERE task_id=? AND run_id=? AND id=?", raw, id, run, ref.ID); err != nil {
			return err
		}
	}
	switch kind {
	case "worker_dispatch_open", "verification_dispatch_open", "guardrail_violation", "review_round":
		if kind == "guardrail_violation" {
			var diagnostic bool
			if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events d WHERE d.task_id=? AND d.run_id=? AND d.id<? AND d.kind='verification_dispatch_open'
                AND json_extract(d.detail_json,'$.source')='checks' AND json_extract(d.detail_json,'$.attempt')=? AND NOT EXISTS
                (SELECT 1 FROM events r WHERE r.task_id=d.task_id AND r.run_id=d.run_id AND r.id>d.id AND r.id<? AND r.kind='verification_dispatch_resolved'
                 AND json_extract(r.detail_json,'$.dispatch_id')=d.id))`, id, run, ref.ID, record.Get[int](doc, "attempt"), ref.ID).Scan(&diagnostic); err != nil || diagnostic {
				return err
			}
		}
		if kind == "guardrail_violation" && record.Get[ports.ProductID](doc, "product_id") == "" {
			return nil
		}
		return s.admitNativeIntent(ctx, tx, b, ref.ID, kind, raw, doc)
	case "question_answered":
		q, err := question(ctx, tx, record.Get[ports.RequestID](doc, "request_id"))
		if err != nil || q.Kind != ports.ReviewBudgetQuestion {
			return err
		}
		var inventory reviewInventory
		if err = tx.QueryRowContext(ctx, `SELECT id,run_id,json_extract(detail_json,'$.product_id') FROM events WHERE task_id=? AND kind='review_result_recorded'
         AND id<? AND json_extract(detail_json,'$.verdict')='request_changes' ORDER BY id DESC LIMIT 1`, id, ref.ID).Scan(&inventory.previousVerdict, &inventory.verdictRun, &inventory.product); err != nil {
			return err
		}
		e.Evidence, err = task.EvidenceDigest("budget_native/v1", []any{b.Head.Location, run, ref.ID, kind, ports.JSONDocument(raw)})
		if err != nil {
			return err
		}
		if err = inventory.approval(ctx, tx, &e, doc); err != nil {
			return err
		}
		_, err = s.journalDecision(ctx, tx, e)
		return err
	case ports.VerificationRecheckEvent:
		facts, err := record.Decode[ports.VerificationRecheckEvidence](raw)
		if err != nil {
			return err
		}
		facts.Event = ref.ID
		e.Step, e.Recheck = ports.BudgetRecheck, &facts
		_, err = s.journalDecision(ctx, tx, e)
		return err
	case "run_launch_settled", "stop_observed":
		var alreadyClosed bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM budget_delivery WHERE local_task=? AND run_id=? AND json_extract(request,'$.Step')='close')`, id, run).Scan(&alreadyClosed); err != nil || alreadyClosed {
			return err
		}
		fallthrough
	case "run_settled":
		// The terminal observation can be stored even while an uncertain
		// provider effect keeps the authority fenced. A close decision alone
		// may make a new preparation eligible.
		if b.Head.Location.Site.Authority == ports.LocalAuthority && b.Head.Location.Key.Parent == "" {
			live, err := s.localBudget(ctx, tx).LiveBudget(b)
			if err != nil {
				return err
			}
			if live.Open > 0 || live.Uncertain > 0 {
				if kind != "stop_observed" {
					return record.Error(ports.ErrBusy)
				}
				return nil
			}
		}
		e.Step = ports.BudgetClose
		_, err = s.journalDecision(ctx, tx, e)
		return err
	}
	stage := ports.BudgetWorker
	dispatch := record.Get[ports.EventID](doc, "dispatch_id")
	result := ports.BudgetResult{Effect: ports.EffectApplied, Receipt: ref.ID}
	switch kind {
	case "worker_dispatch_resolved":
		result.Effect = record.Get[ports.EffectState](doc, "state")
		if result.Effect == ports.EffectApplied {
			return nil
		}
	case "worker_failure_counted", "worker_finished":
		if kind == "worker_failure_counted" {
			if err = tx.QueryRowContext(ctx, `SELECT id,detail_json FROM events WHERE task_id=? AND run_id=? AND kind='worker_finished'
				AND id>? AND id<? AND json_extract(detail_json,'$.dispatch_id')=? AND json_extract(detail_json,'$.attempt')=?
				AND json_extract(detail_json,'$.status')=?`, id, run, dispatch, ref.ID, dispatch, record.Get[ports.Attempt](doc, "attempt"), ports.WorkerFailed).Scan(&e.Receipt, &raw); err != nil {
				return err
			}
			doc, err = record.Decode[record.Object](raw)
			if err != nil {
				return err
			}
			result.Receipt = e.Receipt
		}
		var effect ports.EffectState
		if err = tx.QueryRowContext(ctx, `SELECT json_extract(detail_json,'$.state') FROM events WHERE task_id=? AND run_id=? AND id>? AND id<? AND kind='worker_dispatch_resolved'
			AND json_extract(detail_json,'$.dispatch_id')=?`, id, run, dispatch, e.Receipt, dispatch).Scan(&effect); err != nil {
			return err
		}
		if effect != ports.EffectApplied {
			return nil
		}
		result.Worker, result.WorkerError = record.Get[ports.WorkerStatus](doc, "status"), record.Get[ports.ErrorCode](doc, "budget_error")
		if kind == "worker_finished" && result.Worker == ports.WorkerFailed && result.WorkerError == "" {
			return nil
		}
	case "verification_dispatch_resolved":
		if doc["exit_reason"] != nil {
			return s.recordVerifiedExit(ctx, tx, b, ref, doc)
		}
		if record.Get[string](doc, "source") != "checks" {
			return nil
		}
		stage = ports.BudgetChecks
		if !record.Get[bool](doc, "passed") {
			return nil
		}
		result.Checks = &ports.BudgetCheckResult{Passed: true}
	case ports.VerificationDispositionEvent:
		x, err := record.Decode[ports.VerificationDisposition](raw)
		if err != nil {
			return err
		}
		if x.Dispatch != nil {
			dispatch, stage = *x.Dispatch, ports.BudgetChecks
		} else if x.Guardrail != nil {
			dispatch, stage = *x.Guardrail, ports.BudgetGuardrail
		} else {
			return record.Error(ports.ErrInvalidEvidence)
		}
		result.Checks = &ports.BudgetCheckResult{RepairEligible: x.RepairAuthorized, Issues: x.Issues}
		if x.Dispatch != nil {
			var code *ports.ErrorCode
			if err = tx.QueryRowContext(ctx, `SELECT json_extract(detail_json,'$.failure') FROM events WHERE run_id=? AND task_id=? AND kind='checks_finished'
				AND json_extract(detail_json,'$.dispatch_id')=? AND id<?`, run, id, dispatch, ref.ID).Scan(&code); err != nil {
				return err
			}
			if code != nil {
				result.Checks = &ports.BudgetCheckResult{Failure: code}
			}
		}
	case "review_call_validated":
		stage = ports.BudgetReviewCall
		result.CallStatus = record.Get[string](doc, "protocol")
	case "review_result_recorded", "review_round_aborted":
		stage = ports.BudgetReview
		if err = tx.QueryRowContext(ctx, `SELECT id FROM events WHERE run_id=? AND task_id=? AND kind='review_round'
			AND json_extract(detail_json,'$.round')=? AND json_extract(detail_json,'$.attempt')=?`, run, id, record.Get[int](doc, "round"), record.Get[ports.Attempt](doc, "attempt")).Scan(&dispatch); err != nil {
			return err
		}
		if kind == "review_round_aborted" {
			result.Effect = ports.EffectRejected
		} else {
			if err = tx.QueryRowContext(ctx, `SELECT id FROM reviews WHERE task_id=? AND run_id=? AND round=? AND product_id=? AND verdict=? AND reviewer_sha256=?`,
				id, run, record.Get[int](doc, "round"), record.Get[ports.ProductID](doc, "product_id"), record.Get[string](doc, "verdict"), record.Get[ports.SHA256](doc, "config_sha256")).Scan(&result.ReviewID); err != nil {
				return err
			}
			result.Verdict = record.Get[string](doc, "verdict")
		}
	}
	e.Step, e.Result = ports.BudgetSettle, &result
	if kind == "review_round_aborted" || result.Effect == ports.EffectNotIssued {
		// A STOP error may also mean a claim committed but its reply was lost.
		// Serialize this check with ClaimBudgetEffect in the same journal.
		checkClaim := stage == ports.BudgetWorker && record.Get[ports.ErrorCode](doc, "reason") == ports.ErrStopped
		return s.settleBeforeCall(ctx, tx, e, dispatch, stage, checkClaim)
	}
	open, err := s.issueRetry(ctx, tx, b, dispatch, stage)
	if err != nil {
		return err
	}
	e.Permit = open.Decision.Permit
	if result.Effect == ports.EffectUnknown {
		e.Step, e.Result = ports.BudgetUnknown, nil
	}
	_, err = s.journalDecision(ctx, tx, e)
	return err
}

// A worker may consume only the entitlement of the last applicable
// disposition on its own head. A panel response links the last validated
// call, including an invalid formatting receipt.
func (s *Local) admitNativeIntent(ctx context.Context, tx *sql.Tx, b ports.BudgetRun, id ports.EventID, kind, raw string, doc record.Object) error {
	local := b.Head.Location.Local
	e := ports.BudgetEvent{Run: b, Step: ports.BudgetReserve, Receipt: id}
	a := &e.Action
	a.Intent, a.Stage = id, ports.BudgetStage(kind)
	a.Attempt = record.Get[ports.Attempt](doc, "attempt")
	a.Input, a.Product = record.Get[ports.SHA256](doc, "input_sha256"), record.Get[ports.ProductID](doc, "product_id")
	switch kind {
	case "worker_dispatch_open":
		var key, hash ports.SHA256
		// A worker that actually ran ends the repair entitlement, even when
		// its reported failure sends the executor back to the worker stage.
		// Only a proven non-issue leaves the disposition eligible for rebind.
		err := tx.QueryRowContext(ctx, `SELECT d.delivery_key,d.request_sha FROM budget_delivery d
			JOIN events e ON e.task_id=d.local_task AND e.run_id=d.run_id AND e.id=d.event_id
			WHERE d.local_task=? AND d.run_id=? AND d.instance=? AND (
				json_extract(d.request,'$.Result.Checks') IS NOT NULL OR
				(e.kind IN ('worker_dispatch_resolved','worker_finished') AND json_extract(d.request,'$.Result.Effect')<>?))
			ORDER BY d.event_id DESC LIMIT 1`, local, b.Run, s.instance, ports.EffectNotIssued).Scan(&key, &hash)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil {
			decision, err := s.budgetDelivery(ctx, tx, key, hash)
			if err != nil {
				return err
			}
			if decision.Decision == nil {
				return record.Error(ports.ErrBusy)
			}
			if decision.Decision.RepairPermit != "" {
				origin, err := s.reservedBudgetIntent(ctx, tx, decision.Event)
				if err != nil {
					return err
				}
				a.RepairPermit, a.RepairProduct, a.RepairReceipt = decision.Decision.RepairPermit, origin.Product, decision.Event.Receipt
			}
		}
	case "review_round":
		a.Config = record.Get[ports.SHA256](doc, "config_sha256")
		a.Round = record.Get[int](doc, "round")
	case "verification_dispatch_open":
		if record.Get[string](doc, "source") == "reviewer" {
			a.Stage = ports.BudgetReviewCall
			a.Member, a.Phase = record.Get[string](doc, "member_id"), record.Get[ports.ReviewPhase](doc, "phase")
			a.Round, a.FormatAttempt = record.Get[int](doc, "round"), record.Get[int](doc, "format_attempt")+1
			var head ports.EventID
			if err := tx.QueryRowContext(ctx, "SELECT id FROM events WHERE task_id=? AND run_id=? AND kind='review_round' AND json_extract(detail_json,'$.round')=?", local, b.Run, a.Round).Scan(&head); err != nil {
				return err
			}
			parent, err := s.issueRetry(ctx, tx, b, head, ports.BudgetReview)
			if err != nil {
				return err
			}
			a.Config, a.RoundPermit = parent.Event.Action.Config, parent.Decision.Permit
			if err = tx.QueryRowContext(ctx, `SELECT coalesce((SELECT event_sha FROM budget_delivery WHERE local_task=? AND run_id=? AND event_id>?
				AND json_extract(request,'$.Result.CallStatus')<>'' AND decision IS NOT NULL ORDER BY event_id DESC LIMIT 1),'')`, local, b.Run, head).Scan(&a.Previous); err != nil {
				return err
			}
		}
	}
	reserve, err := s.journalDecision(ctx, tx, e)
	if err != nil {
		return err
	}
	if a.Stage == ports.BudgetReview || a.Stage == ports.BudgetGuardrail {
		if reserve.Permit == "" && b.Head.Location.Site.Authority == ports.LocalAuthority && b.Head.Location.Key.Parent == "" {
			return record.Error(ports.ErrBindingChanged)
		}
		if a.Stage == ports.BudgetReview {
			// The aggregate is an internal action. Provider calls use their own
			// one-shot CAS under this round's reservation.
			ref, err := s.nativeEvent(ctx, tx, local, &b.Run, "review_round_started", map[string]any{
				"dispatch_id": a.Intent, "attempt": a.Attempt, "round": a.Round, "config_sha256": a.Config, "product_id": a.Product})
			if err != nil {
				return err
			}
			_, err = s.journalDecision(ctx, tx, ports.BudgetEvent{Run: b, Step: ports.BudgetIssue, Permit: reserve.Permit, Receipt: ref.ID})
			return err
		}
	}
	return nil
}

func (s *Local) IssueBudgetEffect(ctx context.Context, owner ports.RunBinding, r ports.BudgetRun, stage ports.BudgetStage, dispatch ports.EventID) (out ports.BudgetDelivery, err error) {
	err = s.write(ctx, func(tx *sql.Tx) error {
		_, bound, err := s.owned(ctx, tx, owner, false)
		if err != nil {
			return err
		}
		if bound.Preparation == nil || bound.Preparation.RetryAuthority == nil || bound.Preparation.RetryAuthority.Run != r {
			return record.Error(ports.ErrBindingChanged)
		}
		msg, err := s.issueRetry(ctx, tx, r, dispatch, stage)
		if err != nil {
			return err
		}
		permit := msg.Decision.Permit
		if msg.Event.Action.Attempt != owner.Attempt {
			return record.Error(ports.ErrBindingChanged)
		}
		// Recovery can return the durable issuance. The execution CAS still
		// decides whether this process may actually enter the provider.
		var key, digest ports.SHA256
		err = tx.QueryRowContext(ctx, `SELECT delivery_key,request_sha FROM budget_delivery WHERE local_task=? AND run_id=? AND
			json_extract(request,'$.Step')='issue' AND json_extract(request,'$.Permit')=?`, owner.Task.ID, r.Run, permit).Scan(&key, &digest)
		if err == nil {
			out, err = s.budgetDelivery(ctx, tx, key, digest)
			return err
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		ref, err := s.nativeEvent(ctx, tx, owner.Task.ID, &r.Run, "budget_issue_witness", map[string]any{"dispatch_id": dispatch, "attempt": msg.Event.Action.Attempt, "permit": permit, "stage": stage})
		if err != nil {
			return err
		}
		e := ports.BudgetEvent{Run: r, Permit: permit, Receipt: ref.ID, Step: ports.BudgetIssue}
		if _, err = s.journalDecision(ctx, tx, e); err != nil {
			return err
		}
		if err = tx.QueryRowContext(ctx, "SELECT delivery_key,request_sha FROM budget_delivery WHERE local_task=? AND run_id=? AND event_id=?", owner.Task.ID, r.Run, ref.ID).Scan(&key, &digest); err != nil {
			return err
		}
		out, err = s.budgetDelivery(ctx, tx, key, digest)
		return err
	})
	return
}

func (s *Local) preparedBudgetGroup(ctx context.Context, tx *sql.Tx, b ports.BudgetRun) (g ports.SHA256, err error) {
	err = tx.QueryRowContext(ctx, "SELECT json_extract(decision,'$.Group') FROM budget_delivery WHERE local_task=? AND run_id=? AND json_extract(request,'$.Step')='prepare' AND decision IS NOT NULL", b.Head.Location.Local, b.Run).Scan(&g)
	return
}

// A native owner/child exit clears just this call. A claimed provider with
// unknown delivery keeps its permit until recovery produces final evidence.
func (s *Local) recordVerifiedExit(ctx context.Context, tx *sql.Tx, b ports.BudgetRun, ref ports.EventRef, doc record.Object) error {
	stage := ports.BudgetChecks
	if record.Get[string](doc, "source") == "reviewer" {
		stage = ports.BudgetReviewCall
	}
	dispatch := record.Get[ports.EventID](doc, "dispatch_id")
	event := ports.BudgetEvent{Step: ports.BudgetSettle, Run: b, Receipt: ref.ID,
		Result: &ports.BudgetResult{Effect: ports.EffectRejected, Receipt: ref.ID}}
	if record.Get[*ports.ProcessIdentity](doc, "child") == nil {
		event.Result.Effect = ports.EffectNotIssued
		return s.settleBeforeCall(ctx, tx, event, dispatch, stage, true)
	}
	open, err := s.issueRetry(ctx, tx, b, dispatch, stage)
	if err != nil {
		return err
	}
	event.Permit = open.Decision.Permit
	_, err = s.journalDecision(ctx, tx, event)
	return err
}

// STOP can arrive after the native intent commits but before the split
// authority replies. Queue the proven non-issue behind that intent. Only
// bindBudgetEvidence may reconstruct a missing permit from the original row.
func (s *Local) settleBeforeCall(ctx context.Context, tx *sql.Tx, e ports.BudgetEvent, dispatch ports.EventID, stage ports.BudgetStage, checkClaim bool) error {
	id, run := e.Run.Head.Location.Local, e.Run.Run
	var pending bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM budget_delivery
		WHERE local_task=? AND run_id=? AND instance=? AND event_id=? AND decision IS NULL)`,
		id, run, s.instance, dispatch).Scan(&pending); err != nil {
		return err
	}
	if !pending {
		open, err := s.issueRetry(ctx, tx, e.Run, dispatch, stage)
		if err != nil {
			return err
		}
		e.Permit = open.Decision.Permit
		if checkClaim {
			var claimed bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM budget_delivery WHERE local_task=? AND run_id=? AND dispatch_claim=?)`, id, run, e.Permit).Scan(&claimed); err != nil {
				return err
			}
			if claimed {
				return record.Error(ports.ErrExecutionUnknown)
			}
		}
	}
	_, err := s.journalDecision(ctx, tx, e)
	return err
}

// The executor can die between panel members, after the last validated
// call, or after the panel interruption but before the controller's defer.
// Only a native terminal observation with no outstanding provider effects can
// finish that internal round. A committed verdict has its own delivery.
func (s *Local) settleInterruptedReview(ctx context.Context, tx *sql.Tx, b ports.RunBinding, reason ports.ErrorCode) error {
	id, run := b.Task.ID, b.RunID
	var intent ports.EventID
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT i.id,i.detail_json FROM events i
		JOIN budget_delivery d ON d.local_task=i.task_id AND d.run_id=i.run_id AND d.event_id=i.id
		WHERE i.task_id=? AND i.run_id=? AND i.kind='review_round' AND d.instance=? AND NOT EXISTS (
		SELECT 1 FROM events f WHERE f.task_id=i.task_id AND f.run_id=i.run_id AND f.id>i.id
		AND f.kind IN ('review_result_recorded','review_round_aborted')) ORDER BY i.id DESC LIMIT 1`, id, run, s.instance).Scan(&intent, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	doc, err := record.Decode[record.Object](raw)
	if err != nil {
		return err
	}
	round := record.Get[int](doc, "round")
	if err = doc.Set("dispatch_id", intent); err != nil {
		return err
	}
	if err = doc.Set("state", ports.EffectRejected); err != nil {
		return err
	}
	var conflict bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM reviews WHERE task_id=?1 AND run_id=?2 AND round=?3)
		OR EXISTS(SELECT 1 FROM acpx_reviews WHERE task_id=?1 AND (`+acpUnresolved+`))
		OR EXISTS(SELECT 1 FROM events i WHERE i.task_id=?1 AND i.run_id=?2 AND i.id>?4 AND i.kind='verification_dispatch_open'
			AND json_extract(i.detail_json,'$.source')='reviewer' AND NOT EXISTS (
			SELECT 1 FROM events t WHERE t.task_id=i.task_id AND t.run_id=i.run_id AND t.id>i.id
			AND json_extract(t.detail_json,'$.dispatch_id')=i.id AND (t.kind='review_call_validated' OR
			t.kind='verification_dispatch_resolved' AND json_type(t.detail_json,'$.exit_reason')='text')))`,
		id, run, round, intent).Scan(&conflict); err != nil || conflict {
		return err
	}
	var group int64
	err = tx.QueryRowContext(ctx, "SELECT id FROM review_groups WHERE task_id=? AND run_id=? AND round=? AND state='running'", id, run, round).Scan(&group)
	if err == nil {
		if err = s.interruptReviewGroup(ctx, tx, group, ports.ReviewerRequestBinding{Run: b, Round: round}, reason); err != nil {
			return err
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	_, err = s.event(ctx, tx, id, &run, "review_round_aborted", doc)
	return err
}
