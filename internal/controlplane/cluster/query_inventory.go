package cluster

import (
	"context"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func (s Service) RuntimeStatus(ctx context.Context, c ports.Caller) (ports.RuntimeReport, error) {
	if _, err := s.authorize(ctx, c, ports.OpRuntimeStatus, nil, nil, nil); err != nil {
		return ports.RuntimeReport{}, err
	}
	return s.Authority.RuntimeInventory(ctx)
}

func (s Service) Nodes(ctx context.Context, c ports.Caller) ([]ports.NodeObservation, error) {
	if _, err := s.authorize(ctx, c, ports.OpNodes, nil, nil, nil); err != nil {
		return nil, err
	}
	nodes, err := s.Authority.NodeInventory(ctx)
	if err != nil {
		return nil, err
	}
	out := []ports.NodeObservation{}
	for _, n := range nodes {
		repos := []ports.RepoAlias{}
		for _, repo := range n.Repositories {
			if _, err = s.authorize(ctx, c, ports.OpNodes, nil, &repo, &n.Binding.Node); err == nil {
				repos = append(repos, repo)
			} else if !missing(err) {
				return nil, err
			}
		}
		if len(repos) == 0 && (s.LocalSite == nil || n.Binding != s.LocalSite.Binding || c.Principal != "@local" || c.Origin != ports.OriginCLI) {
			continue
		}
		n.Repositories = repos
		var states []ports.RepositoryState
		for _, state := range n.RepositoryStates {
			if slices.Contains(repos, state.Alias) {
				states = append(states, state)
			}
		}
		n.RepositoryStates = states
		witnesses := []ports.CapabilityWitness{}
		for _, w := range n.Capabilities.Witnesses {
			if !n.Current || !n.Ready || !record.BoundCapability(w, n.Binding) ||
				!slices.Contains(repos, w.Binding.Task.Repository.Alias) {
				continue
			}
			target := ports.TaskTarget{TaskID: w.Binding.Task.ID}
			scope, authErr := s.authorize(ctx, c, ports.OpNodes, &target, nil, nil)
			if err = authErr; err != nil {
				if missing(err) || errorCode(err) == ports.ErrForbidden {
					continue
				}
				return nil, err
			}
			if scope.Task == nil || scope.Task.ID != w.Binding.Task.ID {
				continue
			}
			if scope.Node != nil && *scope.Node != n.Binding ||
				scope.Repo != nil && scope.Repo.Alias != w.Binding.Task.Repository.Alias ||
				scope.Task.Generation != nil && !record.Equal(scope.Task.Generation, w.Binding.Task.Generation) {
				continue
			}
			w.Binding.Task = publicTask(w.Binding.Task)
			w.Native = nil
			witnesses = append(witnesses, w)
		}
		n.Capabilities.Witnesses = witnesses
		n.Capabilities = record.PublicCapabilities(n.Capabilities, n.Binding)
		authorized, err := s.authorizedNodeReceipts(ctx, c, ports.OpNodes, n, repos)
		if err != nil {
			return nil, err
		}
		n.Capabilities.WorkerReceipts = authorized
		out = append(out, n)
	}
	return out, nil
}

func (s Service) authorizedNodeReceipts(ctx context.Context, c ports.Caller, op ports.Operation, n ports.NodeObservation, repos []ports.RepoAlias) ([]ports.WorkerDiagnosticReceipt, error) {
	var out []ports.WorkerDiagnosticReceipt
	for _, receipt := range n.Capabilities.WorkerReceipts {
		if !slices.Contains(repos, receipt.Repository) {
			continue
		}
		target := ports.TaskTarget{TaskID: receipt.Task}
		scope, err := s.authorize(ctx, c, op, &target, &receipt.Repository, &n.Binding.Node)
		if err != nil {
			if missing(err) || errorCode(err) == ports.ErrForbidden {
				continue
			}
			return nil, err
		}
		if scope.Task == nil || scope.Task.ID != receipt.Task ||
			!record.Equal(scope.Task.Generation, receipt.Generation) ||
			scope.Node != nil && *scope.Node != n.Binding ||
			scope.Task.Node != nil && *scope.Task.Node != n.Binding ||
			scope.Repo != nil && scope.Repo.Alias != receipt.Repository ||
			scope.Task.Repository.Alias != "" && scope.Task.Repository.Alias != receipt.Repository {
			continue
		}
		out = append(out, receipt)
	}
	return out, nil
}

func (s Service) Repositories(ctx context.Context, c ports.Caller) ([]ports.RepoAlias, error) {
	if _, err := s.authorize(ctx, c, ports.OpRepositories, nil, nil, nil); err != nil {
		return nil, err
	}
	nodes, err := s.Nodes(ctx, c)
	if err != nil {
		return nil, err
	}
	out := []ports.RepoAlias{}
	for _, n := range nodes {
		out = append(out, n.Repositories...)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

func (s Service) Binding(ctx context.Context, c ports.Caller, id ports.TaskID) (ports.AgentBinding, error) {
	var out ports.AgentBinding
	b, p, ch, err := s.target(ctx, c, ports.OpStatus, ports.TaskTarget{TaskID: id}, "")
	if err != nil {
		return out, err
	}
	var spec ports.FrozenSpec
	if p == nil {
		t, err := s.Authority.ClusterTask(ctx, b.ID)
		if err != nil {
			return out, err
		}
		spec = t.Spec
	} else if ch == nil {
		spec = p.Definition.Spec
	} else {
		d, err := definition(*p, ch.Task.ChildName)
		if err != nil {
			return out, err
		}
		spec = d.Spec
	}
	return ports.AgentBinding{TaskID: id, Worker: spec.Contract.Agent, Reviewer: spec.Reviewer}, nil
}
