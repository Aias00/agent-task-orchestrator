package host

import (
	"context"
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
)

// LocalTrust authorizes trusted @local CLI callers against durable task rows.
type LocalTrust struct {
	Rows         ports.TaskRows
	Repos        map[ports.RepoAlias]ports.Repository
	Parents      ports.ParentAuthority
	WorkspaceDir string
}

var _ ports.Authorizer = LocalTrust{}

type taskAuthorityOnly struct{}

// WithoutExecutionReplicas narrows local reads when a controller is also
// queried. Workers can retain standalone execution rows after disconnection.
func WithoutExecutionReplicas(ctx context.Context) context.Context {
	return context.WithValue(ctx, taskAuthorityOnly{}, true)
}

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
	if remote && r.Workspace && !p.TaskWorkspaces {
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
			// Resolving a legacy member decodes its workflow before returning
			// a binding. It cannot belong to the standalone task namespace.
			if ctx.Value(taskAuthorityOnly{}) == true && ports.Is(err, ports.ErrLegacyTaskState) {
				return out, contract.Error(ports.ErrNotFound, nil)
			}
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
			if ctx.Value(taskAuthorityOnly{}) == true && snapshot.Mirror {
				return out, contract.Error(ports.ErrNotFound, nil)
			}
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
	if ctx.Value(taskAuthorityOnly{}) == true && (row.Summary.Task.Kind != ports.StandaloneTask ||
		row.Summary.Task.Node != nil || row.Origin.Kind == "cluster" || row.Origin.Kind == "cluster_host_git" ||
		row.Origin.Kind == "cluster_workflow" || row.Origin.Kind == "workflow") {
		return out, contract.Error(ports.ErrNotFound, nil)
	}
	if r.Task.ChildTaskID != nil {
		return out, contract.Error(ports.ErrParentTaskControl, &r.Task.TaskID)
	}
	if remote && !a.visibleTask(row.Summary.Task, p) && !a.workspaceEvidence(ctx, c, r.Operation, row.Summary.Task) {
		return out, contract.Error(ports.ErrNotFound, nil)
	}
	out.Task = &row.Summary.Task
	if a.workspaceOwnedBy(*out.Task, c.Principal) {
		out.Task.Owner = c.Principal
	}
	if out.Repo != nil && !repoMatches(*out.Repo, row.Summary.Task.Repository) {
		return out, contract.Error(ports.ErrBindingChanged, &r.Task.TaskID)
	}
	return out, nil
}

func repoMatches(a, b ports.Repository) bool {
	return a.Root == b.Root && a.Key == b.Key
}

func (a LocalTrust) visibleTask(task ports.TaskBinding, p auth.Principal) bool {
	if contract.IsWorkspace(a.WorkspaceDir, task.Repository) {
		if p.TaskWorkspaces && a.workspaceOwnedBy(task, p.Name) {
			return true
		}
		for owner := range p.WorkspaceOwners {
			if a.workspaceOwnedBy(task, owner) {
				return true
			}
		}
		return false
	}
	return a.visible(task.Repository, p)
}

func (a LocalTrust) workspaceOwnedBy(task ports.TaskBinding, owner ports.PrincipalID) bool {
	return task.Kind == ports.StandaloneTask && task.Node == nil &&
		repoMatches(task.Repository, contract.WorkspaceRepository(a.WorkspaceDir, owner, task.ID))
}

func (a LocalTrust) workspaceEvidence(ctx context.Context, caller ports.Caller, op ports.Operation, task ports.TaskBinding) bool {
	if !contract.IsWorkspace(a.WorkspaceDir, task.Repository) || !ports.PermittedProjectEvidence(op) {
		return false
	}
	link, ok := ports.ProjectEvidence(ctx, caller)
	return ok && link.Control.Authority == ports.LocalAuthority && link.Root == task.ID && a.workspaceOwnedBy(task, link.Owner)
}

func (a LocalTrust) visible(bound ports.Repository, p auth.Principal) bool {
	for alias := range p.Repos {
		if repo, ok := a.Repos[alias]; ok && repoMatches(repo, bound) {
			return true
		}
	}
	return false
}

// authorizeExecutionBoardBinding applies local policy to a binding already read
// from the authoritative ledger. The reader authorizes the root before members.
func (a LocalTrust) authorizeExecutionBoardBinding(ctx context.Context, caller ports.Caller, task ports.TaskBinding, op ports.Operation) (bool, error) {
	if _, err := a.Authorize(ctx, ports.AuthorityRequest{Caller: caller, Operation: op}); err != nil {
		var api *ports.APIError
		if errors.As(err, &api) && api.Code == ports.ErrForbidden {
			return false, nil
		}
		return false, err
	}
	if caller == auth.LocalCaller() {
		return true, nil
	}
	p, _ := auth.PrincipalFromContext(ctx)
	if task.Kind == ports.StandaloneTask {
		return a.visibleTask(task, p), nil
	}
	return a.visible(task.Repository, p), nil
}
