package application

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/credential"
)

type TaskHistory struct {
	LocalSite *ports.NodeBinding
	Auth      ports.Authorizer
	Record    func(context.Context, ports.PrincipalID, ports.TaskHistoryRequest) (ports.TaskHistoryReceipt, error)
}

func (a TaskHistory) LocalBinding(ctx context.Context, caller ports.Caller, op ports.Operation, id ports.TaskID) (ports.TaskBinding, error) {
	if !trustedLocal(caller) {
		return ports.TaskBinding{}, api(ports.ErrForbidden)
	}
	scope, err := a.Auth.Authorize(ctx, ports.AuthorityRequest{Caller: caller, Operation: op, Task: &ports.TaskTarget{TaskID: id}})
	if err != nil {
		return ports.TaskBinding{}, err
	}
	if scope.Task == nil || scope.Task.ID != id {
		return ports.TaskBinding{}, api(ports.ErrClusterTaskConfigRequired)
	}
	if a.LocalSite != nil {
		if !ports.Equal(scope.Node, a.LocalSite) || scope.Task.Node != nil && !ports.Equal(scope.Task.Node, a.LocalSite) {
			return ports.TaskBinding{}, api(ports.ErrBindingChanged)
		}
	} else if scope.Task.Node != nil || scope.Task.LocalTaskID != nil {
		return ports.TaskBinding{}, api(ports.ErrClusterTaskConfigRequired)
	}
	return *scope.Task, nil
}

func (a TaskHistory) Apply(ctx context.Context, caller ports.Caller, req ports.TaskHistoryRequest) (ports.TaskHistoryReceipt, error) {
	var out ports.TaskHistoryReceipt
	if !trustedLocal(caller) {
		return out, api(ports.ErrForbidden)
	}
	if err := task.ValidateHistoryRequest(req); err != nil {
		return out, err
	}
	if credential.Contains(req.Reason) {
		return out, api(ports.ErrInvalidEvidence)
	}
	bound, err := a.LocalBinding(ctx, caller, ports.OpStatus, req.Task)
	if err != nil {
		return out, err
	}
	if req.By != "" {
		by, err := a.LocalBinding(ctx, caller, ports.OpStatus, req.By)
		if err != nil {
			return out, err
		}
		if !sameHistoryRepository(bound.Repository, by.Repository) {
			return out, api(ports.ErrBindingChanged)
		}
	}
	return a.Record(ctx, caller.Principal, req)
}

func sameHistoryRepository(a, b ports.Repository) bool {
	return a.Key != "" && a.Root != "" && a.Key == b.Key && a.Root == b.Root
}
