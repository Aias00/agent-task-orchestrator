package host

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func (q *LocalQueries) DecisionReceipt(ctx context.Context, c ports.Caller, req ports.DecisionRequest) (ports.DecisionReceipt, error) {
	b, _, ch, err := q.readTarget(ctx, c, ports.OpDecisionReceipt, req.Target, "")
	if err != nil {
		return ports.DecisionReceipt{}, err
	}
	if ch != nil {
		if saved, ok := parent.ReadMemberDecision(*ch, req.OccurrenceID); ok {
			return saved, nil
		}
	} else {
		row, err := q.Store.Task(ctx, b.ID)
		if err != nil {
			return ports.DecisionReceipt{}, err
		}
		if q.App.NodeStore || row.Summary.Task.Node != nil || row.Origin.Kind == "cluster" || row.Origin.Kind == "cluster_host_git" {
			return ports.DecisionReceipt{}, contract.Error(ports.ErrClusterTaskConfigRequired, &b.ID)
		}
	}
	return q.Store.ReadDecision(ctx, b.ID, req.OccurrenceID)
}
