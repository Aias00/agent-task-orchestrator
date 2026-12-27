package catalog

import (
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

const (
	TeamResources      ports.Operation = "team_resources"
	TeamResourceSave   ports.Operation = "team_resource_save"
	TeamAgentPreview   ports.Operation = "team_agent_preview"
	TeamWorkflowGet    ports.Operation = "team_workflow_get"
	TeamWorkflowAction ports.Operation = "team_workflow_action"
	TeamTaskFacts      ports.Operation = "team_task_facts"
)

var collaborationRoutes = []Route{
	{"POST", "/api/v1/workspaces", WorkspaceCreate},
	{"POST", "/api/v1/workspaces/{workspace_id}/projects", ProjectCreate},
	{"POST", "/api/v1/projects/{project_id}/issues", IssueCreate},
	{"GET", "/api/v1/projects/{project_id}/team/{kind}", TeamResources},
	{"POST", "/api/v1/projects/{project_id}/team/{kind}", TeamResourceSave},
	{"POST", "/api/v1/projects/{project_id}/agent-preview", TeamAgentPreview},
	{"GET", "/api/v1/issues/{issue_id}/workflow", TeamWorkflowGet},
	{"POST", "/api/v1/issues/{issue_id}/workflow", TeamWorkflowAction},
	{"POST", "/api/v1/issues/{issue_id}/workflow/evidence", TeamTaskFacts},
}

var collaborationDescriptions = map[ports.Operation]string{
	TeamResources:      "Read current or explicitly selected project Skill, Agent, Squad or workflow revisions.",
	TeamResourceSave:   "Save a Skill, Agent or Squad revision with expected revision and request ID.",
	TeamAgentPreview:   "Preview authorized node matches and role instructions for a fixed Agent revision.",
	TeamWorkflowGet:    "Read the current assignee, template version, evidence and repair state.",
	TeamWorkflowAction: "Propose a repair for a bound task product, approve or reconcile it, or hand off an assignment.",
	TeamTaskFacts:      "Read the linked task's current evidence and graph fences for a workflow action.",
}

func Collaboration(op ports.Operation) bool {
	switch op {
	case WorkspaceCreate, ProjectCreate, ProjectMember, IssueCreate, IssueGet, IssueLink, IssueLinks, IssueTimeline, IssueDispatch, IssueDispatchGet:
		return true
	default:
		return collaborationDescriptions[op] != ""
	}
}

func init() {
	for op, description := range collaborationDescriptions {
		scope, mutation := ports.ScopeControl, true
		switch op {
		case TeamResources, TeamAgentPreview, TeamWorkflowGet, TeamTaskFacts:
			scope, mutation = ports.ScopeRead, false
		}
		LocalOperations[op] = OperationMeta{op, scope, description, mutation, "ato_" + string(op)}
	}
	for _, rt := range collaborationRoutes {
		if !slices.Contains(LocalRoutes, rt) {
			LocalRoutes = append(LocalRoutes, rt)
		}
	}
}

// AllowsScope permits a human review credential to participate in the
// collaboration workflow. Execution approval also checks the native task scope.
func AllowsScope(authority ports.Authority, op ports.Operation, scopes map[ports.Scope]bool) bool {
	meta, ok := Metadata(op)
	return ok && (authority.GrantsScope(scopes, meta.Scope) || op == TeamWorkflowAction && scopes[ports.ScopeHuman])
}
