package sqlite

import (
	"context"
	"database/sql"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

const parentTraceDDL = `
CREATE TABLE IF NOT EXISTS lifecycle_parent (
 seq INTEGER PRIMARY KEY AUTOINCREMENT, parent TEXT NOT NULL, task TEXT NOT NULL, run TEXT,
 kind TEXT NOT NULL, state TEXT NOT NULL, facts TEXT NOT NULL, at REAL NOT NULL
);
CREATE INDEX IF NOT EXISTS lifecycle_parent_page ON lifecycle_parent(parent,seq);
CREATE INDEX IF NOT EXISTS lifecycle_member_page ON lifecycle_parent(task,seq);
CREATE INDEX IF NOT EXISTS lifecycle_parent_ingress ON lifecycle_parent(json_extract(facts,'$.ingress_id')) WHERE kind='parent_admitted';`

func (s *Parents) EnsureLifecycle(ctx context.Context) error {
	if err := s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, parentTraceDDL)
		return err
	}); err != nil {
		return err
	}
	s.lifecycle = true
	return nil
}

func (s *Parents) traceParent(ctx context.Context, tx *sql.Tx, id ports.TaskID, entries []ports.LifecycleEntry) error {
	if !s.lifecycle {
		return nil
	}
	return record.WriteParentTrace(entries, func(e ports.LifecycleEntry, facts string) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO lifecycle_parent(parent,task,run,kind,state,facts,at) VALUES(?,?,?,?,?,?,?)`,
			id, e.TaskID, e.RunID, e.Kind, e.State, facts, record.Now())
		return err
	})
}

func (s *Parents) LifecycleParent(ctx context.Context, parent, member ports.TaskID, run *ports.RunID, cursor int64, limit int) (out ports.LifecyclePage, err error) {
	if err = record.ValidateLifecyclePage(cursor, limit); err != nil {
		return out, err
	}
	if !s.lifecycle {
		return out, record.Error(ports.ErrUnsupportedCapability)
	}
	err = s.read(ctx, func(tx *sql.Tx) error {
		out, err = readParentLifecycle(ctx, tx, parent, member, run, cursor, limit)
		return err
	})
	return
}

func readParentLifecycle(ctx context.Context, tx *sql.Tx, parent, member ports.TaskID, run *ports.RunID, cursor int64, limit int) (ports.LifecyclePage, error) {
	rows, err := tx.QueryContext(ctx, `SELECT seq,task,run,kind,state,facts,at FROM lifecycle_parent
		WHERE parent=? AND seq>? AND (?='' OR task=?) AND (? IS NULL OR run=?) ORDER BY seq LIMIT ?`, parent, cursor, member, member, run, run, limit+1)
	if err != nil {
		return ports.LifecyclePage{}, err
	}
	defer rows.Close()
	return record.CollectLifecyclePage(rows.Next, rows.Err, limit, "dag", parent, func() (entry ports.LifecycleEntry, err error) {
		var raw string
		var at float64
		if err = rows.Scan(&entry.Cursor, &entry.TaskID, &entry.RunID, &entry.Kind, &entry.State, &raw, &at); err != nil {
			return entry, err
		}
		entry.At = record.Time(at)
		entry.Facts, err = record.Decode[map[string]any](raw)
		return entry, err
	})
}

func (s *Controller) MigratedDAGHistory(ctx context.Context, parent, member ports.TaskID, run *ports.RunID, cursor int64, limit int) (out ports.LifecyclePage, available bool, err error) {
	if err = record.ValidateLifecyclePage(cursor, limit); err != nil {
		return
	}
	err = s.transaction(ctx, false, func(tx controllerTx) error {
		exists, err := migrationTableExists(ctx, tx.Tx, "lifecycle_parent")
		if err != nil || !exists {
			return err
		}
		err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM lifecycle_parent WHERE parent=?)", parent).Scan(&available)
		if err != nil || !available {
			return err
		}
		out, err = readParentLifecycle(ctx, tx.Tx, parent, member, run, cursor, limit)
		return err
	})
	return
}

func (s *Parents) IngressParent(ctx context.Context, id string) (out ports.TaskID, operation string, err error) {
	if !s.lifecycle {
		return out, "", nil
	}
	err = s.read(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT parent,COALESCE(json_extract(facts,'$.operation_id'),'') FROM lifecycle_parent WHERE kind='parent_admitted'
			AND json_extract(facts,'$.ingress_id')=? ORDER BY seq LIMIT 1`, id).Scan(&out, &operation)
	})
	if record.Is(err, ports.ErrNotFound) {
		err = nil
	}
	return
}
