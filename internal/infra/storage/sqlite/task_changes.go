package sqlite

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// TaskEventSelection contains only bindings already authorized by the caller.
// For DAG events, Subjects lists the visible task IDs under the parent.
type TaskEventSelection struct {
	Owner     ports.TaskID
	Subjects  []ports.TaskID
	Questions bool
	Decisions bool
}

type TaskEventBatch struct {
	Entries []ports.LifecycleEntry
	HasMore bool
	Gap     string
}

func (s *Local) TaskEventBatch(ctx context.Context, selection TaskEventSelection, after int64, limit int, exact bool) (TaskEventBatch, error) {
	return readTaskEvents(ctx, s.database, selection.Owner, false, taskEventRows(selection), []any{selection.Owner}, after, limit, exact)
}

func taskEventRows(selection TaskEventSelection) string {
	query := timelineEventRows
	if !selection.Questions {
		query += " AND kind<>'question_opened'"
	}
	if !selection.Decisions {
		query += " AND kind NOT IN ('question_answered','acceptance_recorded')"
	}
	return query
}

func (s *Parents) TaskEventBatch(ctx context.Context, selection TaskEventSelection, after int64, limit int, exact bool) (TaskEventBatch, error) {
	args, err := record.JSON(selection.Subjects)
	if err != nil {
		return TaskEventBatch{}, err
	}
	return readTaskEvents(ctx, s.database, selection.Owner, true,
		` FROM lifecycle_parent WHERE parent=? AND task IN (SELECT value FROM json_each(?))`, []any{selection.Owner, args}, after, limit, exact)
}

func readTaskEvents(ctx context.Context, db *database, owner ports.TaskID, dag bool, from string, args []any, after int64, limit int, exact bool) (out TaskEventBatch, err error) {
	out.Entries = []ports.LifecycleEntry{}
	err = db.read(ctx, func(tx *sql.Tx) error {
		seq, source := "id", "sqlite"
		detail, facts := "''", "''"
		if exact {
			detail, facts = "substr(detail_json,1,4096)", "substr(facts,1,4096)"
		}
		columns := "id,task_id,run_id,kind,''," + detail + ",created_at"
		if dag {
			var exists bool
			err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='lifecycle_parent')`).Scan(&exists)
			if err != nil {
				return err
			}
			if !exists {
				out.Gap = "history_unavailable"
				return nil
			}
			seq, source = "seq", "dag"
			columns = "seq,task,run,kind,state," + facts + ",at"
		}
		if after > 0 && !exact {
			var present bool
			var high int64
			query := "SELECT EXISTS(SELECT 1" + from + " AND " + seq + "=?),COALESCE((SELECT " + seq + from + " ORDER BY " + seq + " DESC LIMIT 1),0)"
			binds := append(append(append([]any{}, args...), after), args...)
			if err := tx.QueryRowContext(ctx, query, binds...).Scan(&present, &high); err != nil {
				return err
			}
			if !present {
				out.Gap = "cursor_unavailable"
				if after > high {
					out.Gap = "cursor_ahead"
				}
				return nil
			}
		}
		operator := ">"
		if exact {
			operator = "="
		}
		rows, err := tx.QueryContext(ctx, "SELECT "+columns+from+" AND "+seq+operator+"? ORDER BY "+seq+" LIMIT ?",
			append(args, after, limit+1)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			if len(out.Entries) == limit {
				out.HasMore = true
				break
			}
			var entry ports.LifecycleEntry
			var at float64
			var raw string
			if err := rows.Scan(&entry.Cursor, &entry.TaskID, &entry.RunID, &entry.Kind, &entry.State, &raw, &at); err != nil {
				return err
			}
			entry.EventID, entry.At = fmt.Sprintf("%s:%s:%d", source, owner, entry.Cursor), record.Time(at)
			if dag {
				entry.Kind, entry.Facts = record.DAGLifecycleFacts(entry.Kind, raw)
			} else {
				entry.Kind, entry.Facts = record.LifecycleFacts(entry.Kind, raw)
			}
			out.Entries = append(out.Entries, entry)
		}
		return rows.Err()
	})
	return
}
