package sqlite

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

const lifecycleNodeDDL = `
CREATE TABLE IF NOT EXISTS lifecycle_commands (
 seq INTEGER PRIMARY KEY AUTOINCREMENT, task TEXT NOT NULL, run TEXT, command TEXT NOT NULL,
 kind TEXT NOT NULL, state TEXT NOT NULL, epoch INTEGER NOT NULL, version INTEGER NOT NULL, at REAL NOT NULL,
 UNIQUE(command,state)
);
CREATE INDEX IF NOT EXISTS lifecycle_commands_task ON lifecycle_commands(task,seq);`

func (n *Node) EnsureLifecycle(ctx context.Context) error {
	if err := n.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, lifecycleNodeDDL)
		return err
	}); err != nil {
		return err
	}
	n.lifecycle = true
	return nil
}

func (n *Node) traceCommand(ctx context.Context, tx *sql.Tx, j ports.JournalEntry, run *ports.RunID, state string) error {
	if !n.lifecycle {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO lifecycle_commands(task,run,command,kind,state,epoch,version,at)
		VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(command,state) DO NOTHING`,
		j.Fence.TaskID, run, j.Command.ID, j.Command.Kind, state, j.Fence.Epoch, j.Fence.Version, record.Now())
	return err
}

func (n *Node) LifecycleCommandEvents(ctx context.Context, stream ports.LifecycleStream, limit int) (out ports.LifecycleNodePage, err error) {
	if !n.lifecycle {
		return out, record.Error(ports.ErrUnsupportedCapability)
	}
	if limit < 1 || limit > 100 || stream.Cursor < 0 {
		return out, record.Error(ports.ErrUsage)
	}
	err = n.read(ctx, func(tx *sql.Tx) error {
		node, e := nodeBinding(ctx, tx)
		if e != nil {
			return e
		}
		if node != stream.Node {
			return record.Error(ports.ErrNodeIdentityMismatch)
		}
		id := stream.TaskID
		if e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM commands WHERE task_id=?),
			EXISTS(SELECT 1 FROM commands WHERE task_id=? AND state IN ('reserved','launching'))`, id, id).Scan(&out.Present, &out.Unresolved); e != nil {
			return e
		}
		out.Idle = out.Present && !out.Unresolved
		rows, e := tx.QueryContext(ctx, `SELECT seq,run,command,kind,state,epoch,version,at FROM lifecycle_commands
			WHERE task=? AND seq>? ORDER BY seq LIMIT ?`, id, stream.Cursor, limit+1)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			if len(out.Entries) == limit {
				next := out.Entries[limit-1].Cursor
				out.Next = &next
				break
			}
			var entry ports.LifecycleEntry
			var kind ports.CommandKind
			var epoch ports.Epoch
			var version int64
			var at float64
			if e = rows.Scan(&entry.Cursor, &entry.RunID, &entry.CommandID, &kind, &entry.State, &epoch, &version, &at); e != nil {
				return e
			}
			entry.TaskID, entry.At = stream.LocalTask, record.Time(at)
			entry.Kind = "node_command"
			entry.EventID = fmt.Sprintf("journal:%s:%d", stream.LocalTask, entry.Cursor)
			entry.Facts = map[string]any{"operation": kind, "lease_epoch": epoch, "control_version": version}
			out.Entries = append(out.Entries, entry)
		}
		return rows.Err()
	})
	return
}
