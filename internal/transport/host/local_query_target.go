package host

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// readTarget resolves parent selectors through the durable parent authority.
func (q *LocalQueries) readTarget(ctx context.Context, c ports.Caller, op ports.Operation, target ports.TaskTarget, section string) (ports.TaskBinding, *ports.ParentSnapshot, *ports.ChildSnapshot, error) {
	scope, err := q.Auth.Authorize(ctx, ports.AuthorityRequest{Caller: c, Operation: op, Task: &target})
	if err != nil {
		return ports.TaskBinding{}, nil, nil, err
	}
	if scope.Task == nil {
		return ports.TaskBinding{}, nil, nil, contract.Error(ports.ErrNotFound, &target.TaskID)
	}
	if scope.Task.Kind == ports.StandaloneTask {
		return *scope.Task, nil, nil, nil
	}
	if q.Parent == nil {
		return ports.TaskBinding{}, nil, nil, contract.Error(ports.ErrParentTaskControl, &target.TaskID)
	}
	p, child, err := q.Parent.Service.Target(ctx, c, op, target, section)
	if err != nil {
		return ports.TaskBinding{}, nil, nil, err
	}
	if child != nil {
		return child.Task, &p, child, nil
	}
	return p.Task, &p, nil, nil
}
