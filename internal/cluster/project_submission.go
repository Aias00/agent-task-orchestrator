package cluster

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func (s Service) PrepareProjectSubmission(ctx context.Context, caller ports.Caller, source ports.SpecSource) (*ports.Repository, error) {
	if _, err := s.authorize(ctx, caller, ports.OpSubmit, nil, nil, nil); err != nil {
		return nil, err
	}
	if err := s.checkSubmissionDocument(source.RawSpec); err != nil {
		return nil, err
	}
	// Native cluster admission owns its configuration, repository and node
	// bindings. The outbox retains the requested alias and placement.
	_, _, err := s.normalize(ctx, caller, ports.OpSubmit, source)
	return nil, err
}

// LookupProjectSubmission is an internal authority reconciliation operation.
// The host passes the exact frozen request. It performs no task action.
func (s Service) LookupProjectSubmission(ctx context.Context, caller ports.Caller, q ports.SubmitRequest) (*ports.TaskBinding, error) {
	isParent, err := contract.IsParentSpec(q.RawSpec)
	if err != nil {
		return nil, err
	}
	if q.Foreground || q.LocalRepoPath != "" || q.SpecDirectory != "" || (q.Node == nil) != isParent || q.ExpectedRepository != nil {
		return nil, contract.Error(ports.ErrUsage, nil)
	}
	args := map[string]any{"repo": q.RepoAlias, "spec": q.RawSpec}
	if q.Node != nil {
		args["node"] = *q.Node
	}
	intent, err := s.request(caller, ports.OpSubmit, q.Key, nil, args)
	if err != nil {
		return nil, err
	}
	if isParent {
		p, err := s.Authority.FindParentRequest(ctx, intent)
		if err != nil || p == nil {
			return nil, err
		}
		return &p.Task, nil
	}
	receipt, err := s.Authority.FindClusterRequest(ctx, intent)
	if err != nil || receipt == nil {
		return nil, err
	}
	return &receipt.Task, nil
}
