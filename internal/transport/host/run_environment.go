package host

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

func (q *LocalQueries) runEnvironment(ctx context.Context, req ports.EvidenceRequest, binding ports.TaskBinding,
	row ports.TaskRecord, active *ports.RunRecord, expected *ports.RunID) (ports.EvidenceView, error) {
	view := ports.EvidenceView{Target: binding, Section: ports.EvidenceExecution}
	selector := req.RunEnvironment
	if req.Section == nil || *req.Section != ports.EvidenceExecution || req.Timeline != nil ||
		req.Cursor != nil || req.Limit != nil || !contract.ValidID(string(selector.RunID), "run") ||
		selector.SourceInstance != nil && !contract.ValidSHA(ports.SHA256(*selector.SourceInstance)) {
		return view, contract.Error(ports.ErrUsage, nil)
	}
	sameSource := func() bool {
		return selector.SourceInstance == nil || q.Store.MatchesTimelineSource(binding.Node, *selector.SourceInstance)
	}
	if !sameSource() {
		return view, contract.Error(ports.ErrBindingChanged, nil)
	}
	run := active
	if run == nil || run.Binding.RunID != selector.RunID {
		selected, err := q.Store.RunForTask(ctx, binding.ID, selector.RunID)
		if err != nil {
			return view, err
		}
		run = &selected
	}
	if run.Binding.Task.ID != binding.ID || !repoMatches(run.Binding.Task.Repository, binding.Repository) {
		return view, contract.Error(ports.ErrNotFound, nil)
	}
	historical := run != active || binding.ParentID != nil &&
		(!record.Equal(expected, &selector.RunID) || !record.Equal(row.Summary.Task.Generation, binding.Generation))
	row.Summary.Task = binding
	env, err := runtime.ReadRunEnvironment(ctx, q.Store, row, *run, historical)
	if err != nil {
		return view, err
	}
	if !sameSource() {
		return view, contract.Error(ports.ErrBindingChanged, nil)
	}
	view.Environment = env
	view.Document, err = contract.Encode(map[string]any{"run_id": selector.RunID})
	return view, err
}
