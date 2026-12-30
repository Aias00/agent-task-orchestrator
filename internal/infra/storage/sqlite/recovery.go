package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type recoveryView struct {
	Run    ports.RunID    `json:"run_id"`
	Event  *ports.EventID `json:"worker_event_id"`
	Inputs []string       `json:"input_ids"`
	Token  ports.SHA256   `json:"recovery_token"`
}

func (s *Local) recoverable(ctx context.Context, tx *sql.Tx, task ports.TaskID, run ports.RunID) (out *recoveryView, kind string, offers []liveRow, err error) {
	var event *ports.EventID
	e := tx.QueryRowContext(ctx, `SELECT id,kind FROM events WHERE task_id=? AND run_id=? AND kind IN ('worker_dispatch_open','worker_dispatch_resolved',
		'worker_failure_evidence','verification_dispatch_open','verification_dispatch_resolved') ORDER BY id DESC LIMIT 1`, task, run).Scan(&event, &kind)
	if errors.Is(e, sql.ErrNoRows) {
		e = tx.QueryRowContext(ctx, `SELECT e.id FROM events e WHERE e.task_id=? AND e.run_id=? AND e.kind='worker_started' AND NOT EXISTS(
			SELECT 1 FROM events f WHERE f.task_id=e.task_id AND f.run_id=e.run_id AND f.kind='worker_finished' AND f.id>e.id)
			ORDER BY e.id DESC LIMIT 1`, task, run).Scan(&event)
		if errors.Is(e, sql.ErrNoRows) {
			e = nil
		}
	}
	if e != nil {
		return nil, "", nil, e
	}
	pending, e := dispatchPending(ctx, tx, task)
	if e != nil {
		return nil, "", nil, e
	}
	if !pending {
		event = nil
	}
	if event == nil {
		e = tx.QueryRowContext(ctx, `SELECT reserved.id FROM events reserved JOIN runs r ON r.id=reserved.run_id AND r.task_id=reserved.task_id
			WHERE reserved.task_id=? AND reserved.run_id=? AND reserved.kind='run_launch_reserved' AND r.phase='settled'
			AND NOT EXISTS (SELECT 1 FROM events f WHERE f.task_id=reserved.task_id AND f.run_id=reserved.run_id AND f.id>reserved.id
			AND (f.kind IN ('runtime_run_owner','run_launch_reconciled') OR f.kind='run_launch_settled' AND json_extract(f.detail_json,'$.State')='not_issued'))
			ORDER BY reserved.id DESC LIMIT 1`, task, run).Scan(&event)
		if e == nil {
			kind = "run_launch_reserved"
		} else if !errors.Is(e, sql.ErrNoRows) {
			return nil, "", nil, e
		}
	}
	offers, e = s.pendingLive(ctx, tx, task)
	if e != nil {
		return nil, "", nil, e
	}
	for _, offer := range offers {
		if offer.ref.RunID == nil || *offer.ref.RunID != run {
			return nil, "", nil, record.Error(ports.ErrInputDeliveryUnknown)
		}
	}
	if event == nil && len(offers) == 0 {
		return nil, kind, nil, nil
	}
	if s.codec == nil {
		return nil, "", nil, record.Error(ports.ErrInvalidJSON)
	}
	view := &recoveryView{Run: run, Event: event, Inputs: []string{}}
	ids := make([]ports.EventID, 0, len(offers))
	for _, o := range offers {
		ids = append(ids, o.ref.ID)
		view.Inputs = append(view.Inputs, record.Get[string](o.doc, "input_id"))
	}
	d, e := record.JSON([]any{task, run, event, ids})
	if e != nil {
		return nil, "", nil, e
	}
	body, e := s.codec.CanonicalJSON(record.Document(d))
	if e != nil {
		return nil, "", nil, e
	}
	view.Token = record.Digest(body)
	return view, kind, offers, nil
}

func (s *Local) RecoveryEvidence(ctx context.Context, task ports.TaskID, run ports.RunID) (out ports.JSONDocument, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		var active *ports.RunID
		if err := tx.QueryRowContext(ctx, "SELECT active_run_id FROM tasks WHERE id=?", task).Scan(&active); err != nil {
			return err
		}
		if active == nil || *active != run {
			return record.Error(ports.ErrBindingChanged)
		}
		v, _, _, e := s.recoverable(ctx, tx, task, run)
		if record.Is(e, ports.ErrInputDeliveryUnknown) {
			return nil
		}
		if e != nil || v == nil {
			return e
		}
		d, e := record.JSON(v)
		out = record.Document(d)
		return e
	})
	return
}

func recoveryEvent(ctx context.Context, tx *sql.Tx, r ports.RecoveryResolution) (raw string, err error) {
	err = tx.QueryRowContext(ctx, `SELECT detail_json FROM events WHERE task_id=? AND run_id=? AND kind='runtime_reconciliation'
		AND json_extract(detail_json,'$.recovery_token')=? ORDER BY id LIMIT 1`, r.Run.Task.ID, r.Run.RunID, r.Token).Scan(&raw)
	return
}

func (s *Local) ReadRecoveryReceipt(ctx context.Context, r ports.RecoveryResolution) (out *ports.ControlReceipt, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		raw, err := recoveryEvent(ctx, tx, r)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		d, err := record.Decode[record.Object](raw)
		if err != nil {
			return err
		}
		if record.Get[ports.TaskID](d, "task_id") == r.Run.Task.ID && record.Get[ports.RunID](d, "run_id") == r.Run.RunID &&
			record.Get[ports.PrincipalID](d, "actor") == r.Actor && record.Get[ports.SHA256](d, "evidence_sha256") == r.Evidence &&
			record.Get[string](d, "state") == "operator_reconciled" {
			out = &ports.ControlReceipt{Task: r.Run.Task, RunID: &r.Run.RunID, State: ports.EffectApplied, Detail: record.Document(raw)}
		}
		return nil
	})
	return
}

func (s *Local) RecordRecovery(ctx context.Context, r ports.RecoveryResolution) (out ports.ControlReceipt, err error) {
	if r.Token == "" || r.Evidence == "" || r.Actor == "" {
		return out, record.Error(ports.ErrUsage)
	}
	l, e := s.worktreeLock(ctx, r.Run.Task.ID)
	if e != nil {
		return out, e
	}
	defer l.Release()
	err = s.write(ctx, func(tx *sql.Tx) error {
		t, e := s.task(ctx, tx, r.Run.Task.ID)
		if e != nil {
			return e
		}
		if !taskBindingMatches(t.Summary.Task, r.Run.Task) {
			return record.Error(ports.ErrBindingChanged)
		}
		if r.Run.Task.Node == nil {
			_, e := os.Stat(filepath.Join(filepath.Dir(s.path), "cluster-node", "node-journal.db"))
			if e == nil {
				return record.Error(ports.ErrClusterTaskConfigRequired)
			}
			if !errors.Is(e, os.ErrNotExist) {
				return e
			}
		}
		out = ports.ControlReceipt{Task: t.Summary.Task, RunID: &r.Run.RunID, State: ports.EffectApplied}
		old, e := recoveryEvent(ctx, tx, r)
		if e == nil {
			d, e := record.Decode[record.Object](old)
			if e != nil {
				return e
			}
			if record.Get[ports.SHA256](d, "evidence_sha256") != r.Evidence {
				return record.Error(ports.ErrRequestConflict)
			}
			out.Detail = record.Document(old)
			return nil
		}
		if !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		if t.active == nil || *t.active != r.Run.RunID {
			return record.Error(ports.ErrStaleRequest)
		}
		stored, e := s.run(ctx, tx, t, r.Run.RunID)
		if e != nil {
			return e
		}
		if stored.State != ports.RunSettled || (t.Summary.State != "blocked" && t.Summary.State != "stopped") {
			return record.Error(ports.ErrBusy)
		}
		if r.RequireCascadedStop {
			// Check again under the writer lock. The parent cleanup observation
			// may outlive the dispatch or precede a separate review blocker.
			if !t.Stop || !stored.Stop || stored.Child != nil || t.Summary.State != "blocked" ||
				t.Summary.Blocker == nil || *t.Summary.Blocker != ports.ErrExecutionUnknown {
				return record.Error(ports.ErrStaleRequest)
			}
			code, err := blockers(ctx, tx, r.Run.Task.ID)
			if err != nil {
				return err
			}
			if code != ports.ErrExecutionUnknown {
				return record.Error(ports.ErrStaleRequest)
			}
		}
		if stored.Child != nil {
			if s.inspector == nil {
				return record.Error(ports.ErrCleanupBlocked)
			}
			observation, e := s.inspector.Inspect(ctx, *stored.Child)
			if e != nil {
				return e
			}
			if observation.Disposition != ports.ProcessAbsent && observation.Disposition != ports.ProcessOther {
				return record.Error(ports.ErrCleanupBlocked)
			}
			if observation.Identity == *stored.Child {
				if e = s.runProcessObservation(ctx, tx, stored, *stored.Child, ports.RunChildRecoveryEvent,
					observation.Disposition, "recovery_identity_check"); e != nil {
					return e
				}
			}
		}
		view, kind, offers, e := s.recoverable(ctx, tx, r.Run.Task.ID, r.Run.RunID)
		if e != nil {
			return e
		}
		if view == nil || view.Token != r.Token {
			return record.Error(ports.ErrStaleRequest)
		}
		if kind == "run_launch_reserved" && view.Event != nil {
			if stored.Executor == nil {
				return record.Error(ports.ErrExecutionUnknown)
			}
			if e = witnessedExit(ctx, s.inspector, *stored.Executor, stored.Executor.PID); e != nil {
				return e
			}
		}
		if view.Event != nil {
			event := "worker_dispatch_resolved"
			switch kind {
			case "verification_dispatch_open":
				event = "verification_dispatch_resolved"
			case "run_launch_reserved":
				event = "run_launch_reconciled"
			}
			if _, e = s.event(ctx, tx, r.Run.Task.ID, &r.Run.RunID, event, map[string]any{"reconciled_event_id": view.Event}); e != nil {
				return e
			}
		}
		for _, offer := range offers {
			if _, e = s.event(ctx, tx, r.Run.Task.ID, offer.ref.RunID, "native_input_reconciled", offer.doc); e != nil {
				return e
			}
		}
		detail := map[string]any{"run_id": view.Run, "worker_event_id": view.Event, "input_ids": view.Inputs, "recovery_token": view.Token,
			"task_id": r.Run.Task.ID, "actor": r.Actor, "evidence_sha256": r.Evidence, "state": "operator_reconciled"}
		if _, e = s.event(ctx, tx, r.Run.Task.ID, &r.Run.RunID, "runtime_reconciliation", detail); e != nil {
			return e
		}
		state, code := "blocked", "RECOVERY_RECORDED"
		if t.Stop {
			remaining, e := blockers(ctx, tx, r.Run.Task.ID)
			if e != nil {
				return e
			}
			if remaining == "" {
				state, code = "stopped", string(ports.ErrStopped)
			} else {
				code = string(remaining)
			}
		}
		if e = affectedRow(tx, ctx, ports.ErrBusy, `UPDATE tasks SET status=?,reason=?,next_step=?,revision=revision+1,updated_at=?
			WHERE id=? AND revision=?`, state, code, "Inspect the reconciliation and request a separate resume if authorized.", record.Now(), r.Run.Task.ID, t.Revision); e != nil {
			return e
		}
		if e = s.markBoardPhase(ctx, tx, r.Run.Task.ID); e != nil {
			return e
		}
		if e = enqueueConfirmedStop(ctx, tx, t, state); e != nil {
			return e
		}
		raw, e := record.JSON(detail)
		out.Detail = record.Document(raw)
		return e
	})
	if err != nil {
		return ports.ControlReceipt{}, err
	}
	return
}
