package application

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	atoruntime "github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/core/verification"
)

func decisionArguments(id string, args map[string]any) map[string]any {
	if id != "" {
		args["occurrence_id"] = id
	}
	return args
}

func (a *Local) recordAnswer(ctx context.Context, binding ports.TaskBinding, req ports.AnswerRequest, intent *ports.RequestIntent,
	checkOpen func(ports.Question) error, write func(context.Context) (ports.Question, error)) (ports.ControlReceipt, error) {
	read := func(ctx context.Context) (ports.Question, error) {
		q, err := a.Rows.Question(ctx, req.QuestionID)
		if err != nil {
			return q, err
		}
		if q.TaskID != binding.ID {
			return q, api(ports.ErrNotFound)
		}
		if req.OccurrenceID != "" && (q.Occurrence == nil || q.Occurrence.ID != req.OccurrenceID) {
			return q, api(ports.ErrStaleRequest)
		}
		if q.Kind == ports.ReviewBudgetQuestion && q.State == "open" {
			if _, err := task.ReviewBudget(req.Answer); err != nil {
				return q, err
			}
		}
		if q.State == "answered" || q.Decision != nil {
			if q.Answer == nil || *q.Answer != req.Answer {
				return q, api(ports.ErrDecisionConflict)
			}
			q.State = "answered"
		} else if q.State != "open" {
			return q, api(ports.ErrStaleRequest)
		} else if checkOpen != nil {
			return q, checkOpen(q)
		}
		return q, nil
	}
	apply := func(ctx context.Context) (ports.ControlReceipt, error) {
		q, err := write(ctx)
		if err != nil {
			return ports.ControlReceipt{}, err
		}
		return answered(binding, q, req)
	}
	return perform(ctx, a, intent, func(ctx context.Context) error {
		_, err := read(ctx)
		return err
	}, apply, func(ctx context.Context, _ ports.RequestRecord) (ports.ControlReceipt, error) {
		q, err := read(ctx)
		if err != nil {
			return ports.ControlReceipt{}, err
		}
		var saved ports.ControlReceipt
		if q.State == "answered" {
			saved, err = answered(binding, q, req)
		} else if checkOpen != nil {
			// Parent answers can retry the compare-and-set while the same
			// question is open. The writer rechecks epoch, generation and run.
			saved, err = apply(ctx)
		} else {
			return ports.ControlReceipt{}, api(ports.ErrRequestUnresolved)
		}
		if err != nil {
			return saved, err
		}
		return retain(ctx, a, *intent, saved)
	}, decodeControl(binding))
}

func (a *Local) replayAcceptance(ctx context.Context, binding ports.TaskBinding, req ports.AcceptRequest) (*ports.ControlReceipt, error) {
	if req.OccurrenceID == "" {
		return nil, nil
	}
	rows, ok := a.Rows.(ports.DecisionRows)
	if !ok {
		return nil, api(ports.ErrUnsupportedCapability)
	}
	saved, err := rows.ReplayAcceptance(ctx, binding.ID, req)
	if saved != nil {
		saved.Task = binding
	}
	return saved, err
}

func (a *Local) checkAcceptance(ctx context.Context, t ports.TaskRecord, req ports.AcceptRequest) error {
	if err := task.ValidateStandaloneDecision(t, req.Binding); err != nil {
		return err
	}
	if req.OccurrenceID != "" || req.Binding != nil {
		active, err := a.Rows.ActiveRunID(ctx, t.Summary.Task.ID)
		if err != nil {
			return err
		}
		if req.Binding != nil && (active == nil || req.Binding.RunID != *active) {
			return api(ports.ErrProductChanged)
		}
		if req.OccurrenceID != "" {
			if occurrence := task.ProductDecision(t, active); occurrence == nil || occurrence.ID != req.OccurrenceID {
				return api(ports.ErrProductChanged)
			}
		}
	}
	if t.Worktree == nil {
		return api(ports.ErrChecksRequired)
	}
	wt := atoruntime.Worktree(*t.Worktree)
	if err := verification.RequireCheckFiles(ctx, a.Products, wt, t.Spec); err != nil {
		return err
	}
	p, err := a.Products.Snapshot(ctx, wt)
	if err != nil {
		return err
	}
	return task.ValidateAcceptance(t, &p.ID, nil, nil, nil)
}

// AcceptStandalone uses the existing Git witness and SQLite compare-and-set.
func (a *Local) AcceptStandalone(ctx context.Context, expected ports.TaskRecord, req ports.AcceptRequest) (ports.ControlReceipt, error) {
	binding := expected.Summary.Task
	if saved, err := a.replayAcceptance(ctx, binding, req); err != nil {
		return ports.ControlReceipt{}, err
	} else if saved != nil {
		return *saved, nil
	}
	if a.Locks == nil {
		return ports.ControlReceipt{}, api(ports.ErrUnsupportedCapability)
	}
	path, err := atoruntime.WorktreeLockPath(a.StateRoot, binding.ID)
	if err != nil {
		return ports.ControlReceipt{}, err
	}
	lease, err := a.Locks.Acquire(ctx, path, true)
	if err != nil {
		return ports.ControlReceipt{}, err
	}
	defer lease.Release()
	if err = a.checkAcceptance(ctx, expected, req); err != nil {
		if saved, readErr := a.replayAcceptance(ctx, binding, req); readErr != nil {
			return ports.ControlReceipt{}, readErr
		} else if saved != nil {
			return *saved, nil
		}
		return ports.ControlReceipt{}, err
	}
	return a.Control.RecordAcceptance(ctx, expected, req)
}
