package cluster

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

func (s Service) acceptanceSources(ctx context.Context, c ports.Caller, view *ports.StatusView, spec ports.FrozenSpec, evidenceTask ports.TaskID) {
	if len(view.Criteria) == 0 {
		return
	}
	id := view.Task.Task.ID
	target := ports.TaskTarget{TaskID: id}
	suggestions := view.NodeAcceptanceSuggestions
	view.NodeAcceptanceSuggestions = nil
	if _, err := s.authorize(ctx, c, ports.OpEvidence, &target, nil, nil); err != nil {
		presentation.HideAcceptanceSources(view.Criteria)
		return
	}
	limit := task.MaxInputRecords
	list, err := s.InputList(ctx, c, ports.InputListRequest{Target: target, Page: ports.InputPage{Limit: &limit}})
	if _, err := s.authorize(ctx, c, ports.OpTrace, &target, nil, nil); err != nil {
		suggestions = nil
	}
	presentation.BindAcceptanceSources(view.Criteria, id, evidenceTask, spec, list, err, suggestions)
}
