package host

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
)

func (q *LocalQueries) acceptanceSources(ctx context.Context, caller ports.Caller, view *ports.StatusView, spec ports.FrozenSpec) {
	if len(view.Criteria) == 0 {
		return
	}
	id := view.Task.Task.ID
	target := ports.TaskTarget{TaskID: id}
	if q.authorize(ctx, caller, ports.OpEvidence, &target, nil) != nil {
		presentation.HideAcceptanceSources(view.Criteria)
		return
	}
	limit := task.MaxInputRecords
	list, err := q.InputList(ctx, caller, ports.InputListRequest{Target: target, Page: ports.InputPage{Limit: &limit}})
	var suggestions map[string]ports.AcceptanceSource
	if view.Run != nil && view.Run.Binding.Task.ID == id && q.authorize(ctx, caller, ports.OpTrace, &target, nil) == nil {
		suggestions, _ = q.Store.AcceptanceSuggestions(ctx, id, view.Run.Binding.RunID)
	}
	presentation.BindAcceptanceSources(view.Criteria, id, id, spec, list, err, suggestions)
}
