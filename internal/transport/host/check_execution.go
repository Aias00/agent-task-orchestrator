package host

import (
	"context"
	"encoding/json"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func (q *LocalQueries) checkEvidence(ctx context.Context, req ports.EvidenceRequest, row ports.TaskRecord, run *ports.RunRecord) (ports.JSONDocument, error) {
	wait := req.CheckWaitSeconds
	if wait < 0 || wait > ports.CheckWaitMaxSeconds || req.CheckID != "" && !contract.ValidID(req.CheckID, "check") {
		return nil, contract.Error(ports.ErrUsage, nil)
	}
	deadline := time.NewTimer(time.Duration(wait) * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	id, active := req.CheckID, runID(run)
	for {
		receipt, err := q.Store.ReadCheckExecution(ctx, row.Summary.Task.ID, active, id)
		if err != nil {
			return nil, err
		}
		id = receipt.ID
		if wait == 0 || receipt.State != "running" && receipt.State != "unregistered" {
			return json.Marshal(receipt)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline.C:
			return json.Marshal(receipt)
		case <-ticker.C:
		}
	}
}
