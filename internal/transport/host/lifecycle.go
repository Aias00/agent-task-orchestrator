package host

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

func (q *LocalQueries) Lifecycle(ctx context.Context, c ports.Caller, req ports.LifecycleRequest) (ports.LifecycleView, error) {
	target := ports.TaskTarget{TaskID: req.TaskID}
	scope, err := q.Auth.Authorize(ctx, ports.AuthorityRequest{Caller: c, Operation: ports.OpTrace, Task: &target})
	if err != nil {
		return ports.LifecycleView{}, err
	}
	if scope.Task == nil || scope.Task.ID != req.TaskID {
		return ports.LifecycleView{}, contract.Error(ports.ErrNotFound, nil)
	}
	b := *scope.Task
	var p *ports.ParentSnapshot
	var ch *ports.ChildSnapshot
	if b.Kind != ports.StandaloneTask {
		if q.Parent == nil {
			return ports.LifecycleView{}, contract.Error(ports.ErrUnsupportedCapability, nil)
		}
		if b.Kind == ports.ParentTask {
			value, err := q.Parent.Service.Authority.Parent(ctx, b.ID)
			if err != nil {
				return ports.LifecycleView{}, err
			}
			p = &value
		} else {
			value, child, err := q.Parent.Service.Target(ctx, c, ports.OpTrace, target, "")
			if err != nil {
				return ports.LifecycleView{}, err
			}
			p, ch = &value, child
		}
	}
	out := record.LifecycleView(b, p, ch)
	if p != nil && (req.Source == "" || req.Source == "dag") {
		parents, ok := q.Parent.Service.Authority.(*sqlite.Parents)
		if !ok {
			return out, contract.Error(ports.ErrUnsupportedCapability, nil)
		}
		var member ports.TaskID
		if ch != nil {
			member = b.ID
		}
		page, err := parents.LifecycleParent(ctx, p.Task.ID, member, req.RunID, req.Cursor, req.Limit)
		if err != nil {
			return out, err
		}
		out.Sources["dag"] = page
	}
	if b.Kind == ports.ParentTask {
		return out, nil
	}
	row, run, err := q.Store.WatchdogTarget(ctx, b.ID)
	if record.Is(err, ports.ErrNotFound) && p != nil {
		out.RuntimeEvidence = "absent"
		return out, nil
	}
	if err != nil {
		return out, err
	}
	if p == nil {
		out.Origin, out.State, out.RunID = record.LifecycleOrigin(row.Origin.Kind), string(row.Summary.State), runID(run)
		out.Stop = &row.Stop
	}
	if req.Source == "" || req.Source == "runtime" {
		page, err := q.Store.LifecycleEvents(ctx, b.ID, req.RunID, req.Cursor, req.Limit)
		if err != nil {
			return out, err
		}
		out.Sources["runtime"] = page
		if len(page.Entries) != 0 {
			out.RuntimeEvidence = "observed"
		} else {
			out.RuntimeEvidence = "not_reported"
		}
	}
	return out, nil
}

func (q *LocalQueries) LifecycleTask(ctx context.Context, c ports.Caller, id ports.RunID) (ports.TaskID, error) {
	run, err := q.Store.Run(ctx, id)
	if err != nil {
		return "", err
	}
	taskID := run.Binding.Task.ID
	if err := q.authorize(ctx, c, ports.OpTrace, &ports.TaskTarget{TaskID: taskID}, nil); err != nil {
		return "", err
	}
	return taskID, nil
}

func (h *RuntimeHost) ReadLifecycle(ctx context.Context, stream ports.LifecycleStream, limit int) (ports.LifecycleNodePage, error) {
	var out ports.LifecycleNodePage
	if h.Node == nil || *h.Node != stream.Node {
		return out, contract.Error(ports.ErrNodeIdentityMismatch, nil)
	}
	row, run, err := h.Queries.Store.WatchdogTarget(ctx, stream.LocalTask)
	if record.Is(err, ports.ErrNotFound) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	if stream.ParentID == nil && row.Origin.Kind != "cluster" && row.Origin.Kind != "cluster_host_git" ||
		stream.ParentID != nil && row.Origin.Kind != "child_task" {
		return out, contract.Error(ports.ErrBindingChanged, nil)
	}
	out.Present = true
	out.LifecyclePage, err = h.Queries.Store.LifecycleEvents(ctx, stream.LocalTask, nil, stream.Cursor, limit)
	if err == nil && (run == nil || run.State == ports.RunSettled) {
		out.Idle, err = h.Queries.Store.RuntimeIdle(ctx, stream.LocalTask, runID(run))
		out.Unresolved = err == nil && !out.Idle
	}
	return out, err
}

// ResolveIngress recovers links after an interrupted reply using only
// owner records. The original transport outcome remains pending.
func (q *LocalQueries) ResolveIngress(ctx context.Context, c ports.Caller, a ports.IngressAttempt) (ports.IngressAttempt, error) {
	if c != auth.LocalCaller() || a.Outcome != "pending" || a.RunID != "" {
		return a, nil
	}
	id, run, operation, err := q.Store.IngressRun(ctx, a.ID, a.TaskID)
	if err != nil {
		return a, err
	}
	if id != "" {
		a.TaskID, a.RunID = id, run
	} else if a.TaskID == "" && q.Parent != nil {
		if store, ok := q.Parent.Service.Authority.(*sqlite.Parents); ok {
			a.TaskID, operation, err = store.IngressParent(ctx, a.ID)
		}
	}
	if a.LogicalID == "" && contract.ValidID(operation, "op") {
		a.LogicalID = operation
	}
	return a, err
}
