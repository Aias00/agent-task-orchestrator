package verification

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

func ObserveCheckFiles(ctx context.Context, products ports.Products, wt ports.Worktree, spec ports.FrozenSpec) ([]task.GuardrailViolation, error) {
	if spec.CheckFiles == nil {
		return nil, nil
	}
	if wt.Task.Node != nil {
		return nil, contract.ErrorDetail(ports.ErrUnsupportedCapability, &wt.Task.ID, "check_files requires local execution without delegated checks.")
	}
	if spec.Base != wt.Base {
		return nil, contract.Error(ports.ErrBindingChanged, &wt.Task.ID)
	}
	observer, ok := products.(ports.CheckFileObserver)
	if !ok {
		return nil, contract.Error(ports.ErrUnsupportedCapability, &wt.Task.ID)
	}
	files, err := observer.ObserveCheckFiles(ctx, wt, spec)
	out := make([]task.GuardrailViolation, 0, len(files))
	for _, file := range files {
		out = append(out, task.GuardrailViolation{Rule: "check_files", Path: file.Path, Change: file.Reason})
	}
	return out, err
}

func RequireCheckFiles(ctx context.Context, products ports.Products, wt ports.Worktree, spec ports.FrozenSpec) error {
	violations, err := ObserveCheckFiles(ctx, products, wt, spec)
	if err != nil {
		return err
	}
	if len(violations) != 0 {
		first := violations[0]
		return contract.ErrorDetail(ports.ErrGuardrailViolation, &wt.Task.ID, "Frozen check file "+first.Path+" ("+first.Change+").")
	}
	return nil
}
