package runtime

import (
	"context"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func (r *execution) publish(ctx context.Context) error {
	if r.engine.Publication == nil || r.engine.Fence == nil {
		return invalid(ports.ErrUnsupportedCapability)
	}
	call, cancel := short(ctx)
	defer cancel()
	t, err := r.engine.Rows.Task(call, r.binding.Task.ID)
	if err != nil {
		return err
	}
	if t.Stop {
		return invalid(ports.ErrStopped)
	}
	if t.HostGit == nil || t.Product == nil || t.HostGit.Candidate.Run.RunID != r.binding.RunID {
		// The settlement fence may instead have recorded input_pending.
		if t.Summary.Blocker != nil && *t.Summary.Blocker == ports.ErrInputPending {
			return nil
		}
		return invalid(ports.ErrBindingChanged)
	}
	snap := ports.InputSnapshot{}
	if t.Product.InputRevision != nil && t.Product.InputSHA256 != nil {
		snap.Revision, snap.Digest = *t.Product.InputRevision, *t.Product.InputSHA256
	}
	c := t.HostGit.Candidate
	c.Run = r.binding
	c.Product = *t.Product
	c.Product.Run = r.binding
	wt := r.wt
	// Git's worktree identity uses the task branch name. The candidate ref
	// itself remains a full refs/heads path for the compare-and-swap.
	wt.Ref = strings.TrimPrefix(wt.Ref, "refs/heads/")
	c.Product.Branch = wt.Ref
	if c.Commit == "" {
		c, err = r.engine.Products.PrepareCommit(call, wt, c)
		if err != nil {
			return err
		}
	}
	open, err := r.engine.Publication.OpenPublication(call, c, snap)
	if err != nil {
		return err
	}
	// Only this explicitly authorized owner can enter the fence. For a
	// historical candidate, observe the ref first and use the original CAS
	// only when the ref remains at the expected old OID.
	pub, err := r.engine.Fence.WithPublicationFence(call, c, snap, func(ctx context.Context) (ports.GitPublication, error) {
		if open.State == ports.EffectUnknown {
			existing, err := r.engine.Products.ReconcileRef(ctx, c)
			if existing.State == ports.EffectRejected {
				return existing, nil
			}
			if err != nil || (existing.State != ports.EffectPrepared && existing.State != ports.EffectApplied) {
				return existing, err
			}
		}
		updated, err := r.engine.Products.PublishRefCAS(ctx, c)
		if updated.State == ports.EffectRejected {
			return updated, nil
		}
		return updated, err
	})
	if err != nil {
		return err
	}
	if pub.State != ports.EffectApplied && pub.State != ports.EffectRejected {
		return invalid(ports.ErrRequestUnresolved)
	}
	latest, err := r.engine.Rows.Task(call, r.binding.Task.ID)
	if err != nil {
		return err
	}
	return r.engine.Publication.FinishPublication(call, pub, ports.RunOutcome{Run: r.binding, ExpectedRevision: latest.Revision,
		ExpectedInputs: snap, Stage: []byte(`{"stage_id":"host_finalization","steps":[]}`),
		Notify: terminalNotice(t, r.binding.RunID, ports.NoticeCompletion, "")})
}
