package host

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
)

// LocalTrust authorizes trusted @local CLI callers against durable task rows.
type LocalTrust struct {
	Rows ports.TaskRows
}

var _ ports.Authorizer = LocalTrust{}

func (a LocalTrust) Authorize(ctx context.Context, r ports.AuthorityRequest) (ports.AuthorizedScope, error) {
	var out ports.AuthorizedScope
	c := r.Caller
	meta, ok := catalog.LocalOperations[r.Operation]
	if !ok {
		return out, contract.Error(ports.ErrNotFound, nil)
	}
	if c.Authority != ports.LocalAuthority || c.Principal == "" {
		return out, contract.Error(ports.ErrForbidden, nil)
	}
	if c.Principal != "@local" && c.Origin == ports.OriginCLI {
		return out, contract.Error(ports.ErrForbidden, nil)
	}
	out.Principal, out.Scope = c.Principal, meta.Scope
	if r.Task == nil {
		return out, nil
	}
	if err := contract.RequireID(string(r.Task.TaskID), "task"); err != nil {
		return out, err
	}
	row, err := a.Rows.Task(ctx, r.Task.TaskID)
	if err != nil {
		return out, err
	}
	if r.Task.ChildTaskID != nil {
		return out, contract.Error(ports.ErrParentTaskControl, &r.Task.TaskID)
	}
	out.Task = &row.Summary.Task
	if r.Repo != nil && row.Summary.Task.Repository.Alias != *r.Repo {
		return out, contract.Error(ports.ErrBindingChanged, &r.Task.TaskID)
	}
	return out, nil
}
