package host

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
)

func (q *LocalQueries) acceptanceDelta(ctx context.Context, binding ports.TaskBinding, final ports.ChildSnapshot) (ports.EvidenceView, error) {
	view := ports.EvidenceView{Target: binding, Section: ports.EvidenceVersionDiff}
	before, after, ok := presentation.AcceptanceDiffTrees(final)
	if !ok || q.Git == nil {
		return view, contract.Error(ports.ErrUnsupportedCapability, &binding.ID)
	}
	diff, err := q.Git.CompareTrees(ctx, binding.Repository, before, after)
	if err != nil {
		return view, contract.Error(ports.ErrInvalidEvidence, &binding.ID)
	}
	view.Document, err = contract.Encode(map[string]any{
		"before_tree": before, "after_tree": after, "run_id": final.RunID, "generation": final.Generation,
		"changes": presentation.New().Diff(diff, binding.ID),
	})
	return view, err
}

func (h *RuntimeHost) ReadAcceptanceDelta(ctx context.Context, final ports.ChildSnapshot) (ports.EvidenceView, error) {
	return h.Queries.acceptanceDelta(ctx, final.Task, final)
}
