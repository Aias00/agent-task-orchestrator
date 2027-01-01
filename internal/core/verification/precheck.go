package verification

import (
	"context"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// Precheck uses only frozen repeatable argv. It cannot save a check receipt,
// change a task state or substitute for RunChecks.
func (c Checks) Precheck(ctx context.Context, b ports.RunBinding, dir string, spec ports.SHA256, hooks ports.ExecHooks) (string, error) {
	if c.Exec == nil || c.Tasks == nil || hooks.Started == nil || hooks.Stop == nil {
		return "", contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	row, err := c.Tasks.Task(ctx, b.Task.ID)
	if err != nil {
		return "", err
	}
	if row.Stop || row.Spec.Digest != spec || row.Spec.CheckFiles != nil || row.Worktree == nil || dir == "" || dir == row.Worktree.Path {
		return "", contract.Error(ports.ErrBindingChanged, nil)
	}
	env, _ := c.checkEnvironment()
	count := 0
	for _, criterion := range row.Spec.Contract.Acceptance {
		if !criterion.Precheck || criterion.Kind != ports.CommandCriterion || criterion.RequiresLoopback {
			continue
		}
		for _, argv := range criterion.Checks {
			count++
			result, err := c.invoke(ctx, b.Task.ID, ports.ExecRequest{Role: ports.ProcessCheck, Directory: dir, Env: env, Argv: slices.Clone(argv), NewSession: true, MaxOutputBytes: 8192}, hooks)
			if err != nil {
				return "", err
			}
			code, exit := checkExit(result)
			if code != "OK" || exit != 0 {
				return criterion.ID, nil
			}
		}
	}
	if count == 0 {
		return "", contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	return "", nil
}
