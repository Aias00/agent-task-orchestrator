package cluster

import (
	"context"
	"database/sql"
	"errors"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/jackc/pgx/v5"
)

type PrincipalGrant struct {
	ManagedNodes           map[ports.NodeID]bool
	WorkerMaintenanceNodes map[ports.NodeID]bool
	Scopes                 map[ports.Scope]bool
	Repositories           map[ports.NodeID]map[ports.RepoAlias]bool
}

type Grants struct {
	Authority  ServiceAuthority
	Principals map[ports.PrincipalID]PrincipalGrant
}

var _ ports.Authorizer = Grants{}

func missing(err error) bool {
	return errorCode(err) == ports.ErrNotFound || errors.Is(err, pgx.ErrNoRows) || errors.Is(err, sql.ErrNoRows)
}

func (a Grants) Authorize(ctx context.Context, r ports.AuthorityRequest) (ports.AuthorizedScope, error) {
	var out ports.AuthorizedScope
	c := r.Caller
	p, known := a.Principals[c.Principal]
	op, registered := catalog.LocalOperations[r.Operation]
	if !known || c.Authority != ports.ClusterAuthority || !registered || !catalog.AllowsScope(ports.ClusterAuthority, r.Operation, p.Scopes) ||
		(c.Origin != ports.OriginCLI && c.Origin != ports.OriginREST && c.Origin != ports.OriginMCP) {
		return out, contract.Error(ports.ErrForbidden, nil)
	}
	out.Principal, out.Scope = c.Principal, op.Scope
	switch r.Operation {
	case ports.OpWorkerVersionUpgrade, ports.OpWorkerVersionStatus:
		if r.Node != nil && !p.WorkerMaintenanceNodes[*r.Node] || r.Node == nil && len(p.WorkerMaintenanceNodes) == 0 {
			return out, contract.Error(ports.ErrForbidden, nil)
		}
		return out, nil
	case ports.OpWorkerVersions, ports.OpWorkerVersionPreview:
		if r.Node != nil && p.WorkerMaintenanceNodes[*r.Node] {
			return out, nil
		}
	case ports.OpRepositoryProvision:
		if r.Node != nil && !p.ManagedNodes[*r.Node] || r.Node == nil && len(p.ManagedNodes) == 0 {
			return out, contract.Error(ports.ErrForbidden, nil)
		}
		return out, nil
	}
	if r.Node != nil || r.Task != nil {
		var err error
		p, err = a.principalGrant(ctx, c.Principal)
		if err != nil {
			return out, err
		}
	}

	if r.Node != nil && r.Repo != nil && !p.Repositories[*r.Node][*r.Repo] ||
		r.Node != nil && r.Repo == nil && len(p.Repositories[*r.Node]) == 0 {
		return out, contract.Error(ports.ErrNotFound, nil)
	}
	if r.Task == nil {
		return out, nil
	}
	id := r.Task.TaskID
	if err := contract.RequireID(string(id), "task"); err != nil {
		return out, err
	}
	member, err := a.Authority.ResolveMember(ctx, id)
	if err != nil {
		return out, err
	}
	parentID := id
	if member != nil {
		if member.ParentID == nil {
			return out, contract.Error(ports.ErrStateCorrupt, nil)
		}
		parentID = *member.ParentID
	}
	parent, err := a.Authority.Parent(ctx, parentID)
	if err == nil {
		owner := parent.Task.Owner == c.Principal
		human := p.Scopes[ports.ScopeHuman] && (op.Scope == ports.ScopeRead || op.Scope == ports.ScopeHuman)
		share, shared := ports.ProjectEvidence(ctx, c)
		shared = shared && ports.PermittedProjectEvidence(r.Operation) && share.Control.Authority == ports.ClusterAuthority &&
			share.Root == parent.Task.ID && share.Owner != "" && share.Owner == parent.Task.Owner
		if (!owner && !human && !shared) || !owner && (r.Operation == ports.OpReceiptAck || r.Operation == ports.OpReceipts) {
			return out, contract.Error(ports.ErrNotFound, nil)
		}
		for site, repo := range parent.Definition.NodeRepositories {
			if !p.Repositories[site][repo.Alias] {
				return out, contract.Error(ports.ErrNotFound, nil)
			}
		}
		if len(parent.Definition.NodeRepositories) == 0 {
			return out, contract.Error(ports.ErrBindingChanged, nil)
		}
		out.Task = &parent.Task
		if member != nil {
			out.Task = member
		}
		out.Repo = new(parent.Definition.NotificationRepository(out.Task.ChildName))
		return out, nil
	}
	if !missing(err) {
		return out, err
	}
	if member != nil {
		return out, contract.Error(ports.ErrStateCorrupt, nil)
	}
	t, err := a.Authority.ClusterTask(ctx, id)
	if err != nil {
		if missing(err) {
			return out, contract.Error(ports.ErrNotFound, nil)
		}
		return out, err
	}
	if !p.Repositories[t.Placement.Node.Node][t.Placement.Repo] {
		return out, contract.Error(ports.ErrNotFound, nil)
	}
	out.Task, out.Repo, out.Node = &t.Task, &t.Task.Repository, &t.Placement.Node
	return out, nil
}

func (a Grants) workerVisibility(ctx context.Context, id ports.PrincipalID) (map[ports.NodeID]bool, error) {
	p, err := a.principalGrant(ctx, id)
	if err != nil {
		return nil, err
	}
	out := make(map[ports.NodeID]bool)
	for node, repos := range p.Repositories {
		out[node] = len(repos) > 0
	}
	for node, enabled := range p.WorkerMaintenanceNodes {
		if enabled {
			out[node] = true
		}
	}
	return out, nil
}
