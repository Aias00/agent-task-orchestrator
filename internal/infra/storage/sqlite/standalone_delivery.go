package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func (s *Local) StandaloneDeliveryFacts(ctx context.Context, task ports.TaskBinding, run *ports.RunID) (facts ports.StandaloneDelivery, err error) {
	if key, err := s.timelineKey(false); err == nil {
		facts.TraceSource, _ = s.timelineSource(task.Node, key)
	}
	err = s.read(ctx, func(tx *sql.Tx) error {
		facts.Instance = s.instance
		if err := tx.QueryRowContext(ctx, "SELECT worktree_state FROM tasks WHERE id=?", task.ID).Scan(&facts.Disposition.State); err != nil {
			return err
		}
		var last ports.WorktreeDispositionEvent
		err := tx.QueryRowContext(ctx, `SELECT id,kind,created_at,run_id FROM events WHERE task_id=?
			AND kind IN (?,?,?) ORDER BY id DESC LIMIT 1`, task.ID, ports.WorktreeArchivedEvent,
			ports.WorktreeRestoredEvent, "worktree_removed").Scan(&last.ID, &last.Kind, &last.At, &last.Run)
		if err == nil {
			facts.Disposition.Event = &last
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var kind string
		switch facts.Disposition.State {
		case "archiving":
			kind = ports.WorktreeArchiveIntentEvent
		case "restoring":
			kind = ports.WorktreeRestoreIntentEvent
		}
		if kind != "" {
			var intent ports.WorktreeDispositionEvent
			err := tx.QueryRowContext(ctx, `SELECT id,kind,created_at,run_id FROM events WHERE task_id=?
				AND kind=? ORDER BY id DESC LIMIT 1`, task.ID, kind).Scan(&intent.ID, &intent.Kind, &intent.At, &intent.Run)
			if err == nil {
				facts.Disposition.Intent = &intent
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		if run == nil {
			return nil
		}
		side, err := s.readRunDeliveryEvidence(ctx, tx, task.ID, *run, true)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		r := &ports.DeliveryRun{ID: side.RunID, Checks: []ports.DeliveryCheck{}, Product: side.ProductID,
			Commit: side.Commit, ProductSource: side.ProductSource, ProductEvent: side.ProductEventID, ProductAt: side.ProductAt}
		r.Passed, r.Failure, r.ChecksEvent = side.ChecksPassed, side.ChecksFailure, side.ChecksEventID
		var batchRows []int64
		if r.ChecksEvent != nil {
			var document string
			if err := tx.QueryRowContext(ctx, "SELECT created_at,detail_json FROM events WHERE task_id=? AND run_id=? AND id=?",
				task.ID, *run, *r.ChecksEvent).Scan(&r.ChecksAt, &document); err != nil {
				return err
			}
			d, err := record.Decode[record.Object](document)
			if err != nil {
				return err
			}
			batchRows = record.Get[[]int64](d, "check_row_ids")
		}
		if side.RetentionOnly || (side.State != "completed" && side.State != "passed") {
			r.Commit = nil
		}
		for _, c := range side.Checks {
			if batchRows != nil && (c.Receipt.RowID == nil || !slices.Contains(batchRows, *c.Receipt.RowID)) {
				continue
			}
			check := ports.DeliveryCheck{Criterion: c.CriterionID, State: c.State,
				Receipt: c.Receipt.ReceiptID, Instance: c.Receipt.Instance, Row: c.Receipt.RowID,
				Attempt: c.Receipt.Binding.Attempt, Product: c.Receipt.Binding.ProductID, At: c.RecordedAt}
			if c.Receipt.Event != nil {
				check.Event = &c.Receipt.Event.ID
			}
			r.Checks = append(r.Checks, check)
		}
		facts.Run = r
		return nil
	})
	return facts, err
}
