package cluster

import (
	"context"
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
)

func maintenanceMutation(id ports.TaskID, key *ports.RequestKey) ports.Mutation {
	return ports.Mutation{Target: ports.TaskTarget{TaskID: id}, Key: key}
}

func (s Service) maintenance(ctx context.Context, c ports.Caller, op ports.Operation, m ports.Mutation, args map[string]any) (ports.ControlReceipt, error) {
	r, err := s.admitControl(ctx, c, op, m, args)
	if err != nil {
		return ports.ControlReceipt{}, err
	}
	result := ports.ControlReceipt{Task: publicTask(r.Task), Command: &r.Command.ID, State: ports.EffectPrepared, Detail: publicDocument(r.Data)}
	switch r.Command.State {
	case ports.CommandFailed, ports.CommandSuperseded:
		return result, maintenanceFailure(r.Command)
	case ports.CommandUnknown, ports.ParentCommandUnknown, ports.CommandExecuting:
		result.State = ports.EffectUnknown
	case ports.CommandAcknowledged:
		var receipt ports.Envelope[ports.JSONDocument]
		if json.Unmarshal(r.Command.Result, &receipt) != nil || !receipt.OK || receipt.Data == nil {
			return result, contract.Error(ports.ErrInvalidEvidence, &r.Task.ID)
		}
		result.State = ports.EffectApplied
		result.Detail = publicDocument(*receipt.Data)
		var run struct {
			ID *ports.RunID `json:"run_id"`
		}
		if err := json.Unmarshal(*receipt.Data, &run); err != nil {
			return result, contract.Error(ports.ErrInvalidEvidence, &r.Task.ID)
		}
		result.RunID = run.ID
	}
	return result, nil
}

func maintenanceFailure(c ports.CommandRecord) error {
	if c.State == ports.CommandSuperseded {
		return contract.Error(ports.ErrStopped, &c.TaskID)
	}
	var r ports.Envelope[ports.JSONDocument]
	if json.Unmarshal(c.Result, &r) != nil || r.OK || r.Error == nil {
		return contract.Error(ports.ErrInvalidEvidence, &c.TaskID)
	}
	return contract.Error(r.Error.Code, &c.TaskID)
}

func (s Service) Land(ctx context.Context, c ports.Caller, q ports.LandRequest) (ports.ControlReceipt, error) {
	return s.maintenance(ctx, c, ports.OpLand, maintenanceMutation(q.TaskID, q.Key), map[string]any{"push": q.Push})
}

func (s Service) Recheck(ctx context.Context, c ports.Caller, q ports.RecheckRequest) (ports.ControlReceipt, error) {
	return s.maintenance(ctx, c, ports.OpRecheck, maintenanceMutation(q.TaskID, q.Key), map[string]any{"checks_only": q.ChecksOnly})
}

func (s Service) Cleanup(ctx context.Context, c ports.Caller, q ports.CleanupRequest) (ports.ControlReceipt, error) {
	if !q.Confirm {
		return ports.ControlReceipt{}, contract.Error(ports.ErrUsage, &q.TaskID)
	}
	return s.maintenance(ctx, c, ports.OpCleanup, maintenanceMutation(q.TaskID, q.Key), map[string]any{"confirm": q.Confirm})
}

func (s Service) Ask(ctx context.Context, c ports.Caller, q ports.AskRequest) (ports.Question, error) {
	if err := task.ValidateQuestion(q); err != nil {
		return ports.Question{}, err
	}
	r, err := s.admitControl(ctx, c, ports.OpAsk, maintenanceMutation(q.TaskID, q.Key), map[string]any{
		"kind": q.Kind, "question": q.Question, "reason": q.Reason, "continuation": q.Continuation, "purpose_ref": q.PurposeRef,
	})
	if err != nil {
		return ports.Question{}, err
	}
	id, err := contract.CommandQuestionID(r.Command.ID)
	if err != nil {
		return ports.Question{}, err
	}
	out := ports.Question{ID: id, TaskID: r.Task.ID, Command: &r.Command.ID, State: string(r.Command.State)}
	switch r.Command.State {
	case ports.CommandFailed, ports.CommandSuperseded:
		return ports.Question{}, maintenanceFailure(r.Command)
	case ports.CommandAcknowledged:
		var receipt ports.Envelope[struct {
			ID    ports.RequestID `json:"request_id"`
			RunID *ports.RunID    `json:"run_id"`
		}]
		if json.Unmarshal(r.Command.Result, &receipt) != nil || !receipt.OK || receipt.Data == nil || receipt.Data.ID != id {
			return ports.Question{}, contract.Error(ports.ErrInvalidEvidence, &r.Task.ID)
		}
		out.RunID, out.State = receipt.Data.RunID, "open"
	}
	return out, nil
}

func (s Service) SetReviewer(ctx context.Context, c ports.Caller, q ports.ReviewerRequest) (ports.ControlReceipt, error) {
	return s.maintenance(ctx, c, ports.OpSetReviewer, maintenanceMutation(q.TaskID, q.Key), map[string]any{
		"kind": q.Agent.Kind, "model": q.Agent.Model, "effort": q.Agent.Effort, "member_id": q.MemberID, "evidence": q.Evidence,
	})
}
