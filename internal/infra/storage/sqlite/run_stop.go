package sqlite

import (
	"context"
	"database/sql"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func (s *Local) RequestStop(ctx context.Context, req ports.StopRequest) (out ports.ControlReceipt, err error) {
	err = s.write(ctx, func(tx *sql.Tx) error {
		t, e := s.task(ctx, tx, req.TaskID)
		if e != nil {
			return e
		}
		if err := requireCurrentTask(ctx, tx, req.TaskID); err != nil {
			return err
		}
		if (req.RequireExpectedRun || req.ExpectedRun != nil) && !record.Equal(req.ExpectedRun, t.active) {
			return record.Error(ports.ErrBindingChanged)
		}
		if publicationSendPending(t) {
			return record.Error(ports.ErrBusy)
		}
		if !t.Stop && t.Summary.State != "completed" {
			if _, e = tx.ExecContext(ctx, "UPDATE questions SET state='superseded' WHERE task_id=? AND kind=? AND state='open'", req.TaskID, ports.ReviewBudgetQuestion); e != nil {
				return e
			}
			if e = affectedRow(tx, ctx, ports.ErrBusy, "UPDATE tasks SET stop_requested=1,revision=revision+1,updated_at=? WHERE id=? AND revision=?", record.Now(), req.TaskID, t.Revision); e != nil {
				return e
			}
			if _, e = s.event(ctx, tx, req.TaskID, t.active, "stop_requested", map[string]any{"reason": req.Reason}); e != nil {
				return e
			}
		}
		out = ports.ControlReceipt{Task: t.Summary.Task, RunID: t.active, State: ports.EffectApplied}
		if !t.Stop && t.Summary.State != "completed" {
			return s.markBoardPhase(ctx, tx, req.TaskID)
		}
		return nil
	})
	return
}

func (s *Local) SettleStop(ctx context.Context, req ports.StopRequest, process ports.ProcessDisposition) error {
	return s.settleStop(ctx, req, process, nil, ports.ProcessUnknown)
}

// The launch and dispatch barriers depend only on the active run and append-only
// execution events. Use the task index to detect new evidence in the same read
// transaction. Mutable review state is checked independently on every read.
const stopRecoveryTip = `SELECT coalesce(max(id),0) FROM events WHERE task_id=?`

type stopRecoveryKey struct {
	run ports.RunID
	tip ports.EventID
}

func (s *Local) rememberStopWait(id ports.TaskID, key stopRecoveryKey) {
	s.stopWaitMu.Lock()
	defer s.stopWaitMu.Unlock()
	if s.stopWait == nil {
		s.stopWait = make(map[ports.TaskID]stopRecoveryKey)
	}
	if _, exists := s.stopWait[id]; !exists && len(s.stopWait) >= 256 {
		for old := range s.stopWait {
			delete(s.stopWait, old)
			break
		}
	}
	s.stopWait[id] = key
}

// ReadStopRecoveryTarget reads the task, active run and pending execution
// blocker from one snapshot, without building a status view from event pages.
func (s *Local) ReadStopRecoveryTarget(ctx context.Context, id ports.TaskID) (task ports.TaskRecord, active *ports.RunRecord, pending bool, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		t, err := s.task(ctx, tx, id)
		if err != nil {
			return err
		}
		task = t.TaskRecord
		if t.active == nil {
			return nil
		}
		run, err := scanRun(tx.QueryRowContext(ctx, "SELECT "+runColumns+" FROM runs WHERE id=? AND task_id=?", *t.active, id), t)
		if err != nil {
			return err
		}
		active = &run
		if !run.Stop || run.State != ports.RunSettled || run.Child != nil ||
			t.Summary.State != "blocked" || t.Summary.Blocker == nil || *t.Summary.Blocker != ports.ErrExecutionUnknown {
			return nil
		}
		// Verification exit can commit its resolution before STOP updates
		// the task. Use the same barriers as settlement and RuntimeIdle.
		if code, err := reviewBlocker(ctx, tx, id); err != nil || code != "" {
			return err
		}
		var tip ports.EventID
		if err := tx.QueryRowContext(ctx, stopRecoveryTip, id).Scan(&tip); err != nil {
			return err
		}
		key := stopRecoveryKey{run.Binding.RunID, tip}
		s.stopWaitMu.Lock()
		previous, found := s.stopWait[id]
		s.stopWaitMu.Unlock()
		if found && previous == key {
			pending = true
			return nil
		}
		pending, err = executionPending(ctx, tx, id)
		if err == nil && pending {
			s.rememberStopWait(id, key)
		}
		return err
	})
	return
}

func (s *Local) settleStop(ctx context.Context, req ports.StopRequest, process ports.ProcessDisposition, child *ports.ProcessIdentity, observed ports.ProcessDisposition) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		t, e := s.task(ctx, tx, req.TaskID)
		if e != nil {
			return e
		}
		if !record.Equal(t.active, req.ExpectedRun) || !t.Stop {
			return record.Error(ports.ErrBindingChanged)
		}
		if t.Summary.State == "completed" || (t.Summary.Blocker != nil && *t.Summary.Blocker == "MUTATION_VIOLATION") {
			return nil
		}
		code, e := blockers(ctx, tx, req.TaskID)
		if e != nil {
			return e
		}
		clean := process == ports.ProcessAbsent || process == ports.ProcessExited || process == ports.ProcessOther
		if !clean && code == "" {
			code = ports.ErrCleanupBlocked
		}
		state := ports.TaskState("blocked")
		if code == "" {
			state, code = "stopped", ports.ErrStopped
		}
		now := record.Now()
		var runChanges int64
		if t.active != nil && (clean || child != nil) {
			r, e := s.run(ctx, tx, t, *t.active)
			if e != nil {
				return e
			}
			// The executor can record cleanup while STOP is inspecting.
			matchingChild := child != nil && r.Child != nil && *child == *r.Child
			childClean := observed == ports.ProcessAbsent || observed == ports.ProcessExited || observed == ports.ProcessOther
			unknownLaunch := clean && r.Executor == nil && (r.State == ports.RunLaunching && r.Preparation == nil ||
				r.Launch != nil && !r.Launch.Claimed && r.Launch.Receipt.State != ports.EffectNotIssued)
			if unknownLaunch {
				state, code = "blocked", ports.ErrExecutionUnknown
			}
			var result sql.Result
			// A host-check child can be recorded after the run has settled.
			switch {
			case r.State == ports.RunSettled && matchingChild && childClean:
				result, e = tx.ExecContext(ctx, `UPDATE runs SET child_pid=NULL,child_pid_identity=NULL
					WHERE id=? AND phase='settled' AND child_pid=? AND child_pid_identity=?`, r.Binding.RunID, child.PID, child.Birth)
			case clean && !unknownLaunch && r.State != ports.RunSettled:
				result, e = tx.ExecContext(ctx, `UPDATE runs SET phase='settled',outcome=?,error_code=?,settled_at=?,child_pid=NULL,child_pid_identity=NULL
					WHERE id=? AND phase<>'settled'`, state, code, now, r.Binding.RunID)
			}
			if e != nil {
				return e
			}
			if result != nil {
				if runChanges, e = result.RowsAffected(); e != nil {
					return e
				}
			}
			if matchingChild {
				changed := runChanges > 0 || t.Summary.State != state || !record.Equal(t.Summary.Blocker, &code)
				if e = s.observeStopChild(ctx, tx, r, *child, observed, changed); e != nil {
					return e
				}
			}
			if state == "stopped" && r.Preparation != nil && r.Preparation.Admission != nil {
				if e = s.settleInterruptedReview(ctx, tx, r.Binding, ports.ErrStopped); e != nil {
					return e
				}
			}
		}
		if runChanges == 0 && t.Summary.State == state && record.Equal(t.Summary.Blocker, &code) {
			return nil
		}
		if e = affectedRow(tx, ctx, ports.ErrBusy, "UPDATE tasks SET status=?,reason=?,revision=revision+1,updated_at=? WHERE id=? AND revision=?",
			state, code, now, req.TaskID, t.Revision); e != nil {
			return e
		}
		if _, e = s.event(ctx, tx, req.TaskID, t.active, "stop_observed", map[string]any{"state": state}); e != nil {
			return e
		}
		if e := s.markBoardPhase(ctx, tx, req.TaskID); e != nil {
			return e
		}
		return enqueueConfirmedStop(ctx, tx, t, string(state))
	})
}

func (s *Local) observeStopChild(ctx context.Context, tx *sql.Tx, r ports.RunRecord, child ports.ProcessIdentity, observed ports.ProcessDisposition, changed bool) error {
	if !changed {
		// A new start or a different disposition is fresh cleanup evidence.
		var repeated bool
		err := tx.QueryRowContext(ctx, `SELECT COALESCE((
			SELECT kind=? AND json_extract(detail_json,'$.source')='stop_cleanup' AND json_extract(detail_json,'$.disposition')=?
			FROM events WHERE task_id=? AND run_id=? AND kind IN (?, ?, ?) ORDER BY id DESC LIMIT 1),0)`,
			ports.RunChildCleanupEvent, observed, r.Binding.Task.ID, r.Binding.RunID,
			ports.RunChildStartedEvent, ports.RunChildCleanupEvent, ports.RunChildRecoveryEvent).Scan(&repeated)
		if err != nil || repeated {
			return err
		}
	}
	return s.runProcessObservation(ctx, tx, r, child, ports.RunChildCleanupEvent, observed, "stop_cleanup")
}
