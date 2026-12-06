package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

// OpenParentCleanupLocal accepts local schemas 6, 7, and 8 for retirement
// without migrating them. Cleanup uses the columns shared by these schemas.
func OpenParentCleanupLocal(ctx context.Context, path string, codec ports.ContractCodec, inspector ports.ProcessInspector) (*Local, error) {
	s, err := OpenLocal(ctx, path, codec, "local", false, inspector)
	if !record.Is(err, ports.ErrLocalSchemaMismatch) {
		return s, err
	}
	for _, legacy := range []int{7, notificationRollbackSchema} {
		db, err := open(ctx, path, legacy, ports.ErrLocalSchemaMismatch, false)
		if err == nil {
			return &Local{database: db, codec: codec, instance: "local", inspector: inspector}, nil
		}
		if !record.Is(err, ports.ErrLocalSchemaMismatch) {
			return nil, err
		}
	}
	return nil, record.Error(ports.ErrLocalSchemaMismatch)
}

// WithParentCleanupSchemas fences schema changes while retirement is updating
// its parent receipt and local task row across separate databases.
func WithParentCleanupSchemas(ctx context.Context, taskDB string, cleanup func() error) error {
	task, err := lock(ctx, taskDB+".maintenance.lock", false, false)
	if err != nil {
		return err
	}
	defer task.Release()
	parent, err := lock(ctx, filepath.Join(parentLocks(ParentPath(taskDB)), "schema.lock"), false, false)
	if err != nil {
		return err
	}
	defer parent.Release()
	return cleanup()
}

// WithParentWorktreeRemoval fences the current execution checkout against
// local run preparation. The parent journal already holds the prepared archive
// receipt. If SQLite settlement is lost, the verified receipt permits retry.
func (s *Local) WithParentWorktreeRemoval(ctx context.Context, expected ports.TaskRecord, path string, retained *ports.CleanupProduct, remove func() error) error {
	id := expected.Summary.Task.ID
	lease, err := s.worktreeLock(ctx, id)
	if err != nil {
		return err
	}
	defer lease.Release()
	return s.write(ctx, func(tx *sql.Tx) error {
		t, err := s.task(ctx, tx, id)
		if err != nil {
			return err
		}
		if !taskBindingMatches(t.Summary.Task, expected.Summary.Task) || t.Origin.Kind != "child_task" ||
			t.Revision != expected.Revision || t.Worktree == nil || t.Worktree.Path != path {
			return record.Error(ports.ErrBindingChanged)
		}
		if err = s.idle(ctx, tx, t); err != nil {
			return err
		}
		if t.removed {
			return remove()
		}
		if !t.present {
			return record.Error(ports.ErrCleanupBlocked)
		}
		var product any
		if t.Product != nil {
			if retained == nil || retained.Product != t.Product.ID || retained.Task != id ||
				t.Product.Run.RunID != "" && retained.Run != t.Product.Run.RunID || retained.Commit == "" {
				return record.Error(ports.ErrProductChanged)
			}
			doc, err := record.Decode[record.Object](string(t.Product.Document))
			if err != nil {
				return err
			}
			if err = doc.Set("retained_commit", retained.Commit); err != nil {
				return err
			}
			product, err = record.JSON(doc)
			if err != nil {
				return err
			}
		}
		if err = remove(); err != nil {
			return err
		}
		if err = affectedRow(tx, ctx, ports.ErrBusy, `UPDATE tasks SET worktree_state='removed',product_json=?,revision=revision+1
			WHERE id=? AND revision=? AND worktree_state='present'`, product, id, t.Revision); err != nil {
			return err
		}
		_, err = s.event(ctx, tx, id, t.active, "worktree_removed", map[string]any{"parent_cleanup": true})
		return err
	})
}
