package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// WithLocalLaunchFence serializes the short spawn boundary with parent STOP
// and all other parent writes through the existing BEGIN IMMEDIATE writer.
func (s *Parents) WithLocalLaunchFence(ctx context.Context, f ports.ParentFence, member ports.TaskID, start func(context.Context, ports.ParentSnapshot) error) error {
	if start == nil || f.ChildName == "" || f.ManifestSHA == nil || *f.ManifestSHA == "" {
		return record.Error(ports.ErrUsage)
	}
	if !taskIDPattern.MatchString(string(f.ParentID)) || !taskIDPattern.MatchString(string(member)) {
		return record.Error(ports.ErrInvalidID)
	}
	if f.Owner != "" || f.Fence != 0 {
		return record.Error(ports.ErrForbidden)
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// database/sql rolls back when the BeginTx context is canceled. Keep the
	// transaction until start returns, even if its caller cancels during spawn.
	var startErr error
	err := s.write(context.WithoutCancel(ctx), func(tx *sql.Tx) error {
		p, err := s.parent(ctx, tx, f.ParentID)
		if err != nil {
			return err
		}
		if p.Mirror || p.Backend != "local" {
			return record.Error(ports.ErrForbidden)
		}
		if p.Stop {
			return record.Error(ports.ErrStopped)
		}
		if p.Epoch != f.ControlEpoch || p.Status == "completed" || p.Status == "stopped" || p.Status == "notifying" {
			return record.Error(ports.ErrStaleRequest)
		}
		ch, err := p.Child(f.ChildName)
		if err != nil {
			return err
		}
		if ch.Task.ID != member || ch.Generation != f.Generation || !record.Equal(ch.RunID, f.RunID) ||
			(ch.State != "launching" && ch.State != "resuming") || ch.Manifest == nil || ch.Manifest.Base == "" {
			return record.Error(ports.ErrBindingChanged)
		}
		canonical, err := s.codec.CanonicalJSON(ch.Manifest.Document)
		if err != nil {
			return err
		}
		if record.Digest(canonical) != *f.ManifestSHA {
			return record.Error(ports.ErrBindingChanged)
		}
		var parent ports.TaskID
		err = tx.QueryRowContext(ctx, "SELECT workflow_id FROM workflow_tasks WHERE task_id=?", member).Scan(&parent)
		if errors.Is(err, sql.ErrNoRows) || err == nil && parent != f.ParentID {
			return record.Error(ports.ErrBindingChanged)
		}
		if err != nil {
			return err
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		startErr = start(ctx, p.ParentSnapshot)
		return startErr
	})
	if startErr != nil {
		return startErr
	}
	return err
}

// WithLocalDecisionFence holds the local DAG stable while a child decision
// is recorded in the task store.
func (s *Parents) WithLocalDecisionFence(ctx context.Context, f ports.ParentFence, member ports.TaskID, operation ports.Operation, decide func(context.Context, ports.ChildSnapshot) error) error {
	if operation != ports.OpAnswer && operation != ports.OpRecover {
		return record.Error(ports.ErrUnsupportedCapability)
	}
	lease, err := s.AcquireParentLease(ctx, f.ParentID, true)
	if err != nil {
		return err
	}
	defer lease.Release()
	// Keep the parent writer until the decision is durable in the separate
	// task database, including when the caller cancels during the callback.
	return s.write(context.WithoutCancel(ctx), func(tx *sql.Tx) error {
		p, err := s.parent(ctx, tx, f.ParentID)
		if err != nil {
			return err
		}
		if p.Mirror || p.Backend != "local" {
			return record.Error(ports.ErrForbidden)
		}
		ch, err := p.Child(f.ChildName)
		if err != nil {
			return err
		}
		if p.Epoch != f.ControlEpoch || p.Status == "completed" || p.Status == "notifying" ||
			ch.Task.ID != member || ch.Generation != f.Generation || f.RunID == nil || !record.Equal(ch.RunID, f.RunID) ||
			ch.State == "invalidated" || ch.State == "resetting" {
			return record.Error(ports.ErrStaleRequest)
		}
		if ch.State == "invalidating" {
			// Older schedulers persist CLEANUP_BLOCKED without a pending flag.
			// RecordRecovery verifies the live STOP and dispatch in the task DB.
			node, err := record.Decode[record.Object](string(ch.Document))
			if err != nil {
				return err
			}
			cascaded := !p.Stop && (p.Status == "running" || p.Status == "reconciling") &&
				record.Get[ports.ErrorCode](node, "error") == ports.ErrCleanupBlocked
			if operation != ports.OpRecover || !(cascaded || (p.Stop && p.Status == "stopping")) {
				return record.Error(ports.ErrStaleRequest)
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return decide(ctx, ch)
	})
}
