package application

import (
	"context"
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
)

func (a *ParentCommands) Answer(ctx context.Context, c ports.Caller, req ports.AnswerRequest) (ports.ControlReceipt, error) {
	p, ch, err := a.Service.Target(ctx, c, ports.OpAnswer, req.Target, "")
	if err != nil {
		return ports.ControlReceipt{}, err
	}
	req.Actor = c
	intent, err := intentFor(c, ports.OpAnswer, req.Key, decisionArguments(req.OccurrenceID, map[string]any{
		"task_id": ch.Task.ID, "question_id": req.QuestionID, "answer": req.Answer}), nil, &ch.Task)
	if err != nil {
		return ports.ControlReceipt{}, err
	}
	return a.recordAnswer(ctx, ch.Task, req, intent, func(ctx context.Context) (ports.Question, error) {
		q, err := a.Rows.Question(ctx, req.QuestionID)
		if err != nil {
			return q, err
		}
		return a.Engine.WithLocalAnswer(ctx, p.Task.ID, ch.Task.ChildName, q, func(ctx context.Context) (ports.Question, error) {
			return a.Control.RecordAnswer(ctx, ch.Task.ID, req)
		})
	})
}

func (a *ParentCommands) Accept(ctx context.Context, c ports.Caller, req ports.AcceptRequest) (ports.ControlReceipt, error) {
	var out ports.ControlReceipt
	p, ch, err := a.Service.Target(ctx, c, ports.OpAccept, req.Target, "")
	if err != nil {
		return out, err
	}
	req.Binding, err = parent.ResolveMemberAcceptance(*ch, req)
	if err != nil {
		return out, err
	}
	binding, err := json.Marshal(req.Binding)
	if err != nil {
		return out, err
	}
	args := decisionArguments(req.OccurrenceID, map[string]any{"task_id": req.Target.TaskID, "child_task_id": req.Target.ChildTaskID,
		"acceptance": json.RawMessage(binding), "resolution": "", "note": req.Note})
	intent, err := intentFor(c, ports.OpAccept, req.Key, args, &ch.Task.Repository, &ch.Task)
	if err != nil {
		return out, err
	}
	var occurrence string
	run := ch.RunID
	if req.Binding != nil {
		occurrence = task.MemberDecision(ch.Task.ID, *req.Binding).ID
		run = &req.Binding.RunID
	}
	read := func(ctx context.Context) (ports.ControlReceipt, bool, error) {
		snapshot, err := a.Service.Authority.Parent(ctx, p.Task.ID)
		if err != nil {
			return out, false, err
		}
		member, err := task.ParentTarget(snapshot, ports.OpAccept, req.Target, "")
		if err != nil {
			return out, false, err
		}
		decision, found, err := parent.ReplayMemberDecision(*member, occurrence, req.Note)
		if err != nil || !found {
			return out, false, err
		}
		detail, err := json.Marshal(map[string]any{"decision": decision})
		return receiptFor(ch.Task, run, ports.EffectApplied, detail), true, err
	}
	return perform(ctx, a.Local, intent, nil, func(ctx context.Context) (ports.ControlReceipt, error) {
		ctl := parent.Control{Fence: ports.ParentFence{ParentID: p.Task.ID, ChildName: ch.Task.ChildName, ControlEpoch: p.Epoch},
			Kind: ports.CommandAccept, Actor: c.Principal, Origin: c.Origin, Acceptance: req.Binding, OccurrenceID: req.OccurrenceID, Note: req.Note}
		if err := a.Engine.ControlLocal(ctx, p.Task.ID, ctl); err != nil {
			return out, err
		}
		if saved, found, err := read(ctx); err != nil || found {
			return saved, err
		}
		return receiptFor(ch.Task, run, ports.EffectApplied, nil), nil
	}, func(ctx context.Context, _ ports.RequestRecord) (ports.ControlReceipt, error) {
		saved, found, err := read(ctx)
		if err != nil {
			return out, err
		}
		if !found {
			return out, api(ports.ErrRequestUnresolved)
		}
		return retain(ctx, a.Local, *intent, saved)
	}, decodeControl(ch.Task))
}
