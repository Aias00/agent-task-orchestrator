package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func (s *Local) AttemptList(ctx context.Context, task ports.TaskID, cursor int64, limit int) (out ports.AttemptList, err error) {
	if cursor < 0 || limit < 1 || limit > 20 {
		return out, record.Error(ports.ErrUsage)
	}
	out.Items = []ports.AttemptListItem{}
	err = s.read(ctx, func(tx *sql.Tx) error {
		rows, err := readRows(ctx, tx, func(row scanner) (item ports.AttemptListItem, err error) {
			err = row.Scan(&item.Dispatch, &item.Run, &item.Attempt)
			return
		}, `SELECT id,run_id,json_extract(detail_json,'$.attempt') FROM events
			WHERE task_id=? AND kind='worker_dispatch_open' AND run_id IS NOT NULL
			AND json_type(detail_json,'$.attempt')='integer' AND json_extract(detail_json,'$.attempt')>0
			AND (?=0 OR id<?) ORDER BY id DESC LIMIT ?`, task, cursor, cursor, limit+1)
		if err != nil {
			return err
		}
		if len(rows) > limit {
			rows = rows[:limit]
			next := int64(rows[limit-1].Dispatch)
			out.NextCursor = &next
		}
		out.Items = append(out.Items, rows...)
		return nil
	})
	return
}

func (s *Local) AttemptDiff(ctx context.Context, task ports.TaskID, sel ports.AttemptSelector) (out ports.AttemptDiff, err error) {
	if !contract.ValidID(string(sel.Run), "run") || sel.Attempt < 1 {
		return out, record.Error(ports.ErrUsage)
	}
	err = s.read(ctx, func(tx *sql.Tx) error {
		out.AttemptIdentity = ports.AttemptIdentity{Task: task, AttemptSelector: sel}
		return scanAttemptDiff(ctx, tx, task, sel, &out)

	})
	return
}

func readAttemptDiff(ctx context.Context, tx *sql.Tx, task ports.TaskID, sel ports.AttemptSelector) (ports.AttemptDiff, error) {
	var out ports.AttemptDiff
	out.AttemptIdentity = ports.AttemptIdentity{Task: task, AttemptSelector: sel}
	err := scanAttemptDiff(ctx, tx, task, sel, &out)
	return out, err
}
func scanAttemptDiff(ctx context.Context, tx *sql.Tx, task ports.TaskID, sel ports.AttemptSelector, out *ports.AttemptDiff) error {
	var state ports.RunState
	if err := tx.QueryRowContext(ctx, `SELECT phase FROM runs WHERE id=? AND task_id=?`, sel.Run, task).Scan(&state); err != nil {
		return err
	}
	type entry struct {
		id     ports.EventID
		kind   string
		detail string
	}
	events, err := readRows(ctx, tx, func(row scanner) (e entry, err error) {
		err = row.Scan(&e.id, &e.kind, &e.detail)
		return
	}, `SELECT id,kind,detail_json FROM events WHERE task_id=? AND run_id=? AND kind IN ('worker_dispatch_open',?,?)
			AND json_extract(detail_json,'$.attempt')=? ORDER BY id`, task, sel.Run, ports.AttemptBeforeEvent, ports.AttemptAfterEvent, sel.Attempt)
	if err != nil {
		return err
	}
	var before, after *ports.AttemptBoundary
	for _, e := range events {
		if e.kind == "worker_dispatch_open" {
			if out.Dispatch != 0 {
				return record.Error(ports.ErrStateCorrupt)
			}
			out.Dispatch = e.id
			continue
		}
		var boundary ports.AttemptBoundary
		if out.Dispatch == 0 || json.Unmarshal([]byte(e.detail), &boundary) != nil || boundary.Task != task ||
			boundary.AttemptSelector != sel || boundary.Dispatch != out.Dispatch ||
			boundary.Snapshot != nil && (!contract.ValidOID(boundary.Snapshot.Base) ||
				!contract.ValidOID(boundary.Snapshot.Tree) || !contract.ValidOID(boundary.Snapshot.Head)) {
			return record.Error(ports.ErrInvalidEvidence)
		}
		if e.kind == ports.AttemptBeforeEvent && before == nil && after == nil {
			before = &boundary
		} else if e.kind == ports.AttemptAfterEvent && after == nil {
			after = &boundary
		} else {
			return record.Error(ports.ErrInvalidEvidence)
		}
	}
	if before != nil {
		out.Before, out.Generation, out.Gap = before.Snapshot, before.Generation, before.Gap
	}
	if after != nil {
		if before != nil && (!record.Equal(before.Generation, after.Generation) ||
			before.Snapshot != nil && after.Snapshot != nil && before.Snapshot.Base != after.Snapshot.Base) {
			return record.Error(ports.ErrInvalidEvidence)
		}
		out.After, out.Generation, out.Artifact = after.Snapshot, after.Generation, after.Artifact
		if out.Gap == "" {
			out.Gap = after.Gap
		}
	}
	if out.Gap == "" {
		closed := state == ports.RunSettled
		if after == nil && !closed && out.Dispatch != 0 {
			err := tx.QueryRowContext(ctx, `SELECT EXISTS(
					SELECT 1 FROM events WHERE task_id=? AND run_id=? AND id>?
					AND ((kind IN ('worker_dispatch_resolved','worker_finished') AND json_extract(detail_json,'$.dispatch_id')=?)
						OR (kind='worker_dispatch_open' AND json_type(detail_json,'$.attempt')='integer'
							AND json_extract(detail_json,'$.attempt')>?)))`,
				task, sel.Run, out.Dispatch, out.Dispatch, sel.Attempt).Scan(&closed)
			if err != nil {
				return err
			}
		}
		switch {
		case out.Dispatch == 0 || before == nil && after == nil && closed:
			out.Gap = "snapshot_unobserved"
		case before == nil && after == nil:
			out.Gap = "snapshot_pending"
		case out.Before == nil:
			out.Gap = "before_snapshot_unavailable"
		case after == nil && !closed:
			out.Gap = "snapshot_pending"
		case after == nil:
			out.Gap = "attempt_interrupted"
		case out.After == nil || !contract.ValidSHA(out.Artifact):
			out.Gap = "after_snapshot_unavailable"
		}
	}
	return nil
}
