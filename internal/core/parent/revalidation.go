package parent

import (
	"context"
	"encoding/json"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// A failed observation is not permission to withdraw a pinned product.
// Keep the first cause across driver restarts, independently of worker budgets.
type revalidation struct {
	First      ports.ErrorCode   `json:"first_error"`
	Step       string            `json:"first_step"`
	Since      time.Time         `json:"since"`
	Last       ports.ErrorCode   `json:"last_error"`
	LastStep   string            `json:"last_step"`
	Failures   int               `json:"failures"`
	Next       *time.Time        `json:"next,omitempty"`
	Run        *ports.RunID      `json:"run_id,omitempty"`
	Generation *ports.Generation `json:"generation,omitempty"`
	Product    ports.ProductID   `json:"product_id,omitempty"`
}

func retryableRead(reason ports.ErrorCode) bool {
	switch reason {
	case ports.ErrBusy, ports.ErrNodeTimeout, ports.ErrNodeUnavailable, ports.ErrClusterUnavailable:
		return true
	}
	return false
}

func (e *Engine) unconfirmed(ctx context.Context, c *checkpoint, name, step string, reason ports.ErrorCode) (bool, error) {
	if reason == "" {
		reason = ports.ErrInvalidEvidence
	}
	if reason == ports.ErrLeaseLost {
		return false, contract.Error(reason, &c.snapshot.Task.ID)
	}
	n := c.nodes[name]
	now := time.Now().UTC()
	var failure revalidation
	if raw := n["revalidation"]; len(raw) > 0 && json.Unmarshal(raw, &failure) != nil {
		return false, contract.Error(ports.ErrStateCorrupt, &c.snapshot.Task.ID)
	}
	if failure.Failures == 0 {
		failure = revalidation{First: reason, Step: step, Since: now}
	}
	child := c.child(name)
	if child.Artifact != nil {
		failure.Run, failure.Generation, failure.Product = child.RunID, &child.Generation, child.Artifact.ProductID
	}
	failure.Failures++
	failure.Last, failure.LastStep, failure.Next = reason, step, nil
	// Use the frozen task's existing transport limit and backoff. This
	// counter never spends worker attempts or review rounds.
	if retryableRead(reason) && failure.Failures < c.definitions[name].Spec.Contract.MaxAttempts {
		next := now.Add(min(30*time.Second, time.Second<<min(failure.Failures, 5)))
		failure.Next = &next
	}
	if err := n.Set("revalidation", failure); err != nil {
		return false, err
	}
	// A legacy backend can return PRODUCT_CHANGED for any failed export.
	// Preserve that raw code in the audit record, never as a change verdict.
	if reason == ports.ErrProductChanged {
		reason = ports.ErrInvalidEvidence
	}
	c.set(name, "blocked", reason)
	return false, c.save(ctx, e.Authority, false)
}

// A comparison is only meaningful inside the verified execution binding.
// The existing report document travels unchanged over the cluster RPC.
type snapshotDifference struct {
	Expected ports.ProductID `json:"expected"`
	Actual   ports.ProductID `json:"actual"`
	Base     ports.GitOID    `json:"base"`
	Attempt  ports.Attempt   `json:"attempt"`
}

func (d snapshotDifference) confirms(ex ports.ChildExecution, r ports.ChildReport) bool {
	pin := ex.Child.Artifact
	return pin != nil && artifactMatches(ex.Child, *pin) && reportBinds(ex, r) &&
		r.State == "blocked" && r.Run.State == ports.RunSettled && !r.Run.Stop && r.Run.FinishedAt != nil &&
		d.Base == ex.Frozen.Base && d.Attempt == r.Run.Binding.Attempt &&
		d.Expected == pin.ProductID && contract.ValidProduct(d.Actual) && d.Expected != d.Actual
}

func (c *checkpoint) dependenciesCurrent(name string, verified map[string]bool) bool {
	for _, dep := range c.definitions[name].DependsOn {
		if !verified[dep] || c.child(dep).State != "passed" {
			return false
		}
	}
	return true
}
