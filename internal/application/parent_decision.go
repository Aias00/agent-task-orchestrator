package application

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
)

func (a *ParentCommands) Recover(ctx context.Context, c ports.Caller, req ports.RecoverRequest) (ports.ControlReceipt, error) {
	ctx, cancel := rpc(ctx)
	defer cancel()
	var out ports.ControlReceipt
	p, ch, err := a.Service.Target(ctx, c, ports.OpRecover, req.Target, "")
	if err != nil {
		return out, err
	}
	if ch == nil || ch.RunID == nil || *ch.RunID != req.RunID {
		return out, api(ports.ErrStaleRequest)
	}
	authority, ok := a.Service.Authority.(interface {
		WithLocalDecisionFence(context.Context, ports.ParentFence, ports.TaskID, ports.Operation, func(context.Context, ports.ChildSnapshot) error) error
	})
	if !ok {
		return out, api(ports.ErrUnsupportedCapability)
	}
	fence := ports.ParentFence{ParentID: p.Task.ID, ChildName: ch.Task.ChildName, ControlEpoch: p.Epoch,
		Generation: ch.Generation, RunID: ch.RunID}
	err = authority.WithLocalDecisionFence(ctx, fence, ch.Task.ID, ports.OpRecover, func(ctx context.Context, current ports.ChildSnapshot) error {
		row, err := a.Rows.Task(ctx, ch.Task.ID)
		if err != nil {
			return err
		}
		if row.Origin.Kind != "child_task" || row.Summary.Task.Repository.Key != p.Task.Repository.Key ||
			row.Summary.Task.Repository.Root != p.Task.Repository.Root {
			return api(ports.ErrBindingChanged)
		}
		if current.State == "invalidating" && !row.Stop {
			return api(ports.ErrStaleRequest)
		}
		out, err = a.recoverRun(ctx, c, req, row)
		return err
	})
	return out, err
}

func (a *ParentCommands) Answer(ctx context.Context, c ports.Caller, req ports.AnswerRequest) (ports.ControlReceipt, error) {
	if !contract.ValidID(string(req.QuestionID), "request") || strings.TrimSpace(req.Answer) == "" ||
		len(req.Answer) > 8192 || strings.ContainsRune(req.Answer, 0) {
		return ports.ControlReceipt{}, api(ports.ErrUsage)
	}
	ctx, cancel := rpc(ctx)
	defer cancel()
	p, ch, err := a.Service.Target(ctx, c, ports.OpAnswer, req.Target, "")
	if err != nil {
		return ports.ControlReceipt{}, err
	}
	if ch == nil {
		return ports.ControlReceipt{}, api(ports.ErrParentTaskControl)
	}
	authority, ok := a.Service.Authority.(interface {
		WithLocalDecisionFence(context.Context, ports.ParentFence, ports.TaskID, ports.Operation, func(context.Context, ports.ChildSnapshot) error) error
	})
	if !ok {
		return ports.ControlReceipt{}, api(ports.ErrUnsupportedCapability)
	}
	fence := ports.ParentFence{ParentID: p.Task.ID, ChildName: ch.Task.ChildName, ControlEpoch: p.Epoch,
		Generation: ch.Generation, RunID: ch.RunID}
	req.Actor = c
	intent, err := intentFor(c, ports.OpAnswer, req.Key, decisionArguments(req.OccurrenceID, map[string]any{
		"task_id": ch.Task.ID, "question_id": req.QuestionID, "answer": req.Answer}), nil, &ch.Task)
	if err != nil {
		return ports.ControlReceipt{}, err
	}
	checkOpen := func(q ports.Question) error {
		if !record.Equal(q.RunID, ch.RunID) || q.Occurrence != nil && q.Occurrence.Generation != nil && *q.Occurrence.Generation != ch.Generation {
			return api(ports.ErrStaleRequest)
		}
		if ch.RunID == nil {
			return api(ports.ErrNotResumable)
		}
		return nil
	}
	return a.recordAnswer(ctx, ch.Task, req, intent, checkOpen, func(ctx context.Context) (ports.Question, error) {
		q, err := a.Rows.Question(ctx, req.QuestionID)
		if err != nil {
			return q, err
		}
		if q.State == "answered" || q.Decision != nil {
			return a.Control.RecordAnswer(ctx, ch.Task.ID, req)
		}
		if err := checkOpen(q); err != nil {
			return ports.Question{}, err
		}
		var saved ports.Question
		err = authority.WithLocalDecisionFence(ctx, fence, ch.Task.ID, ports.OpAnswer, func(ctx context.Context, _ ports.ChildSnapshot) error {
			var err error
			saved, err = a.Control.RecordAnswer(ctx, ch.Task.ID, req)
			return err
		})
		return saved, err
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
		if err != nil {
			return out, false, err
		}
		if !found {
			if intent == nil {
				return out, false, nil
			}
			savedRun, recorded, err := parent.FindLocalControl(snapshot, *intent)
			return receiptFor(ch.Task, savedRun, ports.EffectApplied, nil), recorded, err
		}
		raw, err := json.Marshal(decision)
		if err != nil {
			return out, false, err
		}
		detail, err := contract.Encode(map[string]any{"decision": json.RawMessage(raw)})
		return receiptFor(ch.Task, run, ports.EffectApplied, detail), true, err
	}
	ctl := parent.Control{Fence: ports.ParentFence{ParentID: p.Task.ID, ChildName: ch.Task.ChildName, ControlEpoch: p.Epoch},
		Kind: ports.CommandAccept, Actor: c.Principal, Origin: c.Origin, Acceptance: req.Binding, OccurrenceID: req.OccurrenceID, Note: req.Note, LocalRequest: intent}
	var apply func(context.Context) error
	var release func()
	defer func() {
		if release != nil {
			release()
		}
	}()
	preflight := func(ctx context.Context) error {
		if req.OccurrenceID != "" && req.OccurrenceID != occurrence {
			return api(ports.ErrProductChanged)
		}
		var err error
		apply, release, err = a.Engine.PrepareControlLocal(ctx, p.Task.ID, ctl)
		return err
	}
	return perform(ctx, a.Local, intent, preflight, func(ctx context.Context) (ports.ControlReceipt, error) {
		if err := apply(ctx); err != nil {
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
