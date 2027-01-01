package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"os"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

const nativePending = `SELECT EXISTS(SELECT 1 FROM events offer WHERE offer.task_id=? AND offer.kind='native_input_offered'
	AND NOT EXISTS(SELECT 1 FROM events result WHERE result.task_id=offer.task_id AND result.run_id=offer.run_id AND result.id>offer.id
	AND result.kind IN ('native_input_ack','native_input_rejected','native_input_reconciled')
	AND json_extract(result.detail_json,'$.input_id')=json_extract(offer.detail_json,'$.input_id')
	AND json_extract(result.detail_json,'$.turn_id')=json_extract(offer.detail_json,'$.turn_id')
	AND json_extract(result.detail_json,'$.thread_id')=json_extract(offer.detail_json,'$.thread_id')
	AND json_extract(result.detail_json,'$.authority.epoch') IS json_extract(offer.detail_json,'$.authority.epoch')))`

func dispatchPending(ctx context.Context, tx *sql.Tx, id ports.TaskID) (bool, error) {
	var pending bool
	err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT CASE WHEN kind IN ('worker_dispatch_open','verification_dispatch_open') THEN 1
		WHEN kind='worker_failure_evidence' THEN COALESCE(json_extract(detail_json,'$.execution')='unknown',1)
		ELSE 0 END FROM events WHERE task_id=? AND kind IN ('worker_dispatch_open','worker_dispatch_resolved','worker_failure_evidence',
		'verification_dispatch_open','verification_dispatch_resolved') ORDER BY id DESC LIMIT 1),
		EXISTS(SELECT 1 FROM events e WHERE e.task_id=? AND e.kind='worker_started' AND NOT EXISTS (SELECT 1 FROM events f
		WHERE f.task_id=e.task_id AND f.run_id=e.run_id AND f.kind='worker_finished' AND f.id>e.id)))`, id, id).Scan(&pending)
	return pending, err
}

func reviewBlocker(ctx context.Context, tx *sql.Tx, id ports.TaskID) (ports.ErrorCode, error) {
	var pending, unknown bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM acpx_reviews WHERE task_id=? AND
		(bridge_closed=0 OR (dispatch_json IS NOT NULL AND receipt_json IS NULL) OR json_extract(receipt_json,'$.delivery')='unknown')),
		EXISTS(SELECT 1 FROM acpx_reviews WHERE task_id=? AND ((dispatch_json IS NOT NULL AND receipt_json IS NULL)
		OR json_extract(receipt_json,'$.delivery')='unknown'))`, id, id).Scan(&pending, &unknown)
	if err != nil {
		return "", err
	}
	if unknown {
		return ports.ErrACPXDeliveryUnknown, nil
	}
	if pending {
		return ports.ErrCleanupBlocked, nil
	}
	return "", nil
}

func executionPending(ctx context.Context, tx *sql.Tx, id ports.TaskID) (bool, error) {
	var pending bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events e JOIN tasks t ON t.id=e.task_id AND t.active_run_id=e.run_id
		WHERE t.id=? AND e.kind='run_launch_reserved' AND NOT EXISTS (SELECT 1 FROM events f
		WHERE f.task_id=e.task_id AND f.run_id=e.run_id AND f.id>e.id AND (f.kind IN ('runtime_run_owner','run_launch_reconciled')
			OR f.kind='run_launch_settled' AND json_extract(f.detail_json,'$.State')='not_issued')))`, id).Scan(&pending)
	if err != nil || pending {
		return pending, err
	}
	return dispatchPending(ctx, tx, id)
}

func blockers(ctx context.Context, tx *sql.Tx, id ports.TaskID) (ports.ErrorCode, error) {
	if code, err := reviewBlocker(ctx, tx, id); err != nil || code != "" {
		return code, err
	}
	pending, err := executionPending(ctx, tx, id)
	if err != nil {
		return "", err
	}
	if pending {
		return ports.ErrExecutionUnknown, nil
	}
	err = tx.QueryRowContext(ctx, nativePending, id).Scan(&pending)
	if pending {
		return ports.ErrInputDeliveryUnknown, err
	}
	return "", err
}

func (s *Local) idle(ctx context.Context, tx *sql.Tx, t taskRow) error {
	return s.idleWithRemoval(ctx, tx, t, false)
}

const pendingWorktreeRemoval = `EXISTS(SELECT 1 FROM events e WHERE e.task_id=? AND e.kind='worktree_removal_intent'
		AND NOT EXISTS (SELECT 1 FROM events f WHERE f.task_id=e.task_id AND f.kind='worktree_removed' AND f.id>e.id))`

func (s *Local) idleWithRemoval(ctx context.Context, tx *sql.Tx, t taskRow, removal bool) error {
	switch t.WorktreeState {
	case "archiving", "archived", "restoring":
		return record.Error(ports.ErrCleanupBlocked)
	}
	if !removal {
		var pending bool
		err := tx.QueryRowContext(ctx, "SELECT "+pendingWorktreeRemoval, t.Summary.Task.ID).Scan(&pending)
		if err != nil {
			return err
		}
		if pending {
			return record.Error(ports.ErrCleanupBlocked)
		}
	}
	if t.active != nil {
		r, err := s.run(ctx, tx, t, *t.active)
		if err != nil {
			return err
		}
		if r.State != ports.RunSettled || r.Child != nil {
			return record.Error(ports.ErrBusy)
		}
	}
	code, err := blockers(ctx, tx, t.Summary.Task.ID)
	if err == nil && code != "" {
		return record.Error(code)
	}
	return err
}

func (s *Local) PrepareRun(ctx context.Context, p ports.RunPreparation) (out ports.RunRecord, err error) {
	err = s.withRunPreparation(ctx, p.Task.ID, func(tx *sql.Tx) error {
		out, err = s.prepareRun(ctx, tx, p)
		return err
	})
	if err != nil {
		return ports.RunRecord{}, err
	}
	return
}

func (s *Local) withRunPreparation(ctx context.Context, id ports.TaskID, action func(*sql.Tx) error) error {
	maintenance, e := lock(ctx, s.path+".maintenance.lock", false, true)
	if e != nil {
		return e
	}
	defer maintenance.Release()
	w, e := s.worktreeLock(ctx, id)
	if e != nil {
		return e
	}
	defer w.Release()
	return s.write(ctx, action)
}

func (s *Local) prepareRun(ctx context.Context, tx *sql.Tx, p ports.RunPreparation) (ports.RunRecord, error) {
	return s.prepareRunWithHandoff(ctx, tx, p, false)
}

func (s *Local) prepareRunWithHandoff(ctx context.Context, tx *sql.Tx, p ports.RunPreparation, continuingHandoff bool) (ports.RunRecord, error) {
	var out ports.RunRecord
	if p.RunID == "" || p.ExpectedRowRevision < 1 {
		return out, record.Error(ports.ErrUsage)
	}
	t, err := s.task(ctx, tx, p.Task.ID)
	if err != nil {
		return out, err
	}
	if !taskBindingMatches(t.Summary.Task, p.Task) || (p.Frozen.Digest != "" && t.Spec.Digest != p.Frozen.Digest) {
		return out, record.Error(ports.ErrBindingChanged)
	}
	request, err := requestBinding(p.Task.ID, p.Request)
	if err != nil {
		return out, err
	}
	if request != nil {
		if (p.Kind == ports.RunInitial) != (request.Operation == ports.OpSubmit) {
			return out, record.Error(ports.ErrBindingChanged)
		}
		old, e := preparedRequest(ctx, tx, p.Task.ID, request)
		if e == nil {
			if continuingHandoff || old != p.RunID {
				return out, record.Error(ports.ErrRequestConflict)
			}
			existing, err := s.run(ctx, tx, t, old)
			if err == nil && (existing.Kind != p.Kind || existing.Preparation != nil &&
				(existing.Preparation.ChecksOnly != p.ChecksOnly || existing.Preparation.VerificationOnly != p.VerificationOnly)) {
				err = record.Error(ports.ErrRequestConflict)
			}
			return existing, err
		}
		if !errors.Is(e, sql.ErrNoRows) {
			return out, e
		}
	}
	if p.Quota != nil {
		if err := s.requireQuotaResume(ctx, tx, t, p); err != nil {
			return out, err
		}
	}
	if t.active != nil && *t.active == p.RunID {
		existing, e := s.run(ctx, tx, t, p.RunID)
		if e != nil {
			return out, e
		}
		if existing.Kind != p.Kind || request != nil {
			return out, record.Error(ports.ErrRequestConflict)
		}
		return existing, nil
	}
	bindRequest := func() error {
		if request == nil {
			return nil
		}
		_, e := s.event(ctx, tx, p.Task.ID, &p.RunID, "run_request_prepared", request)
		return e
	}
	if t.Revision != p.ExpectedRowRevision {
		return out, record.Error(ports.ErrBusy)
	}
	if t.Summary.ForegroundClosure != nil {
		return out, record.Error(ports.ErrNotResumable)
	}
	if !continuingHandoff && !(p.ForceHostCheckResume && p.Kind == ports.RunResume && p.Task.Kind == ports.StandaloneTask && p.Task.Node == nil) &&
		t.Summary.Blocker != nil && *t.Summary.Blocker == ports.ErrHostCheckHandoffPending {
		return out, record.Error(ports.ErrHostCheckHandoffPending)
	}
	if err = admission(ctx, tx); err != nil {
		return out, err
	}
	if err = s.idle(ctx, tx, t); err != nil {
		return out, err
	}
	if p.Kind != ports.RunInitial || t.active == nil {
		if err := s.requireFollowupReady(ctx, tx, t, p.RunID, p.FollowupVersion); err != nil {
			return out, err
		}
	}
	if p.Kind != ports.RunHostGit && publicationSendPending(t) {
		return out, record.Error(ports.ErrBusy)
	}
	var workerRecovery *ports.VerificationRecheckEvidence
	switch p.Kind {
	case ports.RunInitial:
		admissionHold := t.active == nil && t.Summary.State == "blocked" && t.Summary.Blocker != nil &&
			*t.Summary.Blocker == ports.ErrForbidden
		if t.active != nil || t.Stop || t.Summary.State != "queued" && !admissionHold {
			return out, record.Error(ports.ErrNotResumable)
		}
	case ports.RunResume:
		if !t.present || t.HostGit != nil && t.HostGit.State == ports.EffectApplied ||
			(t.Summary.State != "stopped" && t.Summary.State != "blocked" && t.Summary.State != "waiting_input") {
			return out, record.Error(ports.ErrNotResumable)
		}
	case ports.RunRecheck:
		if !t.present {
			return out, record.Error(ports.ErrNotResumable)
		}
		if t.Spec.Contract.CommitOnCompletion && (t.HostGit == nil || t.HostGit.State != ports.EffectApplied) {
			workerRecovery, err = blockedWorkerRecovery(ctx, tx, t)
			if err != nil {
				return out, err
			}
			d, err := pendingVerificationEnvironment(ctx, tx, t)
			if err != nil {
				return out, err
			}
			if d == nil && workerRecovery == nil || (p.ChecksOnly && t.Reviewer != nil) {
				return out, record.Error(ports.ErrNotResumable)
			}
		}
	case ports.RunHostGit:
		h, e := receiptFromProduct(t.Product)
		if e != nil {
			return out, e
		}
		if !t.present || (h.State != "pending" && h.State != "blocked") {
			return out, record.Error(ports.ErrNotResumable)
		}
		if s.inspector == nil {
			return out, record.Error(ports.ErrUnsupportedCapability)
		}
		identity, e := s.inspector.Identify(ctx, os.Getpid())
		if e != nil {
			return out, e
		}
		if identity.Birth == "" || identity.PID != os.Getpid() {
			return out, record.Error(ports.ErrInvalidEvidence)
		}
		now := record.Now()
		if e = affectedRow(tx, ctx, ports.ErrRequestConflict, `INSERT INTO runs(id,task_id,kind,phase,pid,pid_identity,outcome,error_code,created_at,settled_at)
			VALUES(?,?,?,'settled',?,?,'blocked',?,?,?) ON CONFLICT(id) DO NOTHING`, p.RunID, p.Task.ID, p.Kind, identity.PID, identity.Birth, ports.ErrHostFinalizationPending, now, now); e != nil {
			return out, e
		}
		if e = s.recordRunEnvironmentSnapshot(ctx, tx, p, t.Spec); e != nil {
			return out, e
		}
		legacySend := !h.PushProtocol && h.Commit != "" && (h.State == "pending" ||
			h.Reason != nil && *h.Reason == ports.ErrHostPushFailed)
		if t.Spec.PushEnabled() && legacySend && h.LegacyPushRun == "" {
			h.LegacyPushRun = h.Run
		}
		if !legacySend {
			h.LegacyPushRun = ""
			h.PushProtocol = t.Spec.PushEnabled()
		}
		h.Run, h.State, h.Reason, h.Landing, h.Conflict = p.RunID, "pending", nil, nil, nil
		product, e := productWithReceipt(*t.Product, h)
		if e != nil {
			return out, e
		}
		if e = affectedRow(tx, ctx, ports.ErrBusy, `UPDATE tasks SET active_run_id=?,stage_json=NULL,stop_requested=0,status='blocked',reason=?,product_json=?,
			revision=revision+1,updated_at=? WHERE id=? AND revision=?`, p.RunID, ports.ErrHostFinalizationPending, string(product.Document), now, p.Task.ID, t.Revision); e != nil {
			return out, e
		}
		if _, e = s.event(ctx, tx, p.Task.ID, &p.RunID, "host_git_finalization", h); e != nil {
			return out, e
		}
		if e = bindRequest(); e != nil {
			return out, e
		}
		t.active, t.stage, t.Stop = &p.RunID, nil, false
		if e = s.markBoardPhase(ctx, tx, p.Task.ID); e != nil {
			return out, e
		}
		return s.run(ctx, tx, t, p.RunID)
	default:
		return out, record.Error(ports.ErrUsage)
	}
	now := record.Now()
	if err = affectedRow(tx, ctx, ports.ErrRequestConflict, `INSERT INTO runs(id,task_id,kind,phase,created_at)
		VALUES(?,?,?,'launching',?) ON CONFLICT(id) DO NOTHING`, p.RunID, p.Task.ID, p.Kind, now); err != nil {
		return out, err
	}
	if err = s.recordRunEnvironmentSnapshot(ctx, tx, p, t.Spec); err != nil {
		return out, err
	}
	if err = affectedRow(tx, ctx, ports.ErrBusy, `UPDATE tasks SET active_run_id=?,stage_json=NULL,stop_requested=0,status='queued',reason=NULL,
		revision=revision+1,updated_at=? WHERE id=? AND revision=?`, p.RunID, now, p.Task.ID, t.Revision); err != nil {
		return out, err
	}
	if workerRecovery != nil {
		if _, err := s.event(ctx, tx, p.Task.ID, &p.RunID, "worker_blocked_recheck_prepared", workerRecovery); err != nil {
			return out, err
		}
	}
	facts := runLifecycleFacts(ctx, p)
	head, err := s.preparationHead(ctx, tx, p.Task.ID)
	if err != nil {
		return out, err
	}
	if head != nil {
		if head.Head.Contract != t.Spec.Digest || head.Open != 0 || head.Uncertain != 0 ||
			head.Head.Location.Key.Parent != "" && (p.Task.Generation == nil || *p.Task.Generation != head.Head.Location.Key.Generation) {
			return out, record.Error(ports.ErrBindingChanged)
		}
		facts["budget_admission"] = ports.BudgetAdmission{BudgetSnapshot: *head}
	}
	var continuation *ports.ReviewContinuation
	if head == nil {
		if retry, err := reviewRetry(ctx, tx, t, p); err != nil {
			return out, err
		} else if retry != nil {
			facts["review_retry"] = retry
		}
		continuation, err = reviewContinuation(ctx, tx, p, t.Reviewer)
	}
	if err != nil {
		return out, err
	}
	if continuation != nil {
		facts["review_continuation"] = continuation
	}
	if t.active != nil && t.Summary.State == "blocked" && t.Summary.Blocker != nil && *t.Summary.Blocker == "REVIEW_CHANGES_REQUESTED" {
		var state string
		var answer sql.NullString
		e := tx.QueryRowContext(ctx, `SELECT q.state, q.answer FROM events e
			JOIN questions q ON q.id=json_extract(e.detail_json,'$.request_id') AND q.task_id=e.task_id
			WHERE e.task_id=? AND e.run_id=? AND e.kind='question_opened' AND q.kind=?
			ORDER BY e.id DESC LIMIT 1`, p.Task.ID, *t.active, ports.ReviewBudgetQuestion).Scan(&state, &answer)
		if e != nil && !errors.Is(e, sql.ErrNoRows) {
			return out, e
		}
		if e == nil {
			if p.Kind == ports.RunResume && state == "open" {
				return out, record.Error(ports.ErrNotResumable)
			}
			if head == nil && p.Kind == ports.RunResume && state == "answered" && answer.Valid {
				if t.Product != nil && t.Product.Run.RunID == *t.active {
					if continuation != nil && (continuation.RunID != *t.active || continuation.ProductID != t.Product.ID) {
						return out, record.Error(ports.ErrInvalidEvidence)
					}
				} else {
					// A resume already out of budget stopped before dispatch. Its
					// question must be bound to the same retained review series.
					prior, err := s.run(ctx, tx, t, *t.active)
					if err != nil {
						return out, err
					}
					if continuation == nil || prior.Preparation == nil || prior.Preparation.ReviewContinuation == nil ||
						!sameReviewSeries(*prior.Preparation.ReviewContinuation, *continuation) {
						return out, record.Error(ports.ErrInvalidEvidence)
					}
				}
				n, err := task.ReviewBudget(answer.String)
				if err != nil {
					return out, err
				}
				facts["review_budget"] = n
			}
			if _, err = tx.ExecContext(ctx, "UPDATE questions SET state='superseded' WHERE task_id=? AND kind=? AND state='open'", p.Task.ID, ports.ReviewBudgetQuestion); err != nil {
				return out, err
			}
		}
	}
	if _, err = s.event(ctx, tx, p.Task.ID, &p.RunID, "run_prepared", facts); err != nil {
		return out, err
	}
	if f := p.Quota; f != nil {
		if _, err = s.event(ctx, tx, p.Task.ID, &p.RunID, quotaPreparedEvent, quotaPreparation{Run: f.Run, Evidence: f.Evidence, Spec: t.Spec.Digest}); err != nil {
			return out, err
		}
	}
	if err = bindRequest(); err != nil {
		return out, err
	}
	t.active, t.stage, t.Stop = &p.RunID, nil, false
	if e := s.markBoardPhase(ctx, tx, p.Task.ID); e != nil {
		return out, e
	}
	return s.run(ctx, tx, t, p.RunID)
}
