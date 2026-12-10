package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// The selected run and task-level disposition deliberately have separate
// bindings. In particular, archiving an old checkout does not settle a run.
type StandaloneDelivery struct {
	Instance    ports.InstanceID `json:"source_instance"`
	Run         *deliveryRun     `json:"run,omitempty"`
	Disposition disposition      `json:"disposition"`
}

type deliveryRun struct {
	ID            ports.RunID      `json:"run_id"`
	Checks        []deliveryCheck  `json:"checks"`
	Passed        *bool            `json:"checks_passed,omitempty"`
	Failure       *ports.ErrorCode `json:"checks_failure,omitempty"`
	ChecksEvent   *ports.EventID   `json:"checks_event_id,omitempty"`
	ChecksAt      *float64         `json:"checks_at,omitempty"`
	Product       *ports.ProductID `json:"product_id"`
	Commit        *ports.GitOID    `json:"commit"`
	ProductSource string           `json:"product_source"`
	ProductEvent  *ports.EventID   `json:"product_event_id,omitempty"`
	ProductAt     *float64         `json:"product_at,omitempty"`
}

type deliveryCheck struct {
	Criterion string           `json:"criterion_id"`
	State     string           `json:"state"`
	Receipt   string           `json:"receipt_id"`
	Instance  ports.InstanceID `json:"source_instance"`
	Row       *int64           `json:"check_row_id,omitempty"`
	Attempt   *ports.Attempt   `json:"attempt,omitempty"`
	At        *float64         `json:"recorded_at"`
}

type disposition struct {
	State string         `json:"state"`
	Event *lifecycleFact `json:"last_completion,omitempty"`
}

type lifecycleFact struct {
	ID   ports.EventID `json:"event_id"`
	Kind string        `json:"kind"`
	At   *float64      `json:"at"`
}

func (s *Local) StandaloneDeliveryFacts(ctx context.Context, task ports.TaskID, run *ports.RunID) (facts StandaloneDelivery, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		facts.Instance = s.instance
		if err := tx.QueryRowContext(ctx, "SELECT worktree_state FROM tasks WHERE id=?", task).Scan(&facts.Disposition.State); err != nil {
			return err
		}
		var last lifecycleFact
		err := tx.QueryRowContext(ctx, `SELECT id,kind,created_at FROM events WHERE task_id=?
			AND kind IN (?,?,?) ORDER BY id DESC LIMIT 1`, task, ports.WorktreeArchivedEvent,
			ports.WorktreeRestoredEvent, "worktree_removed").Scan(&last.ID, &last.Kind, &last.At)
		if err == nil {
			facts.Disposition.Event = &last
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if run == nil {
			return nil
		}
		side, err := s.readRunCompareSide(ctx, tx, task, *run, false)
		if err != nil {
			return err
		}
		r := &deliveryRun{ID: side.RunID, Checks: []deliveryCheck{}, Product: side.ProductID,
			Commit: side.Commit, ProductSource: side.ProductSource, ProductEvent: side.ProductEventID, ProductAt: side.ProductAt}
		r.Passed, r.Failure, r.ChecksEvent = side.ChecksPassed, side.ChecksFailure, side.ChecksEventID
		if r.ChecksEvent != nil {
			if err := tx.QueryRowContext(ctx, "SELECT created_at FROM events WHERE task_id=? AND run_id=? AND id=?",
				task, *run, *r.ChecksEvent).Scan(&r.ChecksAt); err != nil {
				return err
			}
		}
		if side.RetentionOnly {
			r.Commit = nil
		}
		for _, c := range side.Checks {
			r.Checks = append(r.Checks, deliveryCheck{Criterion: c.CriterionID, State: c.State,
				Receipt: c.Receipt.ReceiptID, Instance: c.Receipt.Instance, Row: c.Receipt.RowID,
				Attempt: c.Receipt.Binding.Attempt, At: c.RecordedAt})
		}
		facts.Run = r
		return nil
	})
	return facts, err
}
