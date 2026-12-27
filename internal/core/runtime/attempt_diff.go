package runtime

import (
	"context"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func (r *execution) attemptBoundary(ctx context.Context, artifacts ports.AttemptArtifacts, intent ports.DispatchIntent, before *ports.AttemptBoundary, clean bool) ports.AttemptBoundary {
	identity := ports.AttemptIdentity{Task: r.binding.Task.ID, Generation: r.binding.Task.Generation,
		AttemptSelector: ports.AttemptSelector{Run: r.binding.RunID, Attempt: r.binding.Attempt}}
	boundary := ports.AttemptBoundary{AttemptIdentity: identity, Dispatch: intent.Ref.ID}
	call, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	defer cancel()
	if clean {
		snapshot, err := artifacts.AttemptSnapshot(call, r.wt)
		if err == nil {
			boundary.Snapshot = &snapshot
			if before != nil && before.Snapshot != nil {
				diff := ports.AttemptDiff{AttemptIdentity: identity, Dispatch: intent.Ref.ID, Before: before.Snapshot, After: &snapshot}
				boundary.Artifact, err = artifacts.SaveAttemptDiff(call, r.wt, diff)
			}
		}
		switch codeOf(err, "") {
		case ports.ErrArtifactTooLarge:
			boundary.Gap = "content_limit"
		case ports.ErrProductChanged, ports.ErrBindingChanged:
			boundary.Gap = "binding_changed"
		default:
			if err != nil {
				boundary.Gap = "collection_failed"
			}
		}
	} else {
		boundary.Gap = "worker_cleanup_unverified"
	}
	kind := ports.AttemptBeforeEvent
	if before != nil {
		kind = ports.AttemptAfterEvent
	}
	// Failure to retain optional observation evidence leaves a gap at read time.
	if err := r.event(ctx, kind, boundary); err != nil {
		boundary.Snapshot = nil
	}
	return boundary
}
