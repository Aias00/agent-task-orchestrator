package application

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// NativeProjectTasks wires collaboration into the ATO task authority. For
// workers using server principals, Reload supplies current auth context for
// the frozen principal and origin, from host configuration or session policy.
type NativeProjectTasks struct {
	Authorizer ports.Authorizer
	Backend    NativeProjectSubmission
	Reload     func(context.Context, ports.Caller) (context.Context, error)
	SharedRead ProjectEvidenceGrant
}

type NativeProjectSubmission interface {
	PrepareProjectSubmission(context.Context, ports.Caller, ports.SpecSource) (*ports.Repository, error)
	Submit(context.Context, ports.Caller, ports.SubmitRequest) (ports.SubmissionReceipt, error)
	LookupProjectSubmission(context.Context, ports.Caller, ports.SubmitRequest) (*ports.TaskBinding, error)
}

var _ ProjectTaskAuthority = NativeProjectTasks{}
var _ ProjectEvidenceGrant = NativeProjectTasks{}
var _ NativeProjectSubmission = (*Local)(nil)

func (a NativeProjectTasks) AuthorizeTask(ctx context.Context, caller ports.Caller, target ports.TaskTarget, op ports.Operation) (ports.TaskBinding, error) {
	if a.Authorizer == nil {
		return ports.TaskBinding{}, api(ports.ErrUnsupportedCapability)
	}
	root := target.TaskID
	r, err := a.Authorizer.Authorize(ctx, ports.AuthorityRequest{Caller: caller, Task: &ports.TaskTarget{TaskID: root}, Operation: op})
	if err != nil {
		return ports.TaskBinding{}, err
	}
	if r.Task == nil || !rootTask(*r.Task) || r.Task.ID != root {
		return ports.TaskBinding{}, api(ports.ErrNotFound)
	}
	if target.ChildTaskID != nil {
		if r.Task.Kind != ports.ParentTask {
			return ports.TaskBinding{}, api(ports.ErrNotFound)
		}
		r, err = a.Authorizer.Authorize(ctx, ports.AuthorityRequest{Caller: caller, Task: &ports.TaskTarget{TaskID: *target.ChildTaskID}, Operation: op})
		if err != nil {
			return ports.TaskBinding{}, err
		}
		if r.Task == nil || !bindingForTarget(*r.Task, target) {
			return ports.TaskBinding{}, api(ports.ErrNotFound)
		}
	}
	return *r.Task, nil
}

func (a NativeProjectTasks) AuthorizeSharedTask(ctx context.Context, caller ports.Caller, grant ports.IssueTaskLink, target ports.TaskTarget, op ports.Operation) (ports.TaskBinding, error) {
	if a.SharedRead != nil {
		return a.SharedRead.AuthorizeSharedTask(ctx, caller, grant, target, op)
	}
	if !ports.PermittedProjectEvidence(op) || !grant.Shared || !grant.Primary || grant.Root != target.TaskID {
		return ports.TaskBinding{}, api(ports.ErrNotFound)
	}
	return a.AuthorizeTask(ports.WithProjectEvidence(ctx, caller, grant), caller, target, op)
}

func (a NativeProjectTasks) taskContext(ctx context.Context, c ports.Caller) (context.Context, error) {
	if a.Reload != nil {
		return a.Reload(ctx, c)
	}
	return ctx, nil
}

func (a NativeProjectTasks) Prepare(ctx context.Context, c ports.Caller, src ports.SpecSource) (*ports.Repository, error) {
	if a.Backend == nil {
		return nil, api(ports.ErrUnsupportedCapability)
	}
	ctx, err := a.taskContext(ctx, c)
	if err != nil {
		return nil, err
	}
	return a.Backend.PrepareProjectSubmission(ctx, c, src)
}

func (a NativeProjectTasks) Submit(ctx context.Context, c ports.Caller, request ports.SubmitRequest) (ports.SubmissionReceipt, error) {
	if a.Backend == nil {
		return ports.SubmissionReceipt{}, api(ports.ErrUnsupportedCapability)
	}
	ctx, err := a.taskContext(ctx, c)
	if err != nil {
		return ports.SubmissionReceipt{}, err
	}
	return a.Backend.Submit(ctx, c, request)
}

func (a NativeProjectTasks) Lookup(ctx context.Context, c ports.Caller, request ports.SubmitRequest) (*ports.TaskBinding, error) {
	if a.Backend == nil {
		return nil, api(ports.ErrUnsupportedCapability)
	}
	return a.Backend.LookupProjectSubmission(ctx, c, request)
}

func requireSubmissionRepository(actual ports.Repository, expected *ports.Repository) error {
	if expected != nil && actual != *expected {
		return api(ports.ErrBindingChanged)
	}
	return nil
}

func (a *Local) PrepareProjectSubmission(ctx context.Context, c ports.Caller, source ports.SpecSource) (*ports.Repository, error) {
	if c.Authority != ports.LocalAuthority || source.RepoAlias == "" || source.LocalRepoPath != "" || source.SpecDirectory != "" {
		return nil, api(ports.ErrUsage)
	}
	call, cancel := rpc(ctx)
	defer cancel()
	parent, err := contract.IsParentSpec(source.RawSpec)
	if err != nil {
		return nil, err
	}
	repo, err := a.repository(call, c, ports.OpSubmit, source)
	if err != nil {
		return nil, err
	}
	if parent {
		cmd, ok := a.Parent.(*ParentCommands)
		if !ok {
			return nil, api(ports.ErrUnsupportedCapability)
		}
		_, err = cmd.validateSubmission(call, source, repo)
	} else {
		var spec ports.FrozenSpec
		spec, err = a.Codec.NormalizeTask(call, ports.SpecNormalization{Source: source, Repository: repo})
		if err == nil {
			err = a.preflight(call, spec)
		}
	}
	if err != nil {
		return nil, err
	}
	return &repo, nil
}

// LookupProjectSubmission verifies the native journal and its task row. It is
// for the host outbox only and does not resume a task or expose evidence.
func (a *Local) LookupProjectSubmission(ctx context.Context, c ports.Caller, q ports.SubmitRequest) (*ports.TaskBinding, error) {
	repo := q.ExpectedRepository
	if c.Authority != ports.LocalAuthority || q.Key == nil || repo == nil ||
		q.RepoAlias == "" || repo.Alias != q.RepoAlias || q.LocalRepoPath != "" || q.SpecDirectory != "" || q.Foreground {
		return nil, api(ports.ErrUsage)
	}
	parent, err := contract.IsParentSpec(q.RawSpec)
	if err != nil {
		return nil, err
	}
	args := map[string]any{"repo": repo.Alias, "spec": q.RawSpec}
	if !parent && trustedLocal(c) {
		args["foreground"] = false
	}
	i, err := intentFor(c, ports.OpSubmit, q.Key, args, repo, nil)
	if err != nil {
		return nil, err
	}
	if parent {
		p, ok := a.Parent.(*ParentCommands)
		if !ok || p.Service.Authority == nil {
			return nil, api(ports.ErrUnsupportedCapability)
		}
		snapshot, err := p.Service.Authority.FindParentRequest(ctx, *i)
		if err != nil || snapshot == nil {
			return nil, err
		}
		return &snapshot.Task, nil
	}
	if a.Journal == nil || a.Rows == nil {
		return nil, api(ports.ErrUnsupportedCapability)
	}
	request, err := a.Journal.FindRequest(ctx, *i)
	if err != nil || request == nil {
		return nil, err
	}
	id := request.Intent.TaskID
	if id == nil || !contract.ValidID(string(*id), "task") {
		return nil, api(ports.ErrStateCorrupt)
	}
	task, err := a.Rows.Task(ctx, *id)
	if isCode(err, ports.ErrNotFound) && request.State == ports.EffectUnknown {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	binding := task.Summary.Task
	binding.Repository.Alias = repo.Alias
	if !rootTask(binding) || binding.ID != *id || binding.Repository != *repo {
		return nil, api(ports.ErrBindingChanged)
	}
	if request.State == ports.EffectUnknown {
		if _, err := a.preparedRequest(ctx, binding, *request); err != nil {
			return nil, err
		}
	} else if _, err := readRetained(*request, decodeSubmit(binding)); err != nil {
		return nil, err
	}
	binding.Owner = c.Principal
	return &binding, nil
}
