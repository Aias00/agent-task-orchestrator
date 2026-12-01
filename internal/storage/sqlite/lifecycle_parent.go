package sqlite

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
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
	for _, e := range entries {
		facts, err := record.JSON(e.Facts)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO lifecycle_parent(parent,task,run,kind,state,facts,at) VALUES(?,?,?,?,?,?,?)`,
			id, e.TaskID, e.RunID, e.Kind, e.State, facts, record.Now()); err != nil {
			return err
		}
	}
	return nil
}

func (s *Parents) LifecycleParent(ctx context.Context, parent, member ports.TaskID, run *ports.RunID, cursor int64, limit int) (out ports.LifecyclePage, err error) {
	if cursor < 0 || limit < 1 || limit > 100 {
		return out, record.Error(ports.ErrUsage)
	}
	if !s.lifecycle {
		return out, record.Error(ports.ErrUnsupportedCapability)
	}
	out.Entries = []ports.LifecycleEntry{}
	err = s.read(ctx, func(tx *sql.Tx) error {
		rows, e := tx.QueryContext(ctx, `SELECT seq,task,run,kind,state,facts,at FROM lifecycle_parent
			WHERE parent=? AND seq>? AND (?='' OR task=?) AND (? IS NULL OR run=?) ORDER BY seq LIMIT ?`, parent, cursor, member, member, run, run, limit+1)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var entry ports.LifecycleEntry
			var raw string
			var at float64
			if e := rows.Scan(&entry.Cursor, &entry.TaskID, &entry.RunID, &entry.Kind, &entry.State, &raw, &at); e != nil {
				return e
			}
			if len(out.Entries) == limit {
				next := out.Entries[limit-1].Cursor
				out.Next = &next
				break
			}
			entry.EventID = fmt.Sprintf("dag:%s:%d", parent, entry.Cursor)
			entry.At = record.Time(at)
			entry.Facts, e = record.Decode[map[string]any](raw)
			if e != nil {
				return e
			}
			out.Entries = append(out.Entries, entry)
		}
		return rows.Err()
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
