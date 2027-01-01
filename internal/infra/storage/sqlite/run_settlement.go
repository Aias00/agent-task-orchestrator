package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func (s *Local) settleRun(ctx context.Context, tx *sql.Tx, o ports.RunOutcome, recheck func(context.Context) error) (ports.RunRecord, error) {
	t, r, e := s.owned(ctx, tx, o.Run, false)
	if e != nil {
		return r, e
	}
	if t.Revision != o.ExpectedRevision || r.Child != nil {
		return r, record.Error(ports.ErrBusy)
	}
	if o.State == "" || (len(o.Stage) != 0 && !json.Valid(o.Stage)) {
		return r, record.Error(ports.ErrUsage)
	}
	if o.Product != nil && (!json.Valid(o.Product.Document) || (o.Product.Run.RunID != "" && o.Product.Run.RunID != o.Run.RunID) || o.Product.Base != t.Spec.Base) {
		return r, record.Error(ports.ErrInvalidEvidence)
	}
	verifiedCoverage := o.State == "completed"
	if o.State == "completed" {
		if o.Product == nil || (recheck == nil && (t.Spec.Contract.CommitOnCompletion || r.Kind == ports.RunRecheck && r.Preparation != nil)) {
			return r, record.Error(ports.ErrInvalidEvidence)
		}
		if e = s.requireCompletionChecks(ctx, tx, t, o.Run, o.Product, r.Preparation != nil); e != nil {
			return r, e
		}
		if block, e := blockers(ctx, tx, o.Run.Task.ID); e != nil {
			return r, e
		} else if block != "" {
			return r, record.Error(block)
		}
		if recheck == nil && t.Reviewer != nil && len(t.Reviewer.Members) == 0 {
			var approved bool
			if e = tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT run_id=? AND product_id=? AND reviewer_sha256=? AND verdict='approve'
				FROM reviews WHERE task_id=? ORDER BY id DESC LIMIT 1),0)`, o.Run.RunID, o.Product.ID, t.Reviewer.Digest, o.Run.Task.ID).Scan(&approved); e != nil {
				return r, e
			}
			if !approved {
				return r, record.Error(ports.ErrInvalidEvidence)
			}
		}
		if recheck == nil && t.Reviewer != nil && len(t.Reviewer.Members) > 0 {
			if e = s.requirePanelApproval(ctx, tx, t, o.Product, o.Run.RunID, false); e != nil {
				return r, e
			}
		}
		rows, err := inputs(ctx, tx, o.Run.Task.ID)
		if err != nil {
			return r, err
		}
		covered := ports.Revision(0)
		if o.Product.InputRevision != nil {
			covered = *o.Product.InputRevision
		}
		if len(rows) > 0 || o.ExpectedInputs.Digest != "" {
			saved, e := s.snapshot(ctx, tx, o.Run, rows, false)
			if e != nil {
				return r, e
			}
			if o.ExpectedInputs.Revision != saved.Revision || o.ExpectedInputs.Digest != saved.Digest ||
				covered != saved.Revision || o.Product.InputSHA256 == nil || *o.Product.InputSHA256 != saved.Digest {
				return r, record.Error(ports.ErrInvalidEvidence)
			}
		}
		if ports.Revision(len(rows)) > covered {
			if recheck != nil {
				return r, record.Error(ports.ErrInputPending)
			}
			reason := ports.ErrInputPending
			o.State, o.Reason, o.Notify = "blocked", &reason, nil
			o.Stage = record.Document(`{"stage_id":"input_pending","steps":[]}`)
			if _, e = s.event(ctx, tx, o.Run.Task.ID, &o.Run.RunID, "task_input_continuation_required", map[string]any{"revision": len(rows), "covered_revision": covered}); e != nil {
				return r, e
			}
		}
	}
	if recheck != nil {
		if e = s.recheckEvidence(ctx, tx, t, r, &o); e != nil {
			return r, e
		}
		if e = recheck(ctx); e != nil {
			return r, e
		}
	} else if r.Kind == ports.RunRecheck && t.HostGit != nil && t.HostGit.State == ports.EffectApplied {
		// Failure cannot replace the previously published product or receipt.
		o.Product = t.Product
	}
	if o.Reason != nil && *o.Reason == ports.ErrHostFinalizationPending {
		if o.State != "blocked" || o.Product == nil || o.Notify != nil ||
			t.HostGit != nil && t.HostGit.State == ports.EffectApplied {
			return r, record.Error(ports.ErrInvalidEvidence)
		}
		if r.Kind == ports.RunRecheck {
			bound, err := boundVerificationRecheck(ctx, tx, o.Run, o.Product.ID)
			if err != nil {
				return r, err
			}
			if !bound {
				return r, record.Error(ports.ErrInvalidEvidence)
			}
		}
		cfg, e := s.publicationEvidence(ctx, tx, t, *o.Product, o.Run.RunID)
		if e != nil {
			return r, e
		}
		rows, e := inputs(ctx, tx, o.Run.Task.ID)
		if e != nil {
			return r, e
		}
		snapshot, e := s.snapshot(ctx, tx, o.Run, rows, false)
		if e != nil {
			return r, e
		}
		if snapshot.Digest != o.ExpectedInputs.Digest || snapshot.Revision != o.ExpectedInputs.Revision {
			return r, record.Error(ports.ErrBindingChanged)
		}
		if snapshot.Revision != ports.Revision(len(rows)) {
			reason := ports.ErrInputPending
			o.Reason = &reason
			o.Stage = record.Document(`{"stage_id":"input_pending","steps":[]}`)
			if _, e = s.event(ctx, tx, o.Run.Task.ID, &o.Run.RunID, "task_input_continuation_required", map[string]any{"revision": len(rows), "covered_revision": snapshot.Revision}); e != nil {
				return r, e
			}
		} else {
			if snapshot.Revision > 0 && (o.Product.InputRevision == nil || *o.Product.InputRevision != snapshot.Revision ||
				o.Product.InputSHA256 == nil || *o.Product.InputSHA256 != snapshot.Digest) {
				return r, record.Error(ports.ErrInvalidEvidence)
			}
			h := hostReceipt{State: "pending", Run: o.Run.RunID, Verified: o.Run.RunID, Spec: t.Spec.Digest, Branch: ports.BranchName(o.Product.Branch), Base: t.Spec.Base, Product: o.Product.ID, Reviewer: cfg}
			p, e := productWithReceipt(*o.Product, h)
			if e != nil {
				return r, e
			}
			o.Product = &p
			if _, e = s.event(ctx, tx, o.Run.Task.ID, &o.Run.RunID, "host_git_finalization", h); e != nil {
				return r, e
			}
		}
	}
	if o.State == "blocked" && o.Reason != nil && *o.Reason == "REVIEW_CHANGES_REQUESTED" && o.ReviewQuestion != "" {
		id, err := record.ID("request")
		if err != nil {
			return r, err
		}
		q := ports.Question{ID: ports.RequestID(id), TaskID: o.Run.Task.ID, RunID: &o.Run.RunID, Kind: ports.ReviewBudgetQuestion, Text: o.ReviewQuestion, Reason: string(*o.Reason)}
		if err := s.insertQuestion(ctx, tx, t, q, record.Now()); err != nil {
			return r, err
		}
	}
	var product any
	if o.Product != nil {
		product = string(o.Product.Document)
	}
	var stage record.Object
	if json.Unmarshal(o.Stage, &stage) == nil && stage != nil {
		if e = stage.Set("run_id", o.Run.RunID); e != nil {
			return r, e
		}
		o.Stage, e = json.Marshal(stage)
		if e != nil {
			return r, e
		}
	}
	now := record.Now()
	if e = affectedRow(tx, ctx, ports.ErrBusy, `UPDATE tasks SET status=?,reason=?,next_step=?,stage_json=?,product_json=?,revision=revision+1,updated_at=?
		WHERE id=? AND active_run_id=? AND revision=? AND stop_requested=0`, o.State, o.Reason, o.NextStep, record.Value(o.Stage), product, now, o.Run.Task.ID, o.Run.RunID, t.Revision); e != nil {
		return r, e
	}
	if e = affectedRow(tx, ctx, ports.ErrBusy, `UPDATE runs SET phase='settled',outcome=?,error_code=?,settled_at=? WHERE id=? AND phase='running'`, o.State, o.Reason, now, o.Run.RunID); e != nil {
		return r, e
	}
	if r.Preparation != nil && r.Preparation.Admission != nil && o.Reason != nil && o.State != "completed" {
		if e = s.settleInterruptedReview(ctx, tx, r.Binding, *o.Reason); e != nil {
			return r, e
		}
	}
	if _, e = s.event(ctx, tx, o.Run.Task.ID, &o.Run.RunID, "run_settled", map[string]any{"outcome": o.State}); e != nil {
		return r, e
	}
	if o.State == "completed" && standaloneFollowThrough(t) {
		if e = s.resolveNoticeFollowThrough(ctx, tx, o.Run.Task.ID); e != nil {
			return r, e
		}
	}
	if o.FinalSummary != "" && t.Origin.Kind == contract.FeishuTaskOrigin && o.Product != nil &&
		o.Product.Run.RunID == o.Run.RunID && (o.State == "completed" || (o.Reason != nil && *o.Reason == ports.ErrHostFinalizationPending)) {
		if len(o.FinalSummary) > 4096 {
			return r, record.Error(ports.ErrInvalidEvidence)
		}
		_, e = s.event(ctx, tx, o.Run.Task.ID, &o.Run.RunID, "feishu_final_result", map[string]any{
			"product_id": o.Product.ID, "summary": o.FinalSummary,
		})
		if e != nil {
			return r, e
		}
	}
	if p := o.Product; verifiedCoverage && p != nil && p.Run.RunID == o.Run.RunID &&
		p.InputRevision != nil && *p.InputRevision > 0 {
		if _, e = s.event(ctx, tx, o.Run.Task.ID, &o.Run.RunID, "task_input_covered", map[string]any{
			"version": 1, "revision": *p.InputRevision, "product_id": p.ID, "generation": o.Run.Task.Generation,
		}); e != nil {
			return r, e
		}
	}
	if o.Incident != nil {
		if _, e = s.event(ctx, tx, o.Run.Task.ID, &o.Run.RunID, "runtime_incident", o.Incident); e != nil {
			return r, e
		}
	}
	if o.Notify != nil {
		if o.Notify.TaskID != o.Run.Task.ID {
			return r, record.Error(ports.ErrBindingChanged)
		}
		notice := *o.Notify
		if notice.Kind == ports.NoticeFailure && o.Reason != nil {
			switch *o.Reason {
			case ports.ErrHostCheckHandoffPending, "CHECKS_FAILED", ports.ErrVerificationEnvironment:
				noticeTask := t
				noticeTask.Summary.State, noticeTask.Summary.Blocker, noticeTask.Summary.Updated = o.State, o.Reason, record.Time(now)
				h, err := s.hostCheckLedger(ctx, tx, noticeTask, 0)
				if err != nil {
					return r, err
				}
				if g := task.HostCheckTaskGuidance(h.HostCheckHandoff, noticeTask.TaskRecord, &o.Run.RunID); g != nil && g.Phase != "" {
					notice.Body = "ATO 任务 " + string(o.Run.Task.ID) + "。" + g.Description()
				}
			}
		}
		if notice.Kind == ports.NoticeCompletion && o.State == "completed" {
			e = s.enqueueCompletionOutcome(ctx, tx, o.Run.Task.ID, &notice)
		} else {
			e = insertNotice(ctx, tx, notice)
		}
		if e != nil {
			return r, e
		}
	}
	if e := s.markBoardPhase(ctx, tx, o.Run.Task.ID); e != nil {
		return r, e
	}
	t.stage = nil
	if len(o.Stage) > 0 {
		doc := string(o.Stage)
		t.stage = &doc
	}
	return s.run(ctx, tx, t, o.Run.RunID)
}

func (s *Local) SettleRun(ctx context.Context, o ports.RunOutcome) (out ports.RunRecord, err error) {
	err = s.write(ctx, func(tx *sql.Tx) error { out, err = s.settleRun(ctx, tx, o, nil); return err })
	if err != nil {
		return ports.RunRecord{}, err
	}
	return
}

// RequireLandingChecks uses the same bound check batch as verified completion.
// The task can be stopped after its run settled with a review blocker.
func (s *Local) RequireLandingChecks(ctx context.Context, expected ports.TaskRecord) error {
	return s.read(ctx, func(tx *sql.Tx) error {
		t, err := s.task(ctx, tx, expected.Summary.Task.ID)
		if err != nil {
			return err
		}
		if t.Revision != expected.Revision || t.Product == nil || expected.Product == nil ||
			t.Product.ID != expected.Product.ID || t.Product.Run.RunID != expected.Product.Run.RunID {
			return record.Error(ports.ErrBindingChanged)
		}
		if err := s.idle(ctx, tx, t); err != nil {
			return err
		}
		// A later run can stop without checking a new product. Use the latest
		// host check batch, even when the product survived that later run.
		var verified bool
		if err := tx.QueryRowContext(ctx, `SELECT coalesce((SELECT kind='checks_finished' AND run_id=?
			FROM events WHERE task_id=? AND (kind='checks_finished' OR
			(kind='verification_dispatch_open' AND json_extract(detail_json,'$.source')='checks'))
			ORDER BY id DESC LIMIT 1),0)`, t.Product.Run.RunID, t.Summary.Task.ID).Scan(&verified); err != nil {
			return err
		}
		if !verified {
			return record.Error(ports.ErrChecksRequired)
		}
		return s.requireCompletionChecks(ctx, tx, t, t.Product.Run, t.Product, true)
	})
}

// WorkerNextStep reads the worker guidance written by settlement for this run.
func (s *Local) WorkerNextStep(ctx context.Context, task ports.TaskID, run ports.RunID) (next string, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT coalesce((SELECT t.next_step FROM tasks t
			JOIN runs r ON r.task_id=t.id AND r.id=t.active_run_id
			WHERE t.id=? AND r.id=? AND t.status='blocked' AND t.reason='WORKER_BLOCKED'
			AND r.phase='settled' AND r.outcome=t.status AND r.error_code=t.reason
			AND length(t.next_step)<=2000),'')`, task, run).Scan(&next)
	})
	return
}
