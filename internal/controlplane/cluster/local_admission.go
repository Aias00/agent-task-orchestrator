package cluster

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func (s Service) bindLocalSubmission(ctx context.Context, caller ports.Caller, q *ports.SubmitRequest, local *Node, isParent bool) (ports.Repository, error) {
	if q.After != "" || (q.Foreground && isParent) {
		return ports.Repository{}, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	if q.RepoAlias == "" && q.LocalRepoPath != "" {
		for alias, repo := range local.Repositories {
			if repo.Root == q.LocalRepoPath {
				if q.RepoAlias != "" {
					return ports.Repository{}, contract.Error(ports.ErrInvalidRepo, nil)
				}
				q.RepoAlias = alias
			}
		}
	}
	if q.RepoAlias == "" {
		return ports.Repository{}, contract.Error(ports.ErrInvalidRepo, nil)
	}
	q.Node = new(local.Binding.Node)
	if want := q.ExpectedNodeInstances[*q.Node]; want != "" && want != local.Binding.Instance {
		return ports.Repository{}, contract.Error(ports.ErrBindingChanged, nil)
	}
	if _, err := s.authorize(ctx, caller, ports.OpSubmit, nil, &q.RepoAlias, q.Node); err != nil {
		return ports.Repository{}, err
	}
	// Durable retries still require the registered identity, but do not
	// require a live validation endpoint or an available execution slot.
	site, err := (RemoteBackend{Inventory: s.Authority}).node(ctx, *q.Node)
	if err != nil {
		return ports.Repository{}, err
	}
	if site.Binding != local.Binding {
		return ports.Repository{}, contract.Error(ports.ErrBindingChanged, nil)
	}
	repo, err := local.lookupRepository(ctx, q.RepoAlias)
	if err != nil {
		return ports.Repository{}, err
	}
	if repo.Alias != q.RepoAlias || repo.Root == "" || repo.Key == "" ||
		(q.LocalRepoPath != "" && q.LocalRepoPath != repo.Root) || (q.ExpectedRepository != nil && *q.ExpectedRepository != repo) {
		return ports.Repository{}, contract.Error(ports.ErrBindingChanged, nil)
	}
	return repo, nil
}

func (s Service) normalizeLocal(ctx context.Context, caller ports.Caller, source ports.SpecSource, local *Node, repo ports.Repository, isParent bool) (ports.ValidationReceipt, *ports.NodeBinding, error) {
	var out ports.ValidationReceipt
	id := local.Binding.Node
	site, err := s.healthNode(ctx, caller, ports.OpSubmit, source, id)
	if err != nil {
		return out, nil, err
	}
	if site.Binding != local.Binding || local.Codec == nil ||
		site.Runtime.Binding == nil || *site.Runtime.Binding != site.Binding {
		return out, nil, contract.Error(ports.ErrBindingChanged, nil)
	}

	// Normalize a local contract in-process. Keeping Node unset here permits
	// freezing local check files without accepting them over the node RPC.
	source.Node = nil
	request := ports.SpecNormalization{Source: source, Repository: repo}
	validate := func(spec ports.FrozenSpec, final bool) error {
		if spec.Repo != repo {
			return contract.Error(ports.ErrBindingChanged, nil)
		}
		if local.ValidatePlacement != nil {
			return local.ValidatePlacement(ctx, spec, final)
		}
		return nil
	}
	if !isParent {
		var spec ports.FrozenSpec
		if contract.IsWorkspace(local.WorkspaceDir, repo) {
			spec, _, err = contract.NormalizeWorkspace(source, repo)
		} else {
			spec, err = local.Codec.NormalizeTask(ctx, request)
		}
		if err != nil {
			return out, nil, err
		}
		if err := validate(spec, false); err != nil {
			return out, nil, err
		}
		out.Spec = &spec
		return out, &site.Binding, nil
	}
	if s.StandaloneOnly {
		return out, nil, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	plan, err := local.Codec.NormalizeParent(ctx, request)
	if err != nil {
		return out, nil, err
	}
	// A local DAG has implicit sites. Freeze each one before the admission
	// transaction so restart never needs the submitting process's identity.
	plan.Integration, plan.FinalExecution = &id, &id
	for i := range plan.Children {
		plan.Children[i].Execution = &id
		if err := validate(plan.Children[i].Spec, false); err != nil {
			return out, nil, err
		}
	}
	if err := validate(plan.Spec, true); err != nil {
		return out, nil, err
	}
	caps, err := placementCapabilities(site.Binding, *site.Runtime, site.Capabilities)
	if err != nil {
		return out, nil, err
	}
	definition, err := contract.AssembleClusterParent(repo.Alias, plan, map[ports.NodeID]ports.ParentDefinition{id: plan}, map[ports.NodeID]ports.JSONDocument{id: caps})
	if err != nil {
		return out, nil, err
	}
	out.Parent = &definition
	return out, nil, nil
}
