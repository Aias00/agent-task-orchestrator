package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

const taskHistoryDDL = `
CREATE TABLE IF NOT EXISTS task_history (
	id INTEGER NOT NULL,
	task_id TEXT NOT NULL,
	axis TEXT NOT NULL,
	action TEXT NOT NULL,
	replacement TEXT NOT NULL,
	actor TEXT NOT NULL,
	reason TEXT NOT NULL,
	recorded_at TEXT NOT NULL,
	request_digest TEXT,
	PRIMARY KEY (task_id, id)
);
CREATE INDEX IF NOT EXISTS task_history_latest ON task_history(task_id, axis, id DESC);
CREATE UNIQUE INDEX IF NOT EXISTS task_history_request ON task_history(actor, request_digest) WHERE request_digest IS NOT NULL;
`

const historyFields = "id,task_id,action,replacement,actor,reason,recorded_at"

func hasTaskHistory(ctx context.Context, q queryer) (bool, error) {
	var exists bool
	err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='task_history')").Scan(&exists)
	return exists, err
}

func scanHistory(row scanner) (r ports.TaskHistoryReceipt, err error) {
	var at string
	if err = row.Scan(&r.ID, &r.Task, &r.Action, &r.By, &r.Actor, &r.Reason, &at); err == nil {
		r.At, err = time.Parse(time.RFC3339Nano, at)
	}
	return r, err
}

func readTaskHistorySummary(ctx context.Context, tx *sql.Tx, id ports.TaskID, parent *ports.TaskID) (out *ports.TaskHistorySummary, err error) {
	exists, err := hasTaskHistory(ctx, tx)
	if err != nil || !exists {
		return nil, err
	}
	rows, err := readRows(ctx, tx, scanHistory, `SELECT `+historyFields+` FROM task_history
			WHERE (task_id=?1 AND id IN (SELECT max(id) FROM task_history WHERE task_id=?1 GROUP BY axis))
			OR (task_id=?2 AND id=(SELECT max(id) FROM task_history WHERE task_id=?2 AND axis='visibility'))`, id, parent)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	history := &ports.TaskHistorySummary{}
	for _, r := range rows {
		if r.Task != id {
			history.InheritedArchive = r.Action == ports.HistoryArchive
			continue
		}
		switch r.Action {
		case ports.HistoryWithdraw, ports.HistorySupersede:
			history.Intent = &r
		case ports.HistoryArchive, ports.HistoryRestore:
			history.Visibility = &r
		case ports.HistoryRetire:
			history.Retirement = &r
		}
	}
	history.Archived = history.InheritedArchive || history.Visibility != nil && history.Visibility.Action == ports.HistoryArchive
	if history.Intent != nil || history.Visibility != nil || history.Retirement != nil || history.InheritedArchive {
		out = history
	}
	return out, nil
}

func (s *Local) TaskHistorySummary(ctx context.Context, id ports.TaskID, parent *ports.TaskID) (out *ports.TaskHistorySummary, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		out, err = readTaskHistorySummary(ctx, tx, id, parent)
		return err
	})
	return
}

func (s *Controller) TaskHistorySummary(ctx context.Context, id ports.TaskID, parent *ports.TaskID) (out *ports.TaskHistorySummary, err error) {
	err = s.transaction(ctx, false, func(tx controllerTx) error {
		out, err = readTaskHistorySummary(ctx, tx.Tx, id, parent)
		return err
	})
	return
}

// readTaskHistoryReceipts returns a bounded batch. Authorization is applied by the
// caller before exposing its rows or computing the public page boundary.
func readTaskHistoryReceipts(ctx context.Context, tx *sql.Tx, id ports.TaskID, before *int64, limit int) (rows []ports.TaskHistoryReceipt, err error) {
	exists, err := hasTaskHistory(ctx, tx)
	if err != nil || !exists {
		return nil, err
	}
	rows, err = readRows(ctx, tx, scanHistory, `SELECT `+historyFields+` FROM task_history
			WHERE task_id=? AND (? IS NULL OR id<?) ORDER BY id DESC LIMIT ?`, id, before, before, limit)
	return rows, err
}

func (s *Local) TaskHistoryReceipts(ctx context.Context, id ports.TaskID, before *int64, limit int) (rows []ports.TaskHistoryReceipt, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		rows, err = readTaskHistoryReceipts(ctx, tx, id, before, limit)
		return err
	})
	return
}

func (s *Controller) TaskHistoryReceipts(ctx context.Context, id ports.TaskID, before *int64, limit int) (rows []ports.TaskHistoryReceipt, err error) {
	err = s.transaction(ctx, false, func(tx controllerTx) error {
		rows, err = readTaskHistoryReceipts(ctx, tx.Tx, id, before, limit)
		return err
	})
	return
}

func historyAxis(action ports.TaskHistoryAction) string {
	switch action {
	case ports.HistoryWithdraw, ports.HistorySupersede:
		return "intent"
	case ports.HistoryRetire:
		return "retirement"
	default:
		return "visibility"
	}
}

func (s *Local) RecordTaskHistory(ctx context.Context, actor ports.PrincipalID, req ports.TaskHistoryRequest) (out ports.TaskHistoryReceipt, err error) {
	err = s.write(ctx, func(tx *sql.Tx) error {
		out, err = writeTaskHistory(ctx, tx, actor, req)
		return err
	})
	return out, err
}

// Visibility and operator intent are metadata on the controller ledger.
// Reuse the same receipt, replay, replacement and cycle checks as standalone.
func (s *Controller) RecordTaskHistory(ctx context.Context, actor ports.PrincipalID, req ports.TaskHistoryRequest) (out ports.TaskHistoryReceipt, err error) {
	err = s.transaction(ctx, true, func(tx controllerTx) error {
		out, err = writeTaskHistory(ctx, tx.Tx, actor, req)
		return err
	})
	return
}

func writeTaskHistory(ctx context.Context, tx *sql.Tx, actor ports.PrincipalID, req ports.TaskHistoryRequest) (out ports.TaskHistoryReceipt, err error) {
	if exists, err := hasTaskHistory(ctx, tx); err != nil {
		return out, err
	} else if !exists {
		if _, err := tx.ExecContext(ctx, taskHistoryDDL); err != nil {
			return out, err
		}
	}
	var digest any
	same := func(r ports.TaskHistoryReceipt) bool {
		return r.Task == req.Task && r.Action == req.Action && r.By == req.By && r.Actor == actor && r.Reason == req.Reason
	}
	if req.Key != nil {
		if req.Action == ports.HistoryRetire {
			digest = contract.SHA256([]byte("task-retirement\x00" + string(req.Task) + "\x00" + string(*req.Key)))
		} else {
			digest = contract.RequestKeyDigest(*req.Key)
		}
		r, err := scanHistory(tx.QueryRowContext(ctx, "SELECT "+historyFields+" FROM task_history WHERE actor=? AND request_digest=?", actor, digest))
		if err == nil {
			if !same(r) {
				return out, record.Error(ports.ErrRequestConflict)
			}
			return r, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return out, err
		}
	}
	axis := historyAxis(req.Action)
	r, err := scanHistory(tx.QueryRowContext(ctx, "SELECT "+historyFields+" FROM task_history WHERE task_id=? AND axis=? ORDER BY id DESC LIMIT 1", req.Task, axis))
	if err == nil {
		if same(r) && req.Key == nil {
			return r, nil
		}
		if axis == "intent" && r.Action == ports.HistorySupersede && r.By != req.By {
			return out, record.Error(ports.ErrBindingChanged)
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return out, err
	}
	if req.By != "" {
		var cycle bool
		err := tx.QueryRowContext(ctx, `WITH RECURSIVE chain(id) AS (
			SELECT ? UNION SELECT h.replacement FROM chain c JOIN task_history h ON h.task_id=c.id
			WHERE h.action='supersede' AND h.id=(SELECT max(id) FROM task_history WHERE task_id=c.id AND axis='intent')
		) SELECT EXISTS(SELECT 1 FROM chain WHERE id=?)`, req.By, req.Task).Scan(&cycle)
		if err != nil {
			return out, err
		}
		if cycle {
			return out, record.Error(ports.ErrBindingChanged)
		}
	}
	at := time.Now().UTC()
	err = tx.QueryRowContext(ctx, `INSERT INTO task_history(id,task_id,axis,action,replacement,actor,reason,recorded_at,request_digest)
		VALUES((SELECT coalesce(max(id),0)+1 FROM task_history WHERE task_id=?1),?1,?2,?3,?4,?5,?6,?7,?8) RETURNING id`, req.Task, axis, req.Action, req.By, actor, req.Reason, at.Format(time.RFC3339Nano), digest).Scan(&out.ID)
	out.Task, out.Action, out.By, out.Actor, out.Reason, out.At = req.Task, req.Action, req.By, actor, req.Reason, at
	return out, err
}

// History readers open old ledgers without installing write-time metadata.
func OpenTaskHistoryLocal(ctx context.Context, path string, codec ports.ContractCodec, readonly bool, inspect ports.ProcessInspector) (*Local, error) {
	return OpenLocal(ctx, path, codec, "local", readonly, inspect)
}

func OpenTaskHistoryParents(ctx context.Context, taskDB string, codec ports.ContractCodec, readonly bool) (*Parents, error) {
	if readonly {
		return OpenParents(ctx, taskDB, codec, true)
	}
	return OpenArchiveParents(ctx, taskDB, codec)
}
