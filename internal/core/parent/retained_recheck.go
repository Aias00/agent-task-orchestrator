package parent

import (
	"context"
	"encoding/json"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// RevalidateRetainedLocal restores only an invalidated member's original pin.
// Unlike observeCurrent, a failed probe must leave the entire DAG unchanged.
func (e *Engine) RevalidateRetainedLocal(ctx context.Context, f ports.ParentFence, target ports.RetainedProductTarget) error {
	lease, err := e.LocalLeases.AcquireParentLease(ctx, f.ParentID, true)
	if err != nil {
		return err
	}
	defer lease.Release()
	c, err := e.checkpoint(ctx, f.ParentID, nil)
	if err != nil {
		return err
	}
	p, ch := c.snapshot, c.child(f.ChildName)
	var reason ports.ErrorCode
	if p.Stop || p.Status != "blocked" || f.ChildName == Final ||
		ch.State != "invalidated" || json.Unmarshal(c.nodes[f.ChildName]["error"], &reason) != nil || reason != ports.ErrProductChanged {
		return contract.Error(ports.ErrNotResumable, &f.ParentID)
	}
	if c.hasCurrentCleanup() {
		return contract.Error(ports.ErrCleanupBlocked, &f.ParentID)
	}
	if p.Epoch != f.ControlEpoch || ch.Generation != f.Generation || ch.Task.ID != target.ChildTaskID ||
		!equalRun(ch.RunID, target.RunID) || !ports.Equal(ch.RunID, f.RunID) || ch.Artifact == nil ||
		ch.Artifact.ProductID != target.ProductID {
		return contract.Error(ports.ErrStaleRequest, &ch.Task.ID)
	}
	if err := e.verifyRetainedAncestors(ctx, c, f.ChildName); err != nil {
		return err
	}
	if err := e.verifyRetainedMember(ctx, c, f.ChildName); err != nil {
		return err
	}
	node := c.nodes[f.ChildName]
	var history []json.RawMessage
	if raw := node["retained_rechecks"]; len(raw) > 0 && json.Unmarshal(raw, &history) != nil {
		return contract.Error(ports.ErrStateCorrupt, &ch.Task.ID)
	}
	entry, err := json.Marshal(map[string]any{
		"at": time.Now().UTC(), "previous_state": ch.State, "previous_at": node["state_at"], "previous_error": node["error"],
		"artifact": node["artifact"], "manifest_sha256": ch.Manifest.Digest, "control_epoch": p.Epoch,
	})
	if err != nil {
		return err
	}
	if err := node.Set("retained_rechecks", append(history, json.RawMessage(entry))); err != nil {
		return err
	}
	c.set(f.ChildName, "passed", "")
	return c.save(ctx, e.Authority, false)
}

func (e *Engine) verifyRetainedMember(ctx context.Context, c *checkpoint, name string) error {
	ch := c.child(name)
	var pin struct {
		Product  ports.ProductID `json:"observed_product_id"`
		Attempt  *ports.Attempt  `json:"pinned_attempt"`
		Revision *ports.Revision `json:"input_revision"`
		Input    *ports.SHA256   `json:"input_material_sha256"`
	}
	if ch.Artifact == nil || !artifactMatches(ch, *ch.Artifact) || ch.Manifest == nil || ch.Manifest.Base == "" ||
		json.Unmarshal(ch.Document, &pin) != nil || pin.Product != ch.Artifact.ProductID {
		return contract.Error(ports.ErrInvalidEvidence, &ch.Task.ID)
	}
	for _, key := range []string{"changed_artifact", "snapshot_difference"} {
		if raw := c.nodes[name][key]; len(raw) > 0 && string(raw) != "null" {
			return contract.Error(ports.ErrProductChanged, &ch.Task.ID)
		}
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
	if !reportBinds(ex, r) || r.Run.State != ports.RunSettled || r.Run.FinishedAt == nil || r.Run.Child != nil {
		return contract.Error(ports.ErrBindingChanged, &ch.Task.ID)
	}
	if r.State != "verified" {
		var reason ports.ErrorCode
		if json.Unmarshal(reportFields(r)["error"], &reason) != nil || reason == "" {
			reason = ports.ErrChecksRequired
		}
		return contract.Error(reason, &ch.Task.ID)
	}
	if err = verifyProduct(ex, r); err != nil {
		return err
	}
	if pin.Attempt != nil && *pin.Attempt != r.Run.Binding.Attempt {
		return contract.Error(ports.ErrBindingChanged, &ch.Task.ID)
	}
	if r.Product.ID != ch.Artifact.ProductID || !ports.Equal(r.Product.InputRevision, pin.Revision) ||
		!ports.Equal(r.Product.InputSHA256, pin.Input) {
		return contract.Error(ports.ErrProductChanged, &ch.Task.ID)
	}
	if len(manualCriteria(ex.Frozen)) > 0 && !accepts(ch, *ch.Artifact, ex.Manifest) {
		return contract.Error(ports.ErrChecksRequired, &ch.Task.ID)
	}
	exported, err := e.Backend.ExportChild(ctx, ex)
	if err != nil {
		return err
	}
	if !artifactMatches(ch, exported) || !sameArtifact(*ch.Artifact, exported) || (r.Product.Tree != nil && *r.Product.Tree != exported.Tree) {
		return contract.Error(ports.ErrProductChanged, &ch.Task.ID)
	}
	return nil
}

func (e *Engine) verifyRetainedAncestors(ctx context.Context, c *checkpoint, target string) error {
	// Walk the dependency closure in the frozen topological order. Other
	// branches, downstream checkpoints and the final gate are never advanced.
	needed := map[string]bool{target: true}
	for i := len(c.order) - 1; i >= 0; i-- {
		name := c.order[i]
		if occupies(c.child(name).State) {
			return contract.Error(ports.ErrBusy, &c.snapshot.Task.ID)
		}
		if needed[name] {
			for _, dep := range c.definitions[name].DependsOn {
				needed[dep] = true
			}
		}
	}
	for _, name := range c.order {
		if name == target || !needed[name] {
			continue
		}
		if c.child(name).State != "passed" {
			return contract.Error(ports.ErrChecksRequired, &c.snapshot.Task.ID)
		}
		if err := e.verifyRetainedMember(ctx, c, name); err != nil {
			return err
		}
	}
	return nil
}
