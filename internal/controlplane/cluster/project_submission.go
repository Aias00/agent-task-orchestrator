package cluster

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func (s Service) PrepareProjectSubmission(ctx context.Context, caller ports.Caller, source ports.SpecSource) (*ports.Repository, error) {
	if _, err := s.authorize(ctx, caller, ports.OpSubmit, nil, nil, nil); err != nil {
		return nil, err
	}
	if err := s.checkSubmissionDocument(source.RawSpec); err != nil {
		return nil, err
	}
	if err := s.ActionPolicy.Require(ports.PolicyTaskAdmission, nil); err != nil {
		return nil, err
	}
	if s.LocalSite != nil {
		if source.Node != nil || source.LocalRepoPath != "" || source.SpecDirectory != "" {
			return nil, contract.Error(ports.ErrUsage, nil)
		}
		parent, err := contract.IsParentSpec(source.RawSpec)
		if err != nil {
			return nil, err
		}
		q := ports.SubmitRequest{SpecSource: source}
		repo, err := s.bindLocalSubmission(ctx, caller, &q, s.LocalSite, parent)
		if err != nil {
			return nil, err
		}
		if _, _, err = s.normalizeLocal(ctx, caller, ports.OpSubmit, source, s.LocalSite, repo, parent); err != nil {
			return nil, err
		}
		return &repo, nil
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
	if q.Foreground || q.LocalRepoPath != "" || q.SpecDirectory != "" {
		return nil, contract.Error(ports.ErrUsage, nil)
	}
	var bound ports.Repository
	if s.LocalSite != nil {
		if q.Node != nil {
			return nil, contract.Error(ports.ErrUsage, nil)
		}
		bound, err = s.bindLocalSubmission(ctx, caller, &q, s.LocalSite, isParent)
		if err != nil {
			return nil, err
		}
	} else if (q.Node == nil) != isParent || q.ExpectedRepository != nil {
		return nil, contract.Error(ports.ErrUsage, nil)
	}
	intent, err := s.submissionIntent(caller, q, s.LocalSite, bound)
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

func (s Service) LookupProjectResume(ctx context.Context, c ports.Caller, q ports.ResumeRequest) (*ports.ControlReceipt, error) {
	id := q.Target.TaskID
	if !q.Automatic || q.Key == nil || q.Target.ChildTaskID != nil || q.Foreground ||
		c.Authority != ports.ClusterAuthority || !contract.ValidID(string(id), "task") {
		return nil, contract.Error(ports.ErrUsage, nil)
	}
	args := map[string]any{"task_id": id, "automatic": true}
	if q.Expected != nil {
		args["expected_binding"] = q.Expected
	}
	intent, err := s.request(c, ports.OpResume, q.Key, &id, args)
	if err != nil {
		return nil, err
	}
	_, err = s.Authority.Parent(ctx, id)
	var receipt *ports.AdmissionReceipt
	switch {
	case err == nil:
		lookup, ok := s.Authority.(interface {
			FindParentControlRequest(context.Context, ports.RequestIntent) (*ports.AdmissionReceipt, error)
		})
		if !ok {
			return nil, contract.Error(ports.ErrUnsupportedCapability, nil)
		}
		receipt, err = lookup.FindParentControlRequest(ctx, intent)
	case missing(err):
		receipt, err = s.Authority.FindClusterRequest(ctx, intent)
	default:
		return nil, err
	}
	if err != nil || receipt == nil {
		return nil, err
	}
	return &ports.ControlReceipt{Task: publicTask(receipt.Task), Command: &receipt.Command.ID, State: ports.EffectPrepared}, nil
}

func (s Service) LookupProjectRepairResume(ctx context.Context, c ports.Caller, q ports.ResumeRequest) (*ports.ControlReceipt, error) {
	return s.LookupProjectResume(ctx, c, q)
}

func (s Service) ProjectRepairInputs(ctx context.Context, id ports.TaskID) ([]ports.InputRecord, error) {
	return s.Authority.ClusterInputs(ctx, id)
}
