package parent

import (
	"context"
	"encoding/json"
	"path/filepath"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

// A stopped checkout is not an accepted product. Keep its snapshot only as
// a launch precondition, never as a dependency pin or a verification result.
type worktreeResume struct {
	Run        ports.RunID      `json:"run_id"`
	Generation ports.Generation `json:"generation"`
	Manifest   ports.SHA256     `json:"manifest_sha256"`
	Snapshot   ports.ProductID  `json:"snapshot_id"`
	At         time.Time        `json:"at"`
}

func (e *Engine) resumeWorktree(ctx context.Context, c *checkpoint, ctl Control) error {
	f, p := ctl.Fence, c.snapshot
	name := f.ChildName
	ch := c.child(name)
	bad := contract.Error(ports.ErrNotResumable, &ch.Task.ID)
	backend, ok := e.Backend.(interface {
		stoppedCheckout(context.Context, ports.ChildExecution) (ports.TaskRecord, ports.ProductID, error)
	})
	if !ok || c.lease != nil || ctl.Automatic || ctl.LocalRequest == nil || ch.Task.Node != nil || ch.Task.Kind != ports.ChildTask ||
		p.Status != "blocked" || !task.ParentProductChanged(p, ch) || ch.Artifact != nil || ch.Manifest == nil || ch.Manifest.Base == "" {
		return bad
	}
	if c.hasCurrentCleanup() {
		return contract.Error(ports.ErrCleanupBlocked, &p.Task.ID)
	}
	if f.ParentID != p.Task.ID || f.ControlEpoch != p.Epoch || f.Generation != ch.Generation || !equalRun(ch.RunID, ctl.ReuseWorktree) {
		return contract.Error(ports.ErrStaleRequest, &ch.Task.ID)
	}
	if err := e.verifyRetainedAncestors(ctx, c, name); err != nil {
		return err
	}
	plan, err := c.plan(name)
	if err != nil {
		return err
	}
	if !samePlan(*ch.Manifest, plan) {
		return contract.Error(ports.ErrBindingChanged, &ch.Task.ID)
	}
	ex, err := c.execution(name)
	if err != nil {
		return err
	}
	r, err := e.Backend.QueryChild(ctx, ex)
	if err != nil {
		return err
	}
	if r.State != "stopped" || !reportBinds(ex, r) || r.Run.Binding.RunID != ctl.ReuseWorktree || !r.Run.Stop ||
		r.Run.State != ports.RunSettled || r.Run.FinishedAt == nil || r.Run.Child != nil || r.Product != nil {
		return bad
	}
	_, snapshot, err := backend.stoppedCheckout(ctx, ex)
	if err != nil {
		return err
	}
	// Only release untouched descendants of this invalidation. A materialized
	// downstream run requires its own reconciliation, even for the final gate.
	var source struct {
		Root string `json:"invalidated_by"`
	}
	if json.Unmarshal(ch.Document, &source) != nil {
		return bad
	}
	for _, n := range c.descendants(name) {
		if n == name {
			continue
		}
		d := c.child(n)
		var prior struct {
			Root    string            `json:"invalidated_by"`
			Reason  ports.ErrorCode   `json:"error"`
			History []json.RawMessage `json:"history"`
		}
		if d.RunID != nil || d.Manifest != nil || d.Artifact != nil || d.Approval != nil || json.Unmarshal(d.Document, &prior) != nil || len(prior.History) > 0 {
			return bad
		}
		if d.State == "pending" {
			continue
		}
		if d.State != "invalidated" || prior.Reason != ports.ErrProductChanged || prior.Root != source.Root {
			return bad
		}
		delete(c.nodes[n], "invalidated_by")
		c.set(n, "pending", "")
	}
	node := c.nodes[name]
	pin := worktreeResume{ctl.ReuseWorktree, ch.Generation, ch.Manifest.Digest, snapshot, time.Now().UTC()}
	if err = node.Set("worktree_resume", pin); err != nil {
		return err
	}
	if err = node.Set("resume_from", ctl.ReuseWorktree); err != nil {
		return err
	}
	for _, k := range []string{"launch_attempts", "retry_kind", "checks_only", "invalidated_by", "dependency_hold"} {
		delete(node, k)
	}
	c.set(name, "retry_pending", "")
	c.status("queued", nil)
	return nil
}

// Never invoke checkout creation or generation replacement on this path.
func (b LocalBackend) stoppedCheckout(ctx context.Context, ex ports.ChildExecution) (ports.TaskRecord, ports.ProductID, error) {
	ch := ex.Child
	t, err := b.Store.Task(ctx, ch.Task.ID)
	if err != nil {
		return t, "", err
	}
	bad := contract.Error(ports.ErrBindingChanged, &ch.Task.ID)
	if !t.Stop || t.Summary.State != "stopped" || t.Origin.Kind != "child_task" || t.Product != nil || t.WorktreeState != "present" ||
		t.Worktree == nil || filepath.Base(t.Worktree.Path) != string(generationCheckout(ex, ch.Generation)) ||
		t.Spec.Digest != ex.Frozen.Digest || t.Spec.Base != ex.Manifest.Base || t.Spec.Repo.Key != ex.Frozen.Repo.Key || t.Spec.Repo.Root != ex.Frozen.Repo.Root {
		return t, "", bad
	}
	active, err := b.Store.ActiveRunID(ctx, ch.Task.ID)
	if err != nil {
		return t, "", err
	}
	if active == nil || !ports.Equal(active, ch.RunID) {
		return t, "", bad
	}
	t.Summary.Task = ch.Task
	if err = b.Store.VerifyChildManifest(ctx, t, ex.Manifest); err != nil {
		return t, "", err
	}
	wt, err := b.Git.Verify(ctx, childWorktree(ex, t))
	if err != nil {
		return t, "", err
	}
	if wt.Head == nil || *wt.Head != ex.Manifest.Base {
		return t, "", bad
	}
	current, err := b.Git.Snapshot(ctx, wt)
	if err != nil {
		return t, "", err
	}
	if !contract.ValidProduct(current.ID) {
		return t, "", bad
	}
	return t, current.ID, nil
}
