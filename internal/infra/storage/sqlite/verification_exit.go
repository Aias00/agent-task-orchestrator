package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"os"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

var _ ports.VerificationExitTx = (*Local)(nil)

func witnessedExit(ctx context.Context, inspector ports.ProcessInspector, identity ports.ProcessIdentity, group int) error {
	if inspector == nil || identity.PID < 1 || identity.Birth == "" {
		return record.Error(ports.ErrCleanupBlocked)
	}
	obs, err := inspector.Inspect(ctx, identity)
	if err != nil || obs.Identity != identity ||
		(obs.Disposition != ports.ProcessAbsent && obs.Disposition != ports.ProcessExited && obs.Disposition != ports.ProcessOther) {
		return record.Error(ports.ErrCleanupBlocked)
	}
	if group != 0 {
		members, err := inspector.Members(ctx, group)
		if err != nil || len(members) != 0 {
			return record.Error(ports.ErrCleanupBlocked)
		}
	}
	return nil
}

func (s *Local) latestVerification(ctx context.Context, tx *sql.Tx, b ports.RunBinding) (ports.EventRef, string, bool, error) {
	ref := ports.EventRef{SourceInstance: s.instance, TaskID: b.Task.ID, RunID: &b.RunID}
	var kind, raw string
	err := tx.QueryRowContext(ctx, `SELECT id,kind,detail_json FROM events WHERE task_id=? AND run_id=?
		AND kind IN ('verification_dispatch_open','verification_dispatch_resolved') ORDER BY id DESC LIMIT 1`,
		b.Task.ID, b.RunID).Scan(&ref.ID, &kind, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return ref, "", false, nil
	}
	return ref, raw, kind == "verification_dispatch_open", err
}

func (s *Local) PendingVerification(ctx context.Context, b ports.RunBinding) (out *ports.EventRef, attempt ports.Attempt, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		ref, raw, open, e := s.latestVerification(ctx, tx, b)
		if e != nil || !open {
			return e
		}
		d, e := record.Decode[checkDispatch](raw)
		if e == nil {
			out, attempt = &ref, d.Attempt
		}
		return e
	})
	return
}

func (s *Local) verificationChild(ctx context.Context, tx *sql.Tx, r ports.RunRecord, child *ports.ProcessIdentity) error {
	ref, raw, open, err := s.latestVerification(ctx, tx, r.Binding)
	if err != nil || !open {
		return err
	}
	d, err := record.Decode[checkDispatch](raw)
	if err != nil {
		return err
	}
	// R1 dispatches lack a durable owner anchor. Preserve their old recovery path.
	if d.Owner == "" {
		return nil
	}
	var process ports.ProcessIdentity
	kind := "verification_child_started"
	if child == nil {
		if r.Child == nil {
			return nil
		}
		process = *r.Child
		if err = witnessedExit(ctx, s.inspector, process, process.PID); err != nil {
			return err
		}
		kind = "verification_child_exited"
	} else {
		if r.Child != nil {
			return nil
		}
		process = *child
	}
	_, err = s.event(ctx, tx, r.Binding.Task.ID, &r.Binding.RunID, kind, map[string]any{"dispatch_id": ref.ID, "process": process})
	return err
}

func (d checkDispatch) matchesExit(attempt ports.Attempt, owner ports.OwnerID, epoch *ports.Epoch, reason ports.ErrorCode) bool {
	if d.Attempt != attempt || d.Owner != owner || !record.Equal(d.Epoch, epoch) {
		return false
	}
	switch d.Source {
	case "checks":
		return reason == ports.ErrStopped || reason == "CHECKS_FAILED" || reason == ports.ErrGuardrailViolation || reason == ports.ErrProductChanged
	case "reviewer":
		return reason == ports.ErrStopped || reason == "REVIEW_EXECUTION_ERROR"
	}
	return false
}

func verificationExecutorMatches(run ports.RunRecord, executor *ports.ProcessIdentity, owner ports.OwnerID, epoch *ports.Epoch) bool {
	return run.Executor != nil && record.Equal(run.Executor, executor) &&
		run.Binding.Owner == owner && record.Equal(run.Binding.OwnerEpoch, epoch)
}

func integrityExit(reason ports.ErrorCode) bool {
	return reason == ports.ErrGuardrailViolation || reason == ports.ErrProductChanged
}

func (d checkDispatch) matchesProtectedFiles(spec ports.FrozenSpec) bool {
	return spec.CheckFiles != nil && d.Binding != nil && d.Binding.Spec == spec.Digest &&
		d.Binding.CheckFiles == spec.CheckFilesDigest()
}

func (s *Local) SettleVerificationExit(ctx context.Context, exit ports.VerificationExit) error {
	b := exit.Run
	if !integrityExit(exit.Reason) && exit.Reason != ports.ErrStopped && exit.Reason != "CHECKS_FAILED" && exit.Reason != "REVIEW_EXECUTION_ERROR" {
		return record.Error(ports.ErrInvalidEvidence)
	}
	if exit.Dispatch.SourceInstance != s.instance || exit.Dispatch.TaskID != b.Task.ID || !record.Equal(exit.Dispatch.RunID, &b.RunID) {
		return record.Error(ports.ErrBindingChanged)
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		t, err := s.task(ctx, tx, b.Task.ID)
		if err != nil {
			return err
		}
		if t.active == nil || *t.active != b.RunID || !taskBindingMatches(t.Summary.Task, b.Task) || !t.present ||
			t.Stop != (exit.Reason == ports.ErrStopped) {
			return record.Error(ports.ErrBindingChanged)
		}
		r, err := s.run(ctx, tx, t, b.RunID)
		if err != nil {
			return err
		}
		if !verificationExecutorMatches(r, &exit.Executor, b.Owner, b.OwnerEpoch) {
			return record.Error(ports.ErrBindingChanged)
		}
		currentOwner := exit.Executor.PID == os.Getpid()
		if currentOwner {
			if s.inspector == nil {
				return record.Error(ports.ErrCleanupBlocked)
			}
			identity, err := s.inspector.Identify(ctx, os.Getpid())
			if err != nil || identity != exit.Executor {
				return record.Error(ports.ErrBindingChanged)
			}
		} else if !t.Stop {
			return record.Error(ports.ErrStopped)
		} else if err = witnessedExit(ctx, s.inspector, exit.Executor, exit.Executor.PID); err != nil {
			return err
		}
		var settled bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE task_id=? AND run_id=?
			AND kind='verification_dispatch_resolved' AND json_extract(detail_json,'$.dispatch_id')=?
			AND json_extract(detail_json,'$.exit_reason')=? AND json_extract(detail_json,'$.owner')=?
			AND json_extract(detail_json,'$.attempt')=? AND json_extract(detail_json,'$.owner_epoch') IS ?)`,
			b.Task.ID, b.RunID, exit.Dispatch.ID, exit.Reason, b.Owner, b.Attempt, b.OwnerEpoch).Scan(&settled); err != nil || settled {
			return err
		}
		if currentOwner && r.State != ports.RunRunning {
			return record.Error(ports.ErrBindingChanged)
		}
		ref, raw, open, err := s.latestVerification(ctx, tx, b)
		if err != nil {
			return err
		}
		d, err := record.Decode[checkDispatch](raw)
		if err != nil || !open || ref.ID != exit.Dispatch.ID || d.Owner == "" ||
			!d.matchesExit(b.Attempt, b.Owner, b.OwnerEpoch, exit.Reason) ||
			integrityExit(exit.Reason) && !d.matchesProtectedFiles(t.Spec) {
			return record.Error(ports.ErrBindingChanged)
		}
		var acpPending bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM acpx_reviews WHERE task_id=? AND
			(bridge_closed=0 OR (dispatch_json IS NOT NULL AND receipt_json IS NULL) OR json_extract(receipt_json,'$.delivery')='unknown'))`,
			b.Task.ID).Scan(&acpPending); err != nil {
			return err
		}
		if acpPending {
			return record.Error(ports.ErrACPXDeliveryUnknown)
		}
		var kind string
		err = tx.QueryRowContext(ctx, `SELECT kind,detail_json FROM events WHERE task_id=? AND run_id=?
			AND kind IN ('verification_child_started','verification_child_exited') AND json_extract(detail_json,'$.dispatch_id')=? ORDER BY id DESC LIMIT 1`,
			b.Task.ID, b.RunID, ref.ID).Scan(&kind, &raw)
		var process *ports.ProcessIdentity
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if !currentOwner || !exit.Unissued || r.Child != nil {
				return record.Error(ports.ErrExecutionUnknown)
			}
		case err != nil:
			return err
		default:
			if exit.Unissued {
				return record.Error(ports.ErrBindingChanged)
			}
			doc, err := record.Decode[record.Object](raw)
			if err != nil {
				return err
			}
			process = record.Get[*ports.ProcessIdentity](doc, "process")
			if process == nil {
				return record.Error(ports.ErrInvalidEvidence)
			}
			if kind == "verification_child_exited" {
				if r.Child != nil {
					return record.Error(ports.ErrBindingChanged)
				}
			} else {
				if !record.Equal(r.Child, process) {
					return record.Error(ports.ErrBindingChanged)
				}
				if err = witnessedExit(ctx, s.inspector, *process, process.PID); err != nil {
					return err
				}
			}
		}
		_, err = s.event(ctx, tx, b.Task.ID, &b.RunID, "verification_dispatch_resolved", map[string]any{"source": d.Source,
			"dispatch_id": ref.ID, "attempt": b.Attempt, "exit_reason": exit.Reason, "owner": b.Owner,
			"executor": exit.Executor, "child": process, "owner_epoch": b.OwnerEpoch})
		return err
	})
}
