package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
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
