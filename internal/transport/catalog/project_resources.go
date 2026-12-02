package catalog

import "github.com/Aias00/agent-task-orchestrator/internal/ports"

var resourceRoutes = []Route{
	{"GET", "/api/v1/projects/{project_id}/resource-nodes", ports.OpProjectResourceNodes},
	{"GET", "/api/v1/projects/{project_id}/resources", ports.OpProjectResourceList},
	{"POST", "/api/v1/projects/{project_id}/resources", ports.OpProjectResourceCapture},
	{"POST", "/api/v1/projects/{project_id}/resources/{resource_id}/revoke", ports.OpProjectResourceRevoke},
	{"GET", "/api/v1/projects/{project_id}/resources/{resource_id}/environments/{task_id}", ports.OpProjectResourceStatus},
	{"POST", "/api/v1/projects/{project_id}/resources/{resource_id}/environments/{task_id}", ports.OpProjectResourceAction},
	{"GET", "/api/v1/projects/{project_id}/resources/{resource_id}/environments/{task_id}/content", ports.OpProjectResourceContent},
}

func init() {
	LocalRoutes = append(LocalRoutes, resourceRoutes...)
	for _, m := range []OperationMeta{
		{ports.OpProjectResourceNodes, ports.ScopeRead, "List ready nodes granted for the project repository.", false, ""},
		{ports.OpProjectResourceList, ports.ScopeRead, "List authorized project resource versions.", false, ""},
		{ports.OpProjectResourceCapture, ports.ScopeControl, "Capture a selected project repository snapshot.", true, ""},
		{ports.OpProjectResourceRevoke, ports.ScopeControl, "Revoke a resource version and delete its snapshot payload.", true, ""},
		{ports.OpProjectResourceStatus, ports.ScopeRead, "Read a task preview environment state.", false, ""},
		{ports.OpProjectResourceAction, ports.ScopeControl, "Stop or clean an existing preview environment or recover a retained receipt.", true, ""},
		{ports.OpProjectResourceContent, ports.ScopeRead, "Read content from an active task preview.", false, ""},
	} {
		m.MCPTool = "ato_" + string(m.Operation)
		LocalOperations[m.Operation] = m
		if m.Mutation {
			Mutations[m.Operation] = true
		}
	}
}

func IsResourceOperation(op ports.Operation) bool {
	switch op {
	case ports.OpProjectResourceNodes, ports.OpProjectResourceList, ports.OpProjectResourceCapture, ports.OpProjectResourceRevoke,
		ports.OpProjectResourceStatus, ports.OpProjectResourceAction, ports.OpProjectResourceContent:
		return true
	}
	return false
}
