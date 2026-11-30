package runtime

import (
	"context"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func publicationCandidate(run ports.RunBinding, wt ports.Worktree, saved ports.GitPublication) ports.GitCandidate {
	c := saved.Candidate
	c.Run = run
	c.Product.Run = run
	c.Product.Branch = strings.TrimPrefix(wt.Ref, "refs/heads/")
	return c
}

func (r *execution) publish(ctx context.Context) error {
	tx, ok := r.engine.Publication.(ports.LocalPublicationTx)
	if !ok {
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
		if t.Summary.Blocker != nil && *t.Summary.Blocker == ports.ErrInputPending {
			return nil
		}
		return invalid(ports.ErrBindingChanged)
	}
	snap := ports.InputSnapshot{}
	if t.Product.InputRevision != nil && t.Product.InputSHA256 != nil {
		snap.Revision, snap.Digest = *t.Product.InputRevision, *t.Product.InputSHA256
	}
	c := publicationCandidate(r.binding, r.wt, *t.HostGit)
	if c.Commit == "" {
		c, err = r.engine.Products.PrepareCommit(call, Worktree(r.wt), c)
		if err != nil {
			return err
		}
	} else if c.Expected == "" {
		c.Expected = c.Product.Base
	}
	open, err := r.engine.Publication.OpenPublication(call, c, snap)
	if err != nil {
		return err
	}
	if open.State != ports.EffectPrepared && open.State != ports.EffectUnknown {
		return invalid(ports.ErrInvalidEvidence)
	}
	revision := t.Revision
	if open.State == ports.EffectPrepared {
		revision++
	}
	outcome := ports.RunOutcome{Run: r.binding, ExpectedRevision: revision, ExpectedInputs: snap,
		Stage:  []byte(`{"stage_id":"host_finalization","steps":[]}`),
		Notify: terminalNotice(t, r.binding.RunID, ports.NoticeCompletion, "")}
	_, err = tx.PublishAndFinish(call, c, outcome, func(ctx context.Context) (ports.GitPublication, error) {
		var pub ports.GitPublication
		var err error
		if open.State == ports.EffectPrepared {
			pub, err = r.engine.Products.PublishRefCAS(ctx, c)
		} else {
			pub, err = r.engine.Products.ReconcileRef(ctx, c)
			if err == nil && pub.State == ports.EffectApplied {
				err = r.observeProduct(ctx, c.Product)
			}
		}
		if pub.State == ports.EffectRejected {
			return pub, nil
		}
		if err == nil && pub.State != ports.EffectApplied {
			err = invalid(ports.ErrRequestUnresolved)
		}
		return pub, err
	})
	return err
}
