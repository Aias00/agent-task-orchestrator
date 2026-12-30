package contract

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type writePolicyKey struct{}

// WithWritePolicy carries the ingress authorization check to the owner of a write.
func WithWritePolicy(ctx context.Context, current func(context.Context) bool) context.Context {
	return context.WithValue(ctx, writePolicyKey{}, current)
}

func CheckWritePolicy(ctx context.Context) error {
	if current, ok := ctx.Value(writePolicyKey{}).(func(context.Context) bool); ok && !current(ctx) {
		return Error(ports.ErrStaleRequest, nil)
	}
	return nil
}
