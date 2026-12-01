package catalog

import "github.com/Aias00/agent-task-orchestrator/internal/ports"

const (
	WorkspaceCreate    ports.Operation = "workspace_create"
	ProjectCreate      ports.Operation = "project_create"
	ProjectMember      ports.Operation = "project_member"
	IssueCreate        ports.Operation = "issue_create"
	IssueGet           ports.Operation = "issue_get"
	IssueLink          ports.Operation = "issue_link"
	IssueLinks         ports.Operation = "issue_links"
	IssueTimeline      ports.Operation = "issue_timeline"
	IssueDispatch      ports.Operation = "issue_dispatch"
	IssueDispatchGet   ports.Operation = "issue_dispatch_get"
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
	{"POST", "/api/v1/projects/{project_id}/members", ProjectMember},
	{"POST", "/api/v1/projects/{project_id}/issues", IssueCreate},
	{"GET", "/api/v1/issues/{issue_id}", IssueGet},
	{"POST", "/api/v1/issues/{issue_id}/task-links", IssueLink},
	{"GET", "/api/v1/issues/{issue_id}/task-links", IssueLinks},
	{"GET", "/api/v1/issues/{issue_id}/timeline", IssueTimeline},
	{"POST", "/api/v1/issues/{issue_id}/dispatches", IssueDispatch},
	{"GET", "/api/v1/issues/{issue_id}/dispatches/{dispatch_id}", IssueDispatchGet},
	{"GET", "/api/v1/projects/{project_id}/team/{kind}", TeamResources},
	{"POST", "/api/v1/projects/{project_id}/team/{kind}", TeamResourceSave},
	{"POST", "/api/v1/projects/{project_id}/agent-preview", TeamAgentPreview},
	{"GET", "/api/v1/issues/{issue_id}/workflow", TeamWorkflowGet},
	{"POST", "/api/v1/issues/{issue_id}/workflow", TeamWorkflowAction},
	{"POST", "/api/v1/issues/{issue_id}/workflow/evidence", TeamTaskFacts},
}

var collaborationDescriptions = map[ports.Operation]string{
	WorkspaceCreate:    "Create a workspace for the authenticated human.",
	ProjectCreate:      "Create a project with approved repository aliases.",
	ProjectMember:      "Set or revoke a project member.",
	IssueCreate:        "Create a project issue.",
	IssueGet:           "Read a visible project issue.",
	IssueLinks:         "List currently visible task links for an issue.",
	IssueLink:          "Associate a visible native root task with an issue.",
	IssueTimeline:      "Read the authorized issue timeline from a durable cursor.",
	IssueDispatch:      "Queue a native task from an issue and freeze selected Agent revisions and placement.",
	IssueDispatchGet:   "Read the durable issue dispatch receipt.",
	TeamResources:      "Read current or explicitly selected project Skill, Agent, Squad or workflow revisions.",
	TeamResourceSave:   "Save a new immutable team resource revision with expected revision and request ID.",
	TeamAgentPreview:   "Preview authorized node matches and role instructions for a fixed Agent revision.",
	TeamWorkflowGet:    "Read the current assignee, template version, evidence and repair state.",
	TeamWorkflowAction: "Adopt, hand off, advance, propose, approve, reconcile or cancel issue repair.",
	TeamTaskFacts:      "Read the linked task's current evidence and graph fences for a workflow action.",
}

func Collaboration(op ports.Operation) bool { return collaborationDescriptions[op] != "" }

func init() {
	for op, description := range collaborationDescriptions {
		scope, mutation := ports.ScopeControl, true
		switch op {
		case IssueGet, IssueLinks, IssueTimeline, IssueDispatchGet, TeamResources, TeamAgentPreview, TeamWorkflowGet, TeamTaskFacts:
			scope, mutation = ports.ScopeRead, false
		}
		LocalOperations[op] = OperationMeta{op, scope, description, mutation, "ato_" + string(op)}
		if mutation {
			Mutations[op] = true
		}
	}
	LocalRoutes = append(LocalRoutes, collaborationRoutes...)
}

// AllowsScope permits a human review credential to participate in the
// collaboration workflow. Execution approval also checks the native task scope.
func AllowsScope(op ports.Operation, scopes map[ports.Scope]bool) bool {
	meta, ok := LocalOperations[op]
	return ok && (scopes[meta.Scope] || op == TeamWorkflowAction && scopes[ports.ScopeHuman])
}
