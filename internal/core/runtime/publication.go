package runtime

import (
	"context"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/verification"
)

func publicationCandidate(run ports.RunBinding, wt ports.Worktree, saved ports.GitPublication) ports.GitCandidate {
	c := saved.Candidate
	c.Run = run
	c.Product.Run = run
	c.Product.Branch = strings.TrimPrefix(wt.Ref, "refs/heads/")
	return c
}

type nodePublicationFence func(context.Context, ports.RunBinding, ports.InputSnapshot, func(context.Context) (ports.GitPublication, error)) (ports.GitPublication, error)

// FinalizeNode runs the shared sealed-product path under the controller fence.
func (e *Executor) FinalizeNode(ctx context.Context, t ports.TaskRecord, node ports.NodeBinding, embedded bool, fence nodePublicationFence) error {
	if t.Origin.Kind != "cluster_host_git" || t.Worktree == nil || t.HostGit == nil || t.Product == nil || node.Instance == "" || fence == nil {
		return invalid(ports.ErrHostFinalizationPending)
	}
	path, err := WorktreeLockPath(e.StateRoot, t.Summary.Task.ID)
	if err != nil {
		return err
	}
	lease, err := e.Locks.Acquire(ctx, path, true)
	if err != nil {
		return err
	}
	defer lease.Release()
	run, err := e.Rows.Run(ctx, t.HostGit.Candidate.Run.RunID)
	if err != nil {
		return err
	}
	if run.Binding.Task.ID != t.Summary.Task.ID || run.State != ports.RunSettled || run.Child != nil {
		return invalid(ports.ErrBindingChanged)
	}
	wt := Worktree(*t.Worktree)
	wt.Task = run.Binding.Task
	run.Binding.Task.Node = &node
	if t.Spec.CheckFiles == nil || !embedded {
		wt.Task.Node = &node
	}
	r := execution{engine: e, task: t, binding: run.Binding, wt: wt}
	return r.publishFenced(ctx, fence)
}

func (r *execution) publish(ctx context.Context) error {
	return r.publishFenced(ctx, nil)
}

func (r *execution) publishFenced(ctx context.Context, fence nodePublicationFence) error {
	tx, ok := r.engine.Publication.(ports.LocalPublicationTx)
	if !ok {
		return invalid(ports.ErrUnsupportedCapability)
	}
	call, cancel := short(ctx)
	t, err := r.engine.Rows.Task(call, r.binding.Task.ID)
	cancel()
	if err != nil {
		return err
	}
	if t.Stop {
		return invalid(ports.ErrStopped)
	}
	if err := verification.RequireCheckFiles(ctx, r.engine.Products, r.wt, t.Spec); err != nil {
		return err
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
		// A host-only retry owns publication, while the product still identifies
		// the run that verified the bytes used to prepare the commit.
		verified := c
		if t.Product.Run.RunID != "" {
			verified.Run.RunID = t.Product.Run.RunID
			verified.Product.Run = verified.Run
		}
		prepare, cancelPrepare := context.WithTimeout(ctx, 30*time.Second)
		c, err = r.engine.Products.PrepareCommit(prepare, Worktree(r.wt), verified)
		cancelPrepare()
		c.Run, c.Product.Run = r.binding, r.binding
		if err != nil {
			return err
		}
	} else if c.Expected == "" {
		c.Expected = c.Product.Base
	}
	policyErr := r.engine.requirePolicy(ctx, ports.PolicyGitPublication, t, r.binding, c.Product.ID, c.Commit, c.Ref, t.Spec.PushEnabled())
	if policyErr != nil && (!t.Spec.PushEnabled() || !t.HostGit.PushPending) {
		return policyErr
	}
	timeout := 30 * time.Second
	if t.Spec.PushEnabled() {
		timeout = 90 * time.Second
	}
	call, cancel = context.WithTimeout(ctx, timeout)
	defer cancel()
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
		Notify: terminalNotice(t, r.binding.RunID, r.binding.Attempt, ports.NoticeCompletion, "")}
	effect := func(ctx context.Context) (ports.GitPublication, error) {
		if err := verification.RequireCheckFiles(ctx, r.engine.Products, r.wt, t.Spec); err != nil {
			return ports.GitPublication{}, err
		}
		var pub ports.GitPublication
		var err error
		if open.State == ports.EffectPrepared {
			pub, err = r.engine.Products.PublishRefCAS(ctx, c)
		} else {
			pub, err = r.engine.Products.ReconcileRef(ctx, c)
			// A witnessed task CAS can precede the primary branch CAS or checkout sync.
			if err == nil && pub.State == ports.EffectPrepared && pub.RefHead != nil && *pub.RefHead == c.Commit {
				pub, err = r.engine.Products.PublishRefCAS(ctx, c)
			}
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
	}
	settle := func(ctx context.Context) (ports.GitPublication, error) {
		if !t.Spec.PushEnabled() {
			return tx.PublishAndFinish(ctx, c, outcome, effect)
		}
		pushes, ok := r.engine.Publication.(ports.PublicationPushTx)
		git, gitOK := r.engine.Products.(ports.PublicationDelivery)
		if !ok || !gitOK {
			return ports.GitPublication{}, invalid(ports.ErrUnsupportedCapability)
		}
		observe := func(ctx context.Context, receipt *ports.LandingReceipt) (ports.GitPublication, error) {
			if err := r.observeProduct(ctx, c.Product); err != nil {
				return ports.GitPublication{}, err
			}
			return git.ObservePublicationLanding(ctx, c, receipt)
		}
		intent, start, revision, err := pushes.BeginPublicationPush(ctx, c, outcome, func(ctx context.Context, legacy ports.RunID) (ports.GitPublication, *ports.LandingPush, error) {
			if policyErr != nil {
				return ports.GitPublication{}, nil, policyErr
			}
			if err := verification.RequireCheckFiles(ctx, r.engine.Products, r.wt, t.Spec); err != nil {
				return ports.GitPublication{}, nil, err
			}
			local, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			fresh := open.State == ports.EffectPrepared
			pub, push, err := git.PreparePublicationPush(local, c, legacy, fresh)
			if err == nil && !fresh && legacy != "" && push == nil && pub.State == ports.EffectApplied {
				// A historical receipt proves the original send, while the
				// selected product must still match before SQLite settles it.
				pub, err = observe(local, pub.Landing)
			}
			return pub, push, err
		})
		if err != nil || intent.ID == "" {
			return ports.GitPublication{}, err
		}
		if start && policyErr != nil {
			return ports.GitPublication{}, policyErr
		}
		receipt, err := git.DeliverPublication(ctx, c, intent, start)
		if err != nil {
			return ports.GitPublication{}, err
		}
		outcome.ExpectedRevision = revision
		if receipt == nil {
			return ports.GitPublication{}, invalid(ports.ErrInvalidEvidence)
		}
		pub := ports.GitPublication{Candidate: c, Landing: receipt}
		if receipt.Push == "pushed" || receipt.Push == "observed" {
			// The task lease spans this observation and SQLite settlement.
			// Reading the full worktree does not need the SQLite writer.
			local, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			pub, err = observe(local, receipt)
			if err != nil {
				return ports.GitPublication{}, err
			}
		}
		return pub, r.engine.Publication.FinishPublication(ctx, pub, outcome)
	}
	if fence != nil {
		_, err = fence(call, r.binding, snap, settle)
	} else {
		_, err = settle(call)
	}
	return err
}
