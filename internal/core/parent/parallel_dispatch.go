package parent

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// ParallelDispatchDecision describes one observation, before a tentative
// reservation. Ready includes candidates waiting for their own placement.
// Refresh the sample after attempting Next, as slot bounds can overlap.
type ParallelDispatchDecision struct {
	GraphLimit int
	Occupied   int
	Ready      []ParallelCandidate
	Next       string
}

// ParallelCandidate reports scope hints and the limits at one placement.
// Overlap hints are computed only for ranked candidates. Candidates with
// zero additional slots skip scope comparisons and keep both overlaps false.
type ParallelCandidate struct {
	parallelReadyChild
	Resources ParallelResourceDecision
}

// DecideParallelDispatch explains auto admission without querying workers,
// taking a lease or changing the snapshot. Pass only observations verified
// against this checkpoint. A nil verified map leaves dependencies unobserved.
func DecideParallelDispatch(p ports.ParentSnapshot, verified map[string]bool, signals ParallelResources, now time.Time) (ParallelDispatchDecision, error) {
	if !p.Definition.AutoParallel {
		return ParallelDispatchDecision{}, nil
	}
	c, err := load(p, nil)
	if err != nil {
		return ParallelDispatchDecision{}, err
	}
	plan, err := contract.AnalyzeParallelPlan(p.Definition.Children)
	if err != nil {
		return ParallelDispatchDecision{}, err
	}
	verified = maps.Clone(verified)
	c.pruneVerifications(verified)
	ready := c.readyCandidates(verified, plan.Priority)
	return c.parallelDecision(plan, ready, signals, now), nil
}

func (c *checkpoint) parallelDecision(plan contract.ParallelPlan, ready []parallelReadyChild, signals ParallelResources, now time.Time) ParallelDispatchDecision {
	out := ParallelDispatchDecision{GraphLimit: min(plan.Width, ports.ParentParallelLimit, c.snapshot.Definition.MaxParallel)}
	out.Occupied, _ = CheckpointSlots(c.snapshot)
	// A saturated candidate should not count as a scope peer for this round.
	var waiting []ParallelCandidate
	bounds := make(map[string]ParallelResourceDecision, len(ready))
	available := ready[:0]
	for _, child := range ready {
		bound := DecideParallelResources(c.snapshot, out.GraphLimit, child.Name, signals, now)
		if bound.Additional == 0 {
			waiting = append(waiting, ParallelCandidate{parallelReadyChild: child, Resources: bound})
			continue
		}
		bounds[child.Name] = bound
		available = append(available, child)
	}
	for _, child := range c.rankReady(available) {
		out.Ready = append(out.Ready, ParallelCandidate{parallelReadyChild: child, Resources: bounds[child.Name]})
	}
	if len(out.Ready) > 0 {
		out.Next = out.Ready[0].Name
	}
	out.Ready = append(out.Ready, waiting...)
	return out
}

// Conflict repair can block a previously observed provider while its consumers
// still hold passed products. Revoke their observations in topological order
// so the failed recheck propagates through the DAG without changing the pins.
func (c *checkpoint) pruneVerifications(verified map[string]bool) {
	for _, name := range c.order {
		if verified[name] && (c.child(name).State != "passed" || !c.dependenciesCurrent(name, verified)) {
			delete(verified, name)
		}
	}
}

func (e *Engine) dispatchRound(ctx context.Context, c *checkpoint, verified map[string]bool) error {
	// Reconcile existing reservations and conflicts in checkpoint order even
	// when current capacity has fallen below the number of occupied slots.
	auto := c.snapshot.Definition.AutoParallel
	for _, name := range c.order {
		if err := ctx.Err(); err != nil {
			return err
		}
		state := c.child(name).State
		if auto && (state == "pending" || state == "retry_pending") {
			continue
		}
		if err := e.dispatch(ctx, c, name, verified); err != nil {
			return err
		}
		if auto && state == "integration_conflict" {
			c.pruneVerifications(verified)
		}
	}
	if !auto {
		return nil
	}

	plan, err := contract.AnalyzeParallelPlan(c.snapshot.Definition.Children)
	if err != nil {
		return err
	}
	// A rejected transaction can return the same pending member on reload.
	// Try it at most once this tick, then consider other placements.
	attempted := make(map[string]bool)
	for len(attempted) < len(c.order) {
		if err := ctx.Err(); err != nil {
			return err
		}
		ready := c.readyCandidates(verified, plan.Priority)
		ready = slices.DeleteFunc(ready, func(child parallelReadyChild) bool { return attempted[child.Name] })
		if len(ready) == 0 {
			break
		}
		signals := e.Resources.Read(ctx, c.snapshot.Definition)
		if err := ctx.Err(); err != nil {
			return err
		}
		decision := c.parallelDecision(plan, ready, signals, time.Now())
		if decision.Next == "" {
			break
		}
		attempted[decision.Next] = true
		if err := e.dispatch(ctx, c, decision.Next, verified); err != nil {
			return err
		}
	}
	// Keep dependency explanations current for all waiting members, even
	// when there were no available slots or a failed save forced a reload.
	for _, name := range c.order {
		state := c.child(name).State
		if state == "pending" || state == "retry_pending" {
			c.updateBlockers(name, verified)
		}
	}
	return nil
}
