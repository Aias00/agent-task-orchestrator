package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

func validDescendantObservation(v ports.DescendantObservation) bool {
	if v.Version != 1 || v.Task == "" || v.Parent == "" || v.Run == "" || v.Generation < 0 || v.At.IsZero() || len(v.Processes) > ports.MaxObservedDescendants {
		return false
	}
	seen := make(map[ports.ProcessIdentity]bool, len(v.Processes))
	for _, id := range v.Processes {
		if id.PID <= 1 || id.Birth == "" || seen[id] {
			return false
		}
		seen[id] = true
	}
	return true
}

func (s *Local) SaveDescendantObservation(ctx context.Context, b ports.RunBinding, child ports.ProcessIdentity, worktree string, v ports.DescendantObservation) error {
	if !validDescendantObservation(v) || v.Run != b.RunID || v.Task != b.Task.ID || b.Task.ParentID == nil ||
		*b.Task.ParentID != v.Parent || b.Task.Generation == nil || *b.Task.Generation != v.Generation {
		return record.Error(ports.ErrInvalidEvidence)
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		task, run, err := s.owned(ctx, tx, b, false)
		if err != nil {
			return err
		}
		if task.Worktree == nil || task.Worktree.Path != worktree || task.Origin.Kind != "child_task" ||
			run.Child == nil || *run.Child != child {
			return record.Error(ports.ErrBindingChanged)
		}
		var admitted bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE task_id=? AND run_id IS NULL AND kind='dependency_manifest'
			AND json_extract(detail_json, '$.parent_task_id')=? AND json_extract(detail_json, '$.child_name')=?
			AND json_extract(detail_json, '$.generation')=? AND json_extract(detail_json, '$.worktree')=?)`,
			v.Task, v.Parent, b.Task.ChildName, v.Generation, worktree).Scan(&admitted)
		if err != nil {
			return err
		}
		if !admitted {
			return record.Error(ports.ErrBindingChanged)
		}
		_, err = s.event(ctx, tx, v.Task, &v.Run, ports.DescendantObservationEvent, v)
		return err
	})
}

func (s *Local) ReadDescendantObservation(ctx context.Context, task ports.TaskID, run ports.RunID) (out *ports.DescendantObservation, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		var raw string
		err := tx.QueryRowContext(ctx, `SELECT detail_json FROM events WHERE task_id=? AND run_id=? AND kind=? ORDER BY id DESC LIMIT 1`,
			task, run, ports.DescendantObservationEvent).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		v, err := record.Decode[ports.DescendantObservation](raw)
		if err != nil || !validDescendantObservation(v) {
			return record.Error(ports.ErrStateCorrupt)
		}
		out = &v
		return nil
	})
	return out, err
}
