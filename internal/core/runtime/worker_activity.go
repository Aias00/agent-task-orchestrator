package runtime

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func (r *execution) workerActivityHook(intent ports.DispatchIntent, next func(context.Context, ports.ProviderEvent) error) func(context.Context, ports.ProviderEvent) error {
	return func(ctx context.Context, e ports.ProviderEvent) error {
		if e.Kind != ports.WorkerProtocolActivityEvent {
			return next(ctx, e)
		}
		a := e.Activity
		if intent.Worker.Kind != ports.ProviderCodex || !sameRun(intent.Run, e.Run) ||
			a == nil || !a.Valid() || a.Dispatch != intent.Ref.ID ||
			a.Attempt != intent.Run.Attempt || a.Transport != intent.Worker.Transport {
			return invalid(ports.ErrInvalidEvidence)
		}
		return r.event(ctx, e.Kind, a)
	}
}
