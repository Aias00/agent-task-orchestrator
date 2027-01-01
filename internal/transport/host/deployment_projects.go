package host

import (
	"context"
	"sync"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

// The collaboration outbox retains its local control ID, caller and grants.
// Every native effect and reconciliation uses the enrolled task authority.
type deployedProjectTasks struct {
	services *Services
	cfg      auth.Config
}

func projectCall[T any](ctx context.Context, d deployedProjectTasks, caller ports.Caller, op ports.Operation, args map[string]any, call func(*LocalController, ports.Caller) (T, error)) (T, error) {
	var empty T
	if _, pinned := auth.ConfigFromContext(ctx); !pinned {
		ctx = auth.WithConfig(ctx, d.cfg)
	}
	if caller != auth.LocalCaller() {
		if _, present := auth.PrincipalFromContext(ctx); !present {
			cfg, _ := auth.ConfigFromContext(ctx)
			principal, found := cfg.Principals[caller.Principal]
			if !found || principal.Authority != caller.Authority || !principal.HasScope(op) {
				return empty, contract.Error(ports.ErrForbidden, nil)
			}
			ctx = auth.WithPrincipal(ctx, principal)
		}
	}
	session := d.services.requestSession()
	cp, err := session.taskController(ctx, caller, op, args)
	if err != nil {
		return empty, err
	}
	cp.closeNode = sync.OnceValue(cp.closeNode)
	defer cp.Close()
	caller.Authority = ports.ClusterAuthority
	return call(cp, caller)
}

func (d deployedProjectTasks) Authorize(ctx context.Context, r ports.AuthorityRequest) (ports.AuthorizedScope, error) {
	// Resource and team placement checks for local aliases have no task ID.
	if r.Task == nil {
		if r.Node != nil && *r.Node != "local" {
			return ports.AuthorizedScope{}, contract.Error(ports.ErrNotFound, nil)
		}
		return d.services.Queries.Auth.Authorize(ctx, r)
	}
	args := map[string]any{"task_id": string(r.Task.TaskID)}
	return projectCall(ctx, d, r.Caller, r.Operation, args, func(cp *LocalController, c ports.Caller) (ports.AuthorizedScope, error) {
		r.Caller = c
		scope, err := cp.Service.Auth.Authorize(ctx, r)
		if err != nil || r.Repo == nil {
			return scope, err
		}
		if scope.Task == nil || scope.Repo == nil || scope.Repo.Alias != *r.Repo || !repoMatches(*scope.Repo, cp.Node.Repositories[*r.Repo]) {
			return ports.AuthorizedScope{}, contract.Error(ports.ErrBindingChanged, nil)
		}
		if scope.Node != nil && *scope.Node != cp.Node.Binding {
			return ports.AuthorizedScope{}, contract.Error(ports.ErrBindingChanged, nil)
		}
		return scope, nil
	})
}

// Local issue dispatch retains the checkout frozen by Prepare. Workspaces
// derive their binding from the durable dispatch key, just like HTTP admission.
func projectAdmission(q ports.SubmitRequest) (map[string]any, error) {
	if q.Node != nil || q.LocalRepoPath != "" || q.SpecDirectory != "" || q.Foreground {
		return nil, contract.Error(ports.ErrUsage, nil)
	}
	spec, err := contract.ParseObject(q.RawSpec, ports.ErrInvalidSpec)
	if err != nil {
		return nil, err
	}
	_, integration := spec["integration_node_id"]
	_, final := spec["final_node_id"]
	if integration || final {
		return nil, contract.Error(ports.ErrUsage, nil)
	}
	args := map[string]any{"repo": string(q.RepoAlias), "spec": spec}
	if q.Key != nil {
		args["request_id"] = string(*q.Key)
	}
	return args, nil
}

func (d deployedProjectTasks) PrepareProjectSubmission(ctx context.Context, c ports.Caller, src ports.SpecSource) (*ports.Repository, error) {
	args, err := projectAdmission(ports.SubmitRequest{SpecSource: src})
	if err != nil {
		return nil, err
	}
	if src.RepoAlias == "" {
		if _, err := d.services.Queries.Auth.Authorize(ctx, ports.AuthorityRequest{Caller: c, Operation: ports.OpSubmit, Workspace: true}); err != nil {
			return nil, err
		}
		_, _, err := d.services.App.WorkspaceSpec(src, ports.Repository{})
		return nil, err
	}
	return projectCall(ctx, d, c, ports.OpSubmit, args, func(cp *LocalController, actor ports.Caller) (*ports.Repository, error) {
		return cp.Service.PrepareProjectSubmission(ctx, actor, src)
	})
}

func (d deployedProjectTasks) Submit(ctx context.Context, c ports.Caller, q ports.SubmitRequest) (ports.SubmissionReceipt, error) {
	args, err := projectAdmission(q)
	if err != nil {
		return ports.SubmissionReceipt{}, err
	}
	return projectCall(ctx, d, c, ports.OpSubmit, args, func(cp *LocalController, actor ports.Caller) (ports.SubmissionReceipt, error) {
		q.RepoAlias = ports.RepoAlias(args["repo"].(string))
		if q.ExpectedRepository != nil && *q.ExpectedRepository != cp.Node.Repositories[q.RepoAlias] {
			return ports.SubmissionReceipt{}, contract.Error(ports.ErrBindingChanged, nil)
		}
		q.ExpectedRepository = nil
		cmd := deploymentCommands{Service: cp.Service, host: d.services, release: cp.Close}
		return cmd.Submit(ctx, actor, q)
	})
}

func (d deployedProjectTasks) LookupProjectSubmission(ctx context.Context, c ports.Caller, q ports.SubmitRequest) (*ports.TaskBinding, error) {
	args, err := projectAdmission(q)
	if err != nil {
		return nil, err
	}
	return projectCall(ctx, d, c, ports.OpSubmit, args, func(cp *LocalController, actor ports.Caller) (*ports.TaskBinding, error) {
		q.RepoAlias = ports.RepoAlias(args["repo"].(string))
		return cp.Service.LookupProjectSubmission(ctx, actor, q)
	})
}

func (d deployedProjectTasks) Status(ctx context.Context, c ports.Caller, r ports.StatusRequest) (ports.StatusView, error) {
	args := map[string]any{"task_id": string(r.Target.TaskID)}
	return projectCall(ctx, d, c, ports.OpStatus, args, func(cp *LocalController, actor ports.Caller) (ports.StatusView, error) {
		return cp.Service.Status(ctx, actor, r)
	})
}

func (d deployedProjectTasks) Diff(ctx context.Context, c ports.Caller, r ports.DiffRequest) (ports.DiffView, error) {
	args := map[string]any{"task_id": string(r.Target.TaskID)}
	return projectCall(ctx, d, c, ports.OpDiff, args, func(cp *LocalController, actor ports.Caller) (ports.DiffView, error) {
		return cp.Service.Diff(ctx, actor, r)
	})
}

func (d deployedProjectTasks) InputAdd(ctx context.Context, c ports.Caller, r ports.InputAddRequest) (ports.InputRecord, error) {
	return projectCall(ctx, d, c, ports.OpInputAdd, nil, func(cp *LocalController, actor ports.Caller) (ports.InputRecord, error) {
		return cp.Service.InputAdd(ctx, actor, r)
	})
}

func (d deployedProjectTasks) Resume(ctx context.Context, c ports.Caller, r ports.ResumeRequest) (ports.ControlReceipt, error) {
	return projectCall(ctx, d, c, ports.OpResume, nil, func(cp *LocalController, actor ports.Caller) (ports.ControlReceipt, error) {
		return cp.Service.Resume(ctx, actor, r)
	})
}

func (d deployedProjectTasks) LookupProjectResume(ctx context.Context, c ports.Caller, r ports.ResumeRequest) (*ports.ControlReceipt, error) {
	return projectCall(ctx, d, c, ports.OpResume, nil, func(cp *LocalController, actor ports.Caller) (*ports.ControlReceipt, error) {
		return cp.Service.LookupProjectResume(ctx, actor, r)
	})
}

func (d deployedProjectTasks) LookupProjectRepairResume(ctx context.Context, c ports.Caller, r ports.ResumeRequest) (*ports.ControlReceipt, error) {
	return d.LookupProjectResume(ctx, c, r)
}

func (d deployedProjectTasks) ProjectRepairInputs(ctx context.Context, id ports.TaskID) ([]ports.InputRecord, error) {
	return d.services.Controller.ClusterInputs(ctx, id)
}

func (d deployedProjectTasks) repair(ctx context.Context, c ports.Caller, key ports.RequestKey, r ports.GraphRepair, apply bool) (ports.GraphReceipt, error) {
	op := ports.OpStatus
	if apply {
		op = ports.OpResume
	}
	return projectCall(ctx, d, c, op, nil, func(cp *LocalController, actor ports.Caller) (ports.GraphReceipt, error) {
		return cp.Scheduler.Parents.GraphRepair(ctx, actor, key, r, apply)
	})
}

func (d deployedProjectTasks) localNodes(ctx context.Context, c ports.Caller) ([]ports.NodeObservation, error) {
	return projectCall(ctx, d, c, ports.OpNodes, nil, func(cp *LocalController, actor ports.Caller) ([]ports.NodeObservation, error) {
		nodes, err := cp.Service.Nodes(ctx, actor)
		if err != nil {
			return nil, err
		}
		for _, row := range nodes {
			if row.Binding == cp.Node.Binding {
				return []ports.NodeObservation{row}, nil
			}
		}
		return nil, contract.Error(ports.ErrNodeUnavailable, nil)
	})
}
