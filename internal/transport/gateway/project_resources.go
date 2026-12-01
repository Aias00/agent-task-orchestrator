package gateway

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// ProjectResourceBackend returns the configured resource service, including cluster placement.
func (g *Gateway) ProjectResourceBackend() ports.ProjectResources {
	if g.Backend.Resources != nil {
		return g.Backend.Resources
	}
	if app := g.Backend.Projects; app != nil && app.ResourceNode != nil {
		return app
	}
	return nil
}

func (g *Gateway) projectResources(ctx context.Context, caller ports.Caller, op ports.Operation, args map[string]any) (any, error) {
	app := g.ProjectResourceBackend()
	if app == nil {
		return nil, &ports.APIError{Code: ports.ErrUnsupportedCapability}
	}
	value := func(name string) string {
		s, _ := args[name].(string)
		return s
	}
	project := ports.ProjectID(value("project_id"))
	key := ports.RequestKey(value("request_id"))
	id := ports.ProjectResourceID(value("resource_id"))
	switch op {
	case ports.OpProjectResourceNodes:
		return app.ResourceNodes(ctx, caller, project, ports.RepoAlias(value("repo")))
	case ports.OpProjectResourceList:
		limit, _ := args["limit"].(int64)
		return app.ProjectResources(ctx, caller, project, value("cursor"), int(limit))
	case ports.OpProjectResourceCapture:
		paths, _ := args["paths"].([]string)
		nodes := []ports.NodeID{}
		for _, node := range args["nodes"].([]string) {
			nodes = append(nodes, ports.NodeID(node))
		}
		return app.CaptureResource(ctx, caller, key, ports.CaptureProjectResource{Project: project,
			Repository: ports.RepoAlias(value("repo")), Paths: paths, Nodes: nodes, Preview: value("preview")})
	case ports.OpProjectResourceRevoke:
		return app.RevokeResource(ctx, caller, key, project, id)
	}
	target := ports.ResourceTarget{Project: project, Resource: id, Node: ports.NodeID(value("node")),
		Task: ports.TaskTarget{TaskID: ports.TaskID(value("task_id"))}}
	if child, ok := args["child_task_id"].(string); ok {
		task := ports.TaskID(child)
		target.Task.ChildTaskID = &task
	}
	switch op {
	case ports.OpProjectResourceContent:
		return app.PreviewContent(ctx, caller, target, value("path"))
	case ports.OpProjectResourceAction:
		return app.ResourceEnvironment(ctx, caller, key, target, ports.ResourceAction(value("action")))
	default:
		return app.ResourceEnvironment(ctx, caller, "", target, ports.ResourceStatus)
	}
}
