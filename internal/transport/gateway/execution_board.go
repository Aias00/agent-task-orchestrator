package gateway

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

type boardRequestKey struct{}

// CallBoard keeps the personal workbench's targeted question reads separate
// from the aggregate inbox and acceptance receipts on the original surfaces.
func (g *Gateway) CallBoard(ctx context.Context, caller ports.Caller, op ports.Operation, args map[string]any) envelope.Result {
	p, _ := auth.PrincipalFromContext(ctx)
	ctx = auth.WithBoardAccess(ctx, p.BoardAccess())
	return g.Call(context.WithValue(ctx, boardRequestKey{}, true), caller, op, args)
}

func boardRequest(ctx context.Context) bool {
	return ctx.Value(boardRequestKey{}) == true
}

func (g *Gateway) statusOverview(ctx context.Context, caller ports.Caller, view ports.StatusView, id ports.TaskID) (any, error) {
	var group ports.ExecutionBoardGroup
	var err error
	if board := g.Backend.executionBoardService(); board != nil {
		group, err = board.Group(ctx, caller, id)
	}
	if err != nil && !record.Is(err, ports.ErrNotFound) && !record.Is(err, ports.ErrUnsupportedCapability) &&
		!record.Is(err, ports.ErrStaleRequest) {
		return nil, err
	}
	if view.Parent == nil || view.Parent.Task.ID != id {
		if err == nil && group.Root.Kind == ports.StandaloneTask {
			return group.Root, nil
		}
		return nil, contract.ErrorDetail(ports.ErrUsage, nil, "Overview requires a root task ID.")
	}
	allowed := g.parentAllowed(ctx, caller)
	parent := presentation.VisibleParent(*view.Parent, allowed)
	overview := g.parentOverview(ctx, caller, parent, allowed)
	overview.RequirementCoverage = presentation.OverviewRequirementCoverage(view.RequirementCoverage, allowed)
	overview.FinalRepair = presentation.FinalRepair(parent, overview.RequirementCoverage, view.FinalReviewRejection, func(action ports.ActionHint) bool {
		// Local parent recheck is restricted to the trusted local CLI.
		if action.Operation == ports.OpRecheck && caller.Authority == ports.LocalAuthority && caller != auth.LocalCaller() {
			return false
		}
		return allowed(action)
	})
	if err == nil {
		overview.ApplyExecutionPhases(group, parent)
	}
	overview.ApplyHandoffs(parent, allowed)
	return overview, nil
}
