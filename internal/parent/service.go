package parent

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
)

type Service struct {
	Authority ports.ParentAuthority
	Auth      ports.Authorizer
}

func (s Service) Target(ctx context.Context, caller ports.Caller, op ports.Operation, target ports.TaskTarget, section string) (ports.ParentSnapshot, *ports.ChildSnapshot, error) {
	var empty ports.ParentSnapshot
	scope, err := s.Auth.Authorize(ctx, ports.AuthorityRequest{Caller: caller, Operation: op, Task: &target})
	if err != nil {
		return empty, nil, err
	}
	if scope.Task == nil || scope.Task.ID == "" {
		return empty, nil, contract.Error(ports.ErrNotFound, nil)
	}
	id := scope.Task.ID
	if scope.Task.ParentID != nil {
		id = *scope.Task.ParentID
	}
	p, err := s.Authority.Parent(ctx, id)
	if err != nil {
		return empty, nil, err
	}
	ch, err := task.ParentTarget(p, op, target, section)
	if err != nil {
		return empty, nil, err
	}
	if scope.Task.ParentID != nil && (ch == nil || scope.Task.ID != ch.Task.ID) {
		return empty, nil, contract.Error(ports.ErrForbidden, nil)
	}
	return p, ch, nil
}

func (s Service) Receipts(ctx context.Context, caller ports.Caller, r ports.ReceiptsRequest) (ports.ReceiptsView, error) {
	p, ch, err := s.Target(ctx, caller, ports.OpReceipts, ports.TaskTarget{TaskID: r.ParentID}, "")
	if err != nil {
		return ports.ReceiptsView{}, err
	}
	if ch != nil || p.Task.ID != r.ParentID {
		return ports.ReceiptsView{}, contract.Error(ports.ErrParentTaskControl, &p.Task.ID)
	}
	return s.Authority.ReadReceipts(ctx, caller.Principal, r)
}

func (s Service) ReceiptAck(ctx context.Context, caller ports.Caller, r ports.ReceiptAckRequest) (ports.ConsumerPosition, error) {
	p, ch, err := s.Target(ctx, caller, ports.OpReceiptAck, ports.TaskTarget{TaskID: r.ParentID}, "")
	if err != nil {
		return ports.ConsumerPosition{}, err
	}
	if ch != nil || p.Task.ID != r.ParentID {
		return ports.ConsumerPosition{}, contract.Error(ports.ErrParentTaskControl, &p.Task.ID)
	}
	return s.Authority.AcknowledgeReceipt(ctx, caller.Principal, r)
}

func (s Service) AddInput(ctx context.Context, intent ports.RequestIntent, r ports.InputAddRequest) (ports.InputRecord, error) {
	p, ch, err := s.Target(ctx, intent.Caller, ports.OpInputAdd, r.Target, "")
	if err != nil {
		return ports.InputRecord{}, err
	}
	b := p.Task
	if ch != nil {
		b = ch.Task
	}
	return s.Authority.AppendParentInput(ctx, b, intent, r)
}

func (s Service) Inputs(ctx context.Context, caller ports.Caller, r ports.InputListRequest) ([]ports.InputRecord, error) {
	p, ch, err := s.Target(ctx, caller, ports.OpInputList, r.Target, "")
	if err != nil {
		return nil, err
	}
	b := p.Task
	if ch != nil {
		b = ch.Task
	}
	return s.Authority.ReadParentInputs(ctx, b)
}
