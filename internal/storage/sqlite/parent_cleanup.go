package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

// VerifyCleanupAdmission matches a historical checkout and manifest to the
// durable admission for that generation, without depending on the active row.
func (s *Local) VerifyCleanupAdmission(ctx context.Context, task ports.TaskRecord, manifest ports.IntegrationManifest) error {
	return s.read(ctx, func(tx *sql.Tx) error {
		return s.verifyChildManifest(ctx, tx, task, manifest)
	})
}

func (s *Local) ParentCleanupRunKnown(ctx context.Context, task ports.TaskID, run *ports.RunID) (known bool, err error) {
	err = s.read(ctx, func(tx *sql.Tx) error {
		unknown, err := archiveRunUnknown(ctx, tx, task, run, false)
		known = err == nil && !unknown
		return err
	})
	return known, err
}

// ParentCleanupArchive reads the completed archive receipt and checks pending
// effects specifically for cleanup of other checkouts belonging to this member.
func (s *Local) ParentCleanupArchive(ctx context.Context, expected ports.TaskRecord, ex ports.ChildExecution) (out ports.ArchiveLocation, err error) {
	id := expected.Summary.Task.ID
	err = s.read(ctx, func(tx *sql.Tx) error {
		t, err := s.task(ctx, tx, id)
		if err != nil {
			return err
		}
		if t.Revision != expected.Revision || t.WorktreeState != "archived" || t.Worktree == nil || t.Stop || t.active == nil || ex.Authority == nil {
			return record.Error(ports.ErrBindingChanged)
		}
		checkout := ports.TaskID(filepath.Base(t.Worktree.Path))
		_, binding, err := s.archiveTaskBinding(ctx, tx, t, &archiveMember{
			Parent: ex.Parent, Epoch: ex.Authority.Epoch, Snapshot: ex.Child, Frozen: ex.Frozen, Checkout: checkout,
		})
		if err != nil {
			return err
		}
		saved, event, err := readArchive(ctx, tx, id)
		if err != nil {
			return err
		}
		if event != ports.WorktreeArchivedEvent || !sameArchiveBinding(saved.Binding, binding) ||
			saved.Revision < 2 || saved.Revision > t.Revision || saved.EndedRun != nil || saved.Evidence != "" ||
			!contract.ValidOID(saved.Location.Head) {
			return record.Error(ports.ErrInvalidEvidence)
		}
		var intent bool
		prepared := saved
		prepared.Revision--
		raw, err := record.JSON(prepared)
		if err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `WITH archive_events AS (
			SELECT run_id,kind,detail_json FROM events WHERE task_id=?1 AND kind IN (?3,?5,?6,?7)
			ORDER BY id DESC LIMIT 2
		)
		SELECT COALESCE((SELECT run_id=?2 AND kind=?5 FROM archive_events LIMIT 1),0)
			AND COALESCE((SELECT run_id=?2 AND kind=?3 AND detail_json=?4 FROM archive_events LIMIT 1 OFFSET 1),0)`,
			id, *t.active, ports.WorktreeArchiveIntentEvent, raw, ports.WorktreeArchivedEvent,
			ports.WorktreeRestoreIntentEvent, ports.WorktreeRestoredEvent).Scan(&intent); err != nil {
			return err
		}
		if !intent {
			return record.Error(ports.ErrInvalidEvidence)
		}
		// This copy is only used by this maintenance read. Runtime admission
		// still rejects an archived checkout.
		t.WorktreeState = ""
		if err := s.idle(ctx, tx, t); err != nil {
			return err
		}
		out = saved.Location
		return nil
	})
	return out, err
}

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

// WithParentRelatedWorktreeRemoval fences a historical or integration
// checkout against preparation on the currently admitted member row.
func (s *Local) WithParentRelatedWorktreeRemoval(ctx context.Context, expected ports.TaskRecord, remove func() error) error {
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
		if t.Revision != expected.Revision || t.WorktreeState != expected.WorktreeState ||
			!taskBindingMatches(t.Summary.Task, expected.Summary.Task) || t.Spec.Digest != expected.Spec.Digest ||
			t.Worktree == nil || expected.Worktree == nil || t.Worktree.Path != expected.Worktree.Path ||
			t.Worktree.Ref != expected.Worktree.Ref || t.Worktree.Base != expected.Worktree.Base ||
			t.Origin.Kind != "child_task" || t.Stop || t.Summary.State != "completed" {
			return record.Error(ports.ErrBindingChanged)
		}
		if t.WorktreeState == "archived" {
			t.WorktreeState = ""
		}
		if err := s.idle(ctx, tx, t); err != nil {
			return err
		}
		return remove()
	})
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
