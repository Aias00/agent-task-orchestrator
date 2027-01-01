package sqlite

import (
	"context"
	"database/sql"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

const foregroundClosureColumn = `CASE WHEN status='stopped' THEN (SELECT detail_json FROM events
	WHERE task_id=tasks.id AND run_id=tasks.active_run_id AND kind='` + ports.ForegroundClosedEvent + `'
	ORDER BY id DESC LIMIT 1) END`

func (s *Local) CloseForeground(ctx context.Context, expected ports.TaskRecord, runID ports.RunID, delivery ports.ForegroundDelivery) (out ports.ForegroundClosure, err error) {
	id := expected.Summary.Task.ID
	lease, err := s.worktreeLock(ctx, id)
	if err != nil {
		return out, err
	}
	defer lease.Release()
	err = s.write(ctx, func(tx *sql.Tx) error {
		t, err := s.task(ctx, tx, id)
		if err != nil {
			return err
		}
		if !taskBindingMatches(t.Summary.Task, expected.Summary.Task) || t.Origin.Kind != expected.Origin.Kind {
			return record.Error(ports.ErrBindingChanged)
		}
		if saved := t.Summary.ForegroundClosure; saved != nil {
			if saved.RunID != runID || saved.ForegroundDelivery != delivery {
				return record.Error(ports.ErrDecisionConflict)
			}
			out = *saved
			return nil
		}
		if err := requireCurrentTask(ctx, tx, id); err != nil {
			return err
		}
		if t.active == nil || *t.active != runID {
			return record.Error(ports.ErrStaleRequest)
		}
		if t.Summary.State != "stopped" || !t.Stop {
			return record.Error(ports.ErrNotResumable)
		}
		if err = s.idle(ctx, tx, t); err != nil {
			return err
		}
		run, err := s.run(ctx, tx, t, runID)
		if err != nil {
			return err
		}
		if run.Outcome == nil || *run.Outcome == "" {
			return record.Error(ports.ErrNotResumable)
		}
		materials, err := inputs(ctx, tx, id)
		if err != nil {
			return err
		}
		out = ports.ForegroundClosure{
			Version: 1, ReceiptID: "foreground-close-" + strings.TrimPrefix(string(id), "task-"),
			Source: "operator_attestation", Actor: "@local", TaskID: id, RunID: runID,
			SpecDigest: t.Spec.Digest, InputRevision: ports.Revision(len(materials)),
			RunOutcome: *run.Outcome, RecordedAt: record.Now(), ForegroundDelivery: delivery,
		}
		if t.Product != nil && t.Product.Run.RunID == runID {
			out.ObservedProduct = t.Product.ID
		}
		if _, err = s.event(ctx, tx, id, &runID, ports.ForegroundClosedEvent, out); err != nil {
			return err
		}
		// Fence commands prepared before the receipt, including worktree cleanup.
		return affectedRow(tx, ctx, ports.ErrBusy, `UPDATE tasks SET revision=revision+1,updated_at=? WHERE id=?`, out.RecordedAt, id)
	})
	if err != nil {
		out = ports.ForegroundClosure{}
	}
	return
}
