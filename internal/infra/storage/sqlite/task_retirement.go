package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

func retirementHistoryRequest(id ports.TaskID, proof ports.TaskRetirementConfirmation) ports.TaskHistoryRequest {
	key := ports.RequestKey("retire:" + string(proof.Token))
	return ports.TaskHistoryRequest{Task: id, Action: ports.HistoryRetire, Reason: proof.Reason, Key: &key}
}

func (s *Local) reviewRemoval(ctx context.Context, tx *sql.Tx, t taskRow, expected ports.TaskRecord, retire bool) error {
	if !retire {
		return s.removable(ctx, tx, t, expected)
	}
	if !taskBindingMatches(t.Summary.Task, expected.Summary.Task) || t.Revision != expected.Revision {
		return record.Error(ports.ErrBindingChanged)
	}
	id := t.Summary.Task.ID
	if t.Summary.Blocker != nil && unknownArchiveReason(*t.Summary.Blocker) {
		return record.Error(ports.ErrExecutionUnknown)
	}
	switch {
	case task.ManualActionPending(t.TaskRecord):
		return &ports.APIError{Code: ports.ErrCleanupBlocked, TaskID: &id, Message: "manual_acceptance_pending"}
	case t.Summary.State != "completed" && t.Summary.State != "stopped":
		return &ports.APIError{Code: ports.ErrCleanupBlocked, TaskID: &id, Message: "task_not_terminal"}
	case t.Worktree == nil:
		return &ports.APIError{Code: ports.ErrCleanupBlocked, TaskID: &id, Message: "checkout_missing_without_receipt"}
	case t.Summary.Task.Kind != ports.StandaloneTask:
		return record.Error(ports.ErrParentTaskControl)
	case t.HostGit != nil && (t.HostGit.PushPending || t.HostGit.State != ports.EffectApplied):
		return &ports.APIError{Code: ports.ErrCleanupBlocked, TaskID: &id, Message: "delivery_unsettled"}
	}
	if err := s.removable(ctx, tx, t, expected); err != nil {
		return err
	}
	return s.checkoutExecutionEnded(ctx, tx, t, archiveRecord{}, true)
}

func (s *Local) TaskRetirementState(ctx context.Context, expected ports.TaskRecord, proof ports.TaskRetirementConfirmation) (
	saved *ports.TaskRetirementConfirmation, prepared bool, receipt *ports.TaskHistoryReceipt, err error,
) {
	id := expected.Summary.Task.ID
	err = s.read(ctx, func(tx *sql.Tx) error {
		t, err := s.task(ctx, tx, id)
		if err != nil {
			return err
		}
		if !taskBindingMatches(t.Summary.Task, expected.Summary.Task) || t.Revision != expected.Revision {
			return record.Error(ports.ErrBindingChanged)
		}
		if !t.removed {
			if err = s.reviewRemoval(ctx, tx, t, expected, true); err != nil {
				return err
			}
		}
		var raw string
		err = tx.QueryRowContext(ctx, `SELECT detail_json FROM events WHERE task_id=? AND kind IN ('worktree_removal_intent','worktree_removal_prepared')
			ORDER BY id DESC LIMIT 1`, id).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		intent, err := record.Decode[removalRecord](raw)
		if err != nil {
			return err
		}
		if intent.Retirement == nil {
			if t.removed {
				return nil
			}
			return record.Error(ports.ErrRequestUnresolved)
		}
		saved, prepared = intent.Retirement, intent.Witness != nil
		if t.removed && (proof.Token == "" || *saved == proof) {
			r, err := scanHistory(tx.QueryRowContext(ctx, "SELECT "+historyFields+" FROM task_history WHERE task_id=? AND axis='retirement' ORDER BY id DESC LIMIT 1", id))
			if err != nil {
				return err
			}
			receipt = &r
		}
		return nil
	})
	return
}

func (s *Local) VerifyRetirementExecution(ctx context.Context, id ports.TaskID) error {
	return s.read(ctx, func(tx *sql.Tx) error {
		t, err := s.task(ctx, tx, id)
		if err != nil {
			return err
		}
		return s.checkoutExecutionEnded(ctx, tx, t, archiveRecord{}, false)
	})
}

func (s *Local) RecordParentRetirement(ctx context.Context, id ports.TaskID, proof ports.TaskRetirementConfirmation) (ports.TaskHistoryReceipt, error) {
	return s.RecordTaskHistory(ctx, proof.Actor, retirementHistoryRequest(id, proof))
}
