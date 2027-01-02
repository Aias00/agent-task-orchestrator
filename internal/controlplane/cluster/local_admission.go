package cluster

import (
	"context"
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// Project outbox reconciliation must reproduce the same frozen admission
// identity as the original command, including the bound local checkout.
func (s Service) submissionIntent(c ports.Caller, q ports.SubmitRequest, local *Node, repo ports.Repository) (ports.RequestIntent, error) {
	args := map[string]any{"spec": q.RawSpec, "repo": q.RepoAlias}
	if q.Node != nil {
		args["node"] = *q.Node
	}
	if local != nil {
		args["local_repository_key"] = repo.Key
		args["local_cluster"] = local.Binding.Cluster
		args["local_instance"] = local.Binding.Instance
		args["foreground"] = q.Foreground
		if q.After != "" {
			args["after_task_id"] = q.After
		}
		if q.RetryFrom != nil {
			args["retry_from"] = map[string]any{"task_id": q.RetryFrom.Task, "run_id": q.RetryFrom.Run, "commit": q.RetryFrom.Commit}
		}
		if q.SpecDirectory != "" {
			args["spec_directory"] = q.SpecDirectory
		}
	}
	return s.request(c, ports.OpSubmit, q.Key, nil, args)
}

func (s Service) bindLocalSubmission(ctx context.Context, caller ports.Caller, q *ports.SubmitRequest, local *Node, isParent bool) (ports.Repository, error) {
	if (q.After != "" && (q.Foreground || q.RetryFrom != nil)) || isParent && (q.Foreground || q.After != "" || q.RetryFrom != nil) {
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

// A graph with any explicit placement must pass full distributed
// placement validation. Never fill in an incomplete execution plan.
func implicitSite(source ports.SpecSource) (bool, error) {
	parent, err := contract.IsParentSpec(source.RawSpec)
	if err != nil || !parent {
		return !parent, err
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(source.RawSpec, &fields) != nil {
		return false, contract.Error(ports.ErrInvalidSpec, nil)
	}
	_, integration := fields["integration_node_id"]
	_, final := fields["final_node_id"]
	return !integration && !final, nil
}

func (s Service) validateEnrolled(ctx context.Context, caller ports.Caller, source ports.SpecSource) (ports.ValidationReceipt, error) {
	var empty ports.ValidationReceipt
	if source.LocalRepoPath != "" || source.SpecDirectory != "" || source.RepoAlias == "" || source.RetryFrom != nil {
		return empty, contract.Error(ports.ErrUsage, nil)
	}
	local := s.LocalSite
	if _, err := s.authorize(ctx, caller, ports.OpValidate, nil, &source.RepoAlias, &local.Binding.Node); err != nil {
		return empty, err
	}
	repo, err := local.lookupRepository(ctx, source.RepoAlias)
	if err != nil {
		return empty, err
	}
	parent, err := contract.IsParentSpec(source.RawSpec)
	if err != nil {
		return empty, err
	}
	v, site, err := s.normalizeLocal(ctx, caller, ports.OpValidate, source, local, repo, parent)
	if err != nil {
		return empty, err
	}
	if parent {
		v.Preview, err = contract.ParentValidationPreview(*v.Parent)
	} else {
		spec := *v.Spec
		if contract.IsWorkspace(local.WorkspaceDir, repo) {
			// The gateway's internal alias and seed are not a public Git binding.
			spec.Repo = ports.Repository{}
		}
		v.Preview, err = contract.ValidationPreview(spec, ports.SpecNormalization{Source: source, Repository: repo})
	}
	if err != nil {
		return empty, err
	}
	observed := map[ports.NodeID]ports.NodeObservation{site.Binding.Node: *site}
	return s.validationWithPreflight(ctx, caller, source.RepoAlias, v, observed)
}

func (s Service) normalizeLocal(ctx context.Context, caller ports.Caller, op ports.Operation, source ports.SpecSource, local *Node, repo ports.Repository, isParent bool) (ports.ValidationReceipt, *ports.NodeObservation, error) {
	var out ports.ValidationReceipt
	id := local.Binding.Node
	site, err := s.healthNode(ctx, caller, op, source, id)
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
		return out, &site, nil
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
	return out, &site, nil
}
