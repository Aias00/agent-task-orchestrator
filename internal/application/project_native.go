package application

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/parent"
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
	Queries    ports.TaskQueries
	Commands   ports.TaskCommands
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

// CheckProjectTaskRepo also handles local records saved before an alias was retained.
func (a NativeProjectTasks) CheckProjectTaskRepo(ctx context.Context, c ports.Caller, binding ports.TaskBinding, op ports.Operation, repo ports.RepoAlias) error {
	if binding.Repository.Alias != "" && binding.Repository.Alias != repo {
		return api(ports.ErrBindingChanged)
	}
	if c.Authority == ports.ClusterAuthority {
		if binding.Repository.Alias == repo {
			return nil
		}
		return api(ports.ErrBindingChanged)
	}
	if a.Authorizer == nil {
		return api(ports.ErrUnsupportedCapability)
	}
	scope, err := a.Authorizer.Authorize(ctx, ports.AuthorityRequest{Caller: c, Operation: op, Repo: &repo,
		Task: &ports.TaskTarget{TaskID: binding.ID}})
	if err != nil {
		return err
	}
	if scope.Repo == nil || scope.Repo.Alias != repo || scope.Repo.Key != binding.Repository.Key ||
		scope.Repo.Root != binding.Repository.Root {
		return api(ports.ErrBindingChanged)
	}
	return nil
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

func (a NativeProjectTasks) TriggerStatus(ctx context.Context, caller ports.Caller, target ports.TaskTarget) (ports.StatusView, error) {
	if a.Queries == nil {
		return ports.StatusView{}, api(ports.ErrUnsupportedCapability)
	}
	ctx, err := a.taskContext(ctx, caller)
	if err != nil {
		return ports.StatusView{}, err
	}
	if authority, ok := a.Backend.(interface {
		TriggerStatus(context.Context, ports.Caller, ports.TaskTarget) (ports.StatusView, error)
	}); ok {
		return authority.TriggerStatus(ctx, caller, target)
	}
	return a.Queries.Status(ctx, caller, ports.StatusRequest{Target: target})
}

func (a NativeProjectTasks) TriggerResume(ctx context.Context, caller ports.Caller, request ports.ResumeRequest) (ports.ControlReceipt, error) {
	if a.Commands == nil || !request.Automatic || request.Key == nil {
		return ports.ControlReceipt{}, api(ports.ErrUnsupportedCapability)
	}
	ctx, err := a.taskContext(ctx, caller)
	if err != nil {
		return ports.ControlReceipt{}, err
	}
	return a.Commands.Resume(ctx, caller, request)
}

func requireSubmissionRepository(actual ports.Repository, expected *ports.Repository) error {
	if expected != nil && actual != *expected {
		return api(ports.ErrBindingChanged)
	}
	return nil
}

func (a *Local) PrepareProjectSubmission(ctx context.Context, c ports.Caller, source ports.SpecSource) (*ports.Repository, error) {
	if c.Authority != ports.LocalAuthority || source.LocalRepoPath != "" || source.SpecDirectory != "" {
		return nil, api(ports.ErrUsage)
	}
	call, cancel := context.WithTimeout(ctx, placementTimeout)
	defer cancel()
	if a.workspaceSource(c, source) {
		if err := a.workspaceAuthorized(call, c, ports.OpSubmit, source); err != nil {
			return nil, err
		}
		_, _, err := a.workspaceSpec(source, ports.Repository{})
		return nil, err
	}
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
	workspace := a.workspaceSource(c, q.SpecSource)
	if c.Authority != ports.LocalAuthority || q.Key == nil ||
		workspace && (repo != nil || q.Node != nil) || !workspace && (repo == nil || repo.Alias != q.RepoAlias) ||
		q.LocalRepoPath != "" || q.SpecDirectory != "" || q.Foreground {
		return nil, api(ports.ErrUsage)
	}
	parent, err := contract.IsParentSpec(q.RawSpec)
	if err != nil {
		return nil, err
	}
	args := map[string]any{"spec": q.RawSpec}
	if repo != nil {
		args["repo"] = repo.Alias
	}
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
	if workspace {
		expected := contract.WorkspaceRepository(a.WorkspaceDir, c.Principal, *id)
		repo = &expected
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

// TriggerResumeReceipt reads the task authority after an ambiguous resume.
// The operation never creates a request or starts an executor.
func (a NativeProjectTasks) TriggerResumeReceipt(ctx context.Context, c ports.Caller, q ports.ResumeRequest) (*ports.ControlReceipt, error) {
	authority, ok := a.Backend.(interface {
		LookupProjectResume(context.Context, ports.Caller, ports.ResumeRequest) (*ports.ControlReceipt, error)
	})
	if !ok {
		return nil, api(ports.ErrUnsupportedCapability)
	}
	return authority.LookupProjectResume(ctx, c, q)
}

func (a *Local) LookupProjectResume(ctx context.Context, c ports.Caller, q ports.ResumeRequest) (*ports.ControlReceipt, error) {
	return a.lookupProjectResume(ctx, c, q, false)
}

func (a *Local) LookupProjectRepairResume(ctx context.Context, c ports.Caller, q ports.ResumeRequest) (*ports.ControlReceipt, error) {
	return a.lookupProjectResume(ctx, c, q, true)
}

func (a *Local) ProjectRepairInputs(ctx context.Context, id ports.TaskID) ([]ports.InputRecord, error) {
	if a.Material == nil {
		return nil, api(ports.ErrUnsupportedCapability)
	}
	return a.Material.StoredInputs(ctx, id)
}

func (a *Local) lookupProjectResume(ctx context.Context, c ports.Caller, q ports.ResumeRequest, repair bool) (*ports.ControlReceipt, error) {
	id := q.Target.TaskID
	if !q.Automatic || q.Key == nil || q.Target.ChildTaskID != nil || q.Foreground || q.LegacyTimeoutSeconds != nil ||
		c.Authority != ports.LocalAuthority || !contract.ValidID(string(id), "task") {
		return nil, api(ports.ErrUsage)
	}
	if a.Journal == nil || a.Rows == nil {
		return nil, api(ports.ErrUnsupportedCapability)
	}
	var intent *ports.RequestIntent
	var binding ports.TaskBinding
	var dag *ports.ParentSnapshot
	if commands, ok := a.Parent.(*ParentCommands); ok {
		snapshot, err := commands.Service.Authority.Parent(ctx, id)
		if err != nil && !isCode(err, ports.ErrNotFound) {
			return nil, err
		}
		if err == nil {
			dag = &snapshot
			binding = snapshot.Task
			args := map[string]any{"task_id": id, "child_task_id": nil, "acceptance": nil, "resolution": ports.GitOID(""), "note": []byte(nil), "automatic": true}
			if q.Expected != nil {
				args["expected_binding"] = q.Expected
			}
			intent, err = intentFor(c, ports.OpResume, q.Key, args, &binding.Repository, &binding)
			if err != nil {
				return nil, err
			}
		}
	}
	if intent == nil {
		row, err := a.Rows.Task(ctx, id)
		if err != nil {
			return nil, err
		}
		binding = row.Summary.Task
		args := map[string]any{"automatic": true}
		if q.Expected != nil {
			args["expected_binding"] = q.Expected
		}
		intent, err = mutationIntent(c, ports.OpResume, q.Mutation, row, args)
		if err != nil {
			return nil, err
		}
	}
	old, err := a.Journal.FindRequest(ctx, *intent)
	if err != nil || old == nil {
		return nil, err
	}
	if old.State == ports.EffectApplied {
		r, err := readRetained(*old, decodeControl(binding))
		return &r, err
	}
	if binding.Kind != ports.StandaloneTask {
		if dag != nil {
			run, found, err := parent.FindLocalControl(*dag, *intent)
			if err != nil {
				return nil, err
			}
			if found {
				r := receiptFor(binding, run, ports.EffectApplied, nil)
				return &r, nil
			}
		}
		return nil, nil
	}
	run, err := a.preparedRequest(ctx, binding, *old)
	if isCode(err, ports.ErrRequestUnresolved) && repair {
		// The journal entry predates the atomic run preparation.
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if run.Launch != nil {
		state := run.Launch.Receipt.State
		if run.Launch.Claimed && state == "" {
			state = ports.EffectApplied
		}
		if state == ports.EffectApplied || state == ports.EffectRejected || state == ports.EffectNotIssued {
			r := receiptFor(binding, &run.Binding.RunID, state, launchDetail(run.Launch.Receipt))
			return &r, nil
		}
	}
	if repair {
		return nil, api(ports.ErrRequestUnresolved)
	}
	if a.Launcher == nil {
		return nil, nil
	}
	observed, err := a.reconcileLaunch(ctx, run)
	if err != nil {
		return nil, err
	}
	r := receiptFor(binding, &run.Binding.RunID, observed.State, launchDetail(observed))
	return &r, nil
}
