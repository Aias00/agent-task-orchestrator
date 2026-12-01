package cli

import (
	"context"
	"errors"
	"flag"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/validate"
)

func openProjectResourceListener(ctx context.Context, opts Options) error {
	err := opts.Host.OpenProjectResources(ctx)
	var api *ports.APIError
	if errors.As(err, &api) && (api.Code == ports.ErrUnsupportedCapability || api.Code == ports.ErrUnsupportedVersion) {
		return nil
	}
	return err
}

func runProjectResources(ctx context.Context, opts Options, argv []string) int {
	if len(argv) == 0 || opts.Host == nil {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	action := argv[0]
	if action == "init" {
		if len(argv) != 1 {
			return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
		}
		project, err := opts.Host.InitProjectResources(ctx)
		return emitValue(opts, project, err)
	}

	fs := flag.NewFlagSet(action, flag.ContinueOnError)
	fs.SetOutput(opts.Err)
	body := fs.String("args", "", "JSON operation arguments")
	if err := fs.Parse(argv[1:]); err != nil || fs.NArg() != 0 || *body == "" {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	args, err := validate.StrictObject([]byte(*body))
	if err != nil {
		return emitValue(opts, nil, err)
	}
	op, admin := resourceCLIAction(action, args)
	if op == "" && !admin {
		return emit(opts, envelope.Fail(ports.ErrUsage, "", nil))
	}
	if (catalog.Mutations[op] || admin) && args["request_id"] == nil {
		key, err := contract.NewID("request")
		if err != nil {
			return emitValue(opts, nil, err)
		}
		args["request_id"] = key
	}
	if err := opts.Host.OpenProjectResources(ctx); err != nil {
		return emitValue(opts, nil, err)
	}
	if admin {
		result, err := projectResourceAdmin(ctx, opts, action, args)
		return emitValue(opts, result, err)
	}
	return emit(opts, opts.Gateway.Call(ctx, auth.LocalCaller(), op, args))
}

func resourceCLIAction(action string, args map[string]any) (ports.Operation, bool) {
	switch action {
	case "nodes":
		return ports.OpProjectResourceNodes, false
	case "list":
		return ports.OpProjectResourceList, false
	case "capture":
		return ports.OpProjectResourceCapture, false
	case "revoke":
		return ports.OpProjectResourceRevoke, false
	case "status":
		return ports.OpProjectResourceStatus, false
	case "content":
		return ports.OpProjectResourceContent, false
	case "prepare", "start", "stop", "cleanup":
		args["action"] = action
		return ports.OpProjectResourceAction, false
	case "member", "attach":
		return "", true
	default:
		return "", false
	}
}

func projectResourceAdmin(ctx context.Context, opts Options, action string, args map[string]any) (any, error) {
	app, caller := opts.Gateway.Backend.Projects, auth.LocalCaller()
	project, _ := args["project_id"].(string)
	key, _ := args["request_id"].(string)
	if !contract.ValidID(project, "project") || !contract.ValidRequestKey(key) {
		return nil, contract.Error(ports.ErrUsage, nil)
	}
	switch action {
	case "member":
		principal, _ := args["principal"].(string)
		role, _ := args["role"].(string)
		active, ok := args["active"].(bool)
		if len(args) != 5 || !contract.ValidAlias(principal) || !ok || role != "admin" && role != "member" && role != "guest" {
			return nil, contract.Error(ports.ErrUsage, nil)
		}
		if active {
			identities := application.ProjectIdentityAdmin{Repository: app.Repository}
			if err := identities.PutPrincipal(ctx, ports.ProjectPrincipal{ID: ports.PrincipalID(principal), Kind: ports.HumanPrincipal, Active: true}); err != nil {
				return nil, err
			}
		}
		return app.SetProjectMember(ctx, caller, ports.RequestKey(key), ports.ProjectMembership{Project: ports.ProjectID(project),
			Principal: ports.PrincipalID(principal), Role: ports.ProjectRole(role), Active: active})
	case "attach":
		task, _ := args["task_id"].(string)
		if len(args) != 3 || !contract.ValidID(task, "task") {
			return nil, contract.Error(ports.ErrUsage, nil)
		}
		taskID := ports.TaskID(task)
		_, err := app.Tasks.AuthorizeTask(ctx, caller, ports.TaskTarget{TaskID: taskID}, ports.OpStatus)
		if err != nil {
			return nil, err
		}
		issueKey := contract.SHA256([]byte("project.resource.attach:" + key))
		issue, err := app.CreateIssue(ctx, caller, ports.CreateIssue{Key: ports.RequestKey(issueKey), Project: ports.ProjectID(project),
			Title: "Task " + task, Objective: "Project resource environment for task " + task})
		if err != nil {
			return nil, err
		}
		return app.LinkIssueTask(ctx, caller, ports.LinkIssueTask{IssueMutation: ports.IssueMutation{Issue: issue.ID,
			Key: ports.RequestKey(key), Expected: issue.Revision}, Root: taskID, Purpose: "resource environment", Primary: true})
	}
	return nil, contract.Error(ports.ErrUsage, nil)
}
