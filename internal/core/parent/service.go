package parent

import (
	"context"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type Service struct {
	Authority ports.ParentAuthority
	Auth      ports.Authorizer
}

// SubmissionOrigin freezes the MCP registration at first parent admission.
func SubmissionOrigin(ctx context.Context, caller ports.Caller, native func(context.Context, ports.Caller) (ports.SubmissionOrigin, error)) (ports.SubmissionOrigin, error) {
	if caller.Origin == ports.OriginMCP && caller.DSHSession.Valid() {
		id := string(caller.DSHSession)
		return ports.SubmissionOrigin{Kind: "dsh", SessionID: &id}, nil
	}
	if native != nil {
		return native(ctx, caller)
	}
	return ports.SubmissionOrigin{Kind: string(caller.Origin)}, nil
}

func ReadExceptionInbox(ctx context.Context, authority ports.ParentAuthority, c ports.Caller, id ports.TaskID,
	policy func(context.Context, ports.Repository) (ports.NotificationPolicy, error),
) ([]ports.ParentExceptionNotice, error) {
	box, ok := authority.(record.ParentNoticeInbox)
	if !ok || policy == nil || c.Origin != ports.OriginMCP || !c.DSHSession.Valid() {
		return nil, nil
	}
	rows, err := box.ReadParentNoticeInbox(ctx, id, c)
	if err != nil {
		return nil, err
	}
	visible := make(map[ports.Repository]bool)
	out := rows[:0]
	for _, row := range rows {
		allowed, known := visible[row.Repository]
		if !known {
			p, err := policy(ctx, row.Repository)
			if err != nil {
				return nil, err
			}
			allowed = p.Enabled && !slices.Contains(p.Muted, row.Repository.Key)
			visible[row.Repository] = allowed
		}
		if allowed {
			out = append(out, row)
		}
	}
	return out, nil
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
	if err := contract.CheckWritePolicy(ctx); err != nil {
		return ports.ConsumerPosition{}, err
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
	if err := contract.CheckWritePolicy(ctx); err != nil {
		return ports.InputRecord{}, err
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
