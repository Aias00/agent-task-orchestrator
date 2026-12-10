package host

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/parentactivity"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/runtime"
)

func (q *LocalQueries) activity(ctx context.Context, row ports.TaskRecord, run *ports.RunRecord, query ports.ActivityQuery) (ports.ActivityPage, error) {
	page := ports.ActivityPage{Events: []ports.ActivityEvent{}}
	for _, criterion := range row.Spec.Contract.Acceptance {
		if criterion.Kind == ports.CommandCriterion {
			page.Summary.ChecksTotal++
		}
	}
	if run == nil {
		return page, nil
	}
	stage := parentactivity.ReadStage(run.Stage, run.Binding.RunID)
	trend, passed, err := q.Store.ActivityReceipts(ctx, row.Summary.Task.ID, run.Binding.RunID, max(stage.Attempt, run.Binding.Attempt))
	if err != nil {
		return page, err
	}
	page.Summary.ReviewTrend, page.Summary.ChecksPassed = trend, passed
	if q.Runtime != "" {
		if err := runtime.ReadActivity(ctx, q.Runtime, *run, query.After, query.Limit, &page); err != nil {
			return page, err
		}
	}
	if q.App != nil && q.App.RejectMaterial != nil {
		page.ProtectText(func(s string) bool { return q.App.RejectMaterial([]byte(s)) })
	}
	return page, nil
}
