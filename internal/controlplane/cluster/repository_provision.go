package cluster

import (
	"context"
	"maps"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/credential"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type repositoryProvisionRPC interface {
	ProvisionRepository(context.Context, ports.NodeBinding, ports.ManagedRepository) (ports.Repository, error)
}

type managedRepositoryAuthority interface {
	ProvisionRepository(context.Context, ports.RequestIntent, ports.NodeBinding, ports.ManagedRepository, func(context.Context) (ports.Repository, error)) (ports.RepositoryRegistration, error)
	ManagedRepositoryGrants(context.Context, ports.PrincipalID) (map[ports.NodeID]map[ports.RepoAlias]bool, error)
}

func (s Service) ProvisionRepository(ctx context.Context, caller ports.Caller, q ports.RepositoryProvision) (ports.RepositoryRegistration, error) {
	var out ports.RepositoryRegistration
	if _, err := s.authorize(ctx, caller, ports.OpRepositoryProvision, nil, nil, &q.Node); err != nil {
		return out, err
	}
	if !contract.ValidAlias(string(q.Node)) {
		return out, contract.Error(ports.ErrUsage, nil)
	}
	remote, err := contract.ManagedRemote(q.Remote)
	if err != nil {
		return out, err
	}
	if credential.Contains(remote) {
		return out, contract.Error(ports.ErrInvalidRepo, nil)
	}
	for _, secret := range s.protectedValues() {
		if secret != "" && contains(remote, secret) {
			return out, contract.Error(ports.ErrInvalidRepo, nil)
		}
	}
	intent, err := s.request(caller, ports.OpRepositoryProvision, &q.Key, nil, map[string]any{"node": q.Node, "remote": remote})
	if err != nil {
		return out, err
	}
	store, ok := s.Authority.(managedRepositoryAuthority)
	rpc, supported := s.NodesRPC.(repositoryProvisionRPC)
	if !ok || !supported {
		return out, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	node, err := (RemoteBackend{Inventory: s.Authority}).node(ctx, q.Node)
	if err != nil {
		return out, err
	}
	contract.NoteIntent(ctx, intent)
	request := ports.ManagedRepository{Owner: caller.Principal, Alias: contract.ManagedRepoAlias(caller.Principal, remote), Remote: remote}
	call, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	return store.ProvisionRepository(call, intent, node.Binding, request, func(c context.Context) (ports.Repository, error) {
		if !node.Current || !node.Ready {
			return ports.Repository{}, contract.Error(ports.ErrNodeUnavailable, nil)
		}
		return rpc.ProvisionRepository(c, node.Binding, request)
	})
}

func (n *Node) ProvisionRepository(ctx context.Context, binding ports.NodeBinding, q ports.ManagedRepository) (ports.Repository, error) {
	if err := n.verifyBinding(binding, false); err != nil {
		return ports.Repository{}, err
	}
	if n.ManagedRoot == "" {
		return ports.Repository{}, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	if _, configured := n.Repositories[q.Alias]; configured {
		return ports.Repository{}, contract.Error(ports.ErrBindingChanged, nil)
	}
	ctx, cancel := context.WithTimeout(ctx, 75*time.Second)
	defer cancel()
	n.provisionMu.Lock()
	defer n.provisionMu.Unlock()
	if err := ctx.Err(); err != nil {
		return ports.Repository{}, err
	}
	return gitops.ProvisionManagedRepository(ctx, n.ManagedRoot, q)
}

func (n *Node) lookupRepository(ctx context.Context, alias ports.RepoAlias) (ports.Repository, error) {
	if repo, ok := n.Repositories[alias]; ok {
		return repo, nil
	}
	if n.ManagedRoot != "" && contract.IsManagedRepoAlias(alias) {
		return gitops.OpenManagedRepository(ctx, n.ManagedRoot, alias)
	}
	return ports.Repository{}, contract.Error(ports.ErrInvalidRepo, nil)
}

func (n *Node) autoFetchPolicy(alias ports.RepoAlias) AutoFetchPolicy {
	if _, configured := n.Repositories[alias]; !configured && n.ManagedRoot != "" && contract.IsManagedRepoAlias(alias) {
		// Managed aliases follow the node's default fetch policy and always
		// use their bound origin. An explicit static list stays closed.
		p := n.AutoFetch
		if p.enabled(alias) {
			p.Enabled, p.Repositories, p.Remote = true, []ports.RepoAlias{alias}, "origin"
		}
		return p
	}
	return n.AutoFetch
}

func (a Grants) principalGrant(ctx context.Context, id ports.PrincipalID) (PrincipalGrant, error) {
	p := a.Principals[id]
	if len(p.ManagedNodes) == 0 {
		return p, nil
	}
	store, ok := a.Authority.(managedRepositoryAuthority)
	if !ok {
		return p, nil
	}
	dynamic, err := store.ManagedRepositoryGrants(ctx, id)
	if err != nil {
		return p, err
	}
	p.Repositories = maps.Clone(p.Repositories)
	if p.Repositories == nil {
		p.Repositories = map[ports.NodeID]map[ports.RepoAlias]bool{}
	}
	for node, repos := range dynamic {
		if p.ManagedNodes[node] {
			maps.Copy(repos, p.Repositories[node])
			p.Repositories[node] = repos
		}
	}
	return p, nil
}
