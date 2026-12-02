package host

import (
	"context"
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
)

// LocalTrust authorizes trusted @local CLI callers against durable task rows.
type LocalTrust struct {
	Rows    ports.TaskRows
	Repos   map[ports.RepoAlias]ports.Repository
	Parents ports.ParentAuthority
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
	remote := c.Origin != ports.OriginCLI
	p, ok := auth.PrincipalFromContext(ctx)
	if remote && (!ok || p.Name != c.Principal || p.Authority != c.Authority || !p.HasScope(r.Operation) ||
		auth.NetworkCaller(p, c.Origin, c.Authority).DSHSession != c.DSHSession) {
		return out, contract.Error(ports.ErrForbidden, nil)
	}
	if remote && ports.CommandKind(r.Operation).StandaloneMaintenance() && (c.Origin != ports.OriginREST || !p.LocalMaintenance) {
		return out, contract.Error(ports.ErrForbidden, nil)
	}
	out.Principal, out.Scope = c.Principal, meta.Scope
	if r.Repo != nil {
		repo, ok := a.Repos[*r.Repo]
		if !ok || remote && !p.Repos[*r.Repo] {
			return out, contract.Error(ports.ErrNotFound, nil)
		}
		out.Repo = &repo
	}
	if r.Task == nil {
		return out, nil
	}
	if err := contract.RequireID(string(r.Task.TaskID), "task"); err != nil {
		return out, err
	}
	id := r.Task.TaskID
	if a.Parents != nil {
		member, err := a.Parents.ResolveMember(ctx, id)
		if err != nil {
			return out, err
		}
		parentID := id
		if member != nil {
			if member.ParentID == nil {
				return out, contract.Error(ports.ErrStateCorrupt, &id)
			}
			parentID = *member.ParentID
		}
		snapshot, err := a.Parents.Parent(ctx, parentID)
		if err == nil {
			if remote && !a.visible(snapshot.Task.Repository, p) || out.Repo != nil && !repoMatches(*out.Repo, snapshot.Task.Repository) {
				return out, contract.Error(ports.ErrNotFound, nil)
			}
			out.Task = &snapshot.Task
			if member != nil {
				out.Task = member
			}
			return out, nil
		}
		var api *ports.APIError
		if !errors.As(err, &api) || api.Code != ports.ErrNotFound || member != nil {
			return out, err
		}
	}
	row, err := a.Rows.Task(ctx, id)
	if err != nil {
		return out, err
	}
	if r.Task.ChildTaskID != nil {
		return out, contract.Error(ports.ErrParentTaskControl, &r.Task.TaskID)
	}
	if remote && !a.visible(row.Summary.Task.Repository, p) {
		return out, contract.Error(ports.ErrNotFound, nil)
	}
	out.Task = &row.Summary.Task
	if out.Repo != nil && !repoMatches(*out.Repo, row.Summary.Task.Repository) {
		return out, contract.Error(ports.ErrBindingChanged, &r.Task.TaskID)
	}
	return out, nil
}

func repoMatches(a, b ports.Repository) bool {
	return a.Root == b.Root && a.Key == b.Key
}

func (a LocalTrust) visible(bound ports.Repository, p auth.Principal) bool {
	for alias := range p.Repos {
		if repo, ok := a.Repos[alias]; ok && repoMatches(repo, bound) {
			return true
		}
	}
	return false
}
