package application

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func (a *Local) retryAccess(c ports.Caller, from *ports.RetrySource) error {
	if from == nil {
		return nil
	}
	if !trustedLocal(c) || a.NodeStore {
		return api(ports.ErrForbidden)
	}
	if !contract.ValidID(string(from.Task), "task") || !contract.ValidID(string(from.Run), "run") ||
		from.Commit != "" && !contract.ValidOID(from.Commit) {
		return api(ports.ErrUsage)
	}
	return nil
}

func (a *Local) validateRetrySource(ctx context.Context, c ports.Caller, spec ports.FrozenSpec, from *ports.RetrySource) error {
	if from == nil {
		return nil
	}
	_, delegated, err := a.selectTask(ctx, c, ports.OpStatus, targetOf(from.Task))
	if err != nil {
		return err
	}
	if delegated != nil || from.Commit != "" && from.Commit != spec.Base {
		return api(ports.ErrBindingChanged)
	}
	ledger, ok := a.Rows.(interface {
		ValidateRetrySource(context.Context, ports.Repository, ports.RetrySource) error
	})
	if !ok {
		return api(ports.ErrUnsupportedCapability)
	}
	if err = ledger.ValidateRetrySource(ctx, spec.Repo, *from); err != nil || from.Commit == "" {
		return err
	}
	git, ok := a.Worktrees.(interface {
		VerifyCommit(context.Context, ports.Repository, ports.GitOID) error
	})
	if !ok {
		return api(ports.ErrUnsupportedCapability)
	}
	return git.VerifyCommit(ctx, spec.Repo, from.Commit)
}
