package catalog

import "github.com/Aias00/agent-task-orchestrator/internal/ports"

const (
	WorkspaceList           ports.Operation = "workspace_list"
	WorkspaceCreate         ports.Operation = "workspace_create"
	ProjectList             ports.Operation = "project_list"
	ProjectCreate           ports.Operation = "project_create"
	ProjectMembers          ports.Operation = "project_members"
	ProjectMember           ports.Operation = "project_member"
	ProjectInsights         ports.Operation = "project_insights"
	IssueFind               ports.Operation = "issue_find"
	IssueGet                ports.Operation = "issue_get"
	IssueCreate             ports.Operation = "issue_create"
	IssueUpdate             ports.Operation = "issue_update"
	IssueBatch              ports.Operation = "issue_batch"
	IssueAssign             ports.Operation = "issue_assign"
	IssueShare              ports.Operation = "issue_share"
	IssueDelivery           ports.Operation = "issue_delivery"
	IssueComment            ports.Operation = "issue_comment"
	IssueAttachment         ports.Operation = "issue_attachment"
	IssueRelate             ports.Operation = "issue_relate"
	TaskDeliveryFacts       ports.Operation = "task_delivery_facts"
	IssueTimeline           ports.Operation = "issue_timeline"
	IssueSubscription       ports.Operation = "issue_subscription"
	IssueSubscribe          ports.Operation = "issue_subscribe"
	IssueSubscriptionEvents ports.Operation = "issue_subscription_events"
	IssueInsights           ports.Operation = "issue_insights"
	IssueLinks              ports.Operation = "issue_links"
	IssueLink               ports.Operation = "issue_link"
	IssueDispatch           ports.Operation = "issue_dispatch"
	IssueDispatchGet        ports.Operation = "issue_dispatch_get"
	IssueTaskRead           ports.Operation = "issue_task_read"
	IssueTaskAct            ports.Operation = "issue_task_act"
	DraftList               ports.Operation = "draft_list"
	DraftSave               ports.Operation = "draft_save"
	DraftPublish            ports.Operation = "draft_publish"
	TemplateList            ports.Operation = "template_list"
	TemplateSave            ports.Operation = "template_save"
	ViewList                ports.Operation = "issue_view_list"
	ViewSave                ports.Operation = "issue_view_save"
	PersonalInbox           ports.Operation = "personal_inbox"
	InboxSnooze             ports.Operation = "inbox_snooze"
)

var workbench = []struct {
	route       Route
	fields      string
	description string
	mutation    bool
}{
	{Route{"GET", "/api/v1/workspaces", WorkspaceList}, "", "List accessible workspaces.", false},
	{Route{"POST", "/api/v1/workspaces", WorkspaceCreate}, "name", "Create a workspace owned by the human caller.", true},
	{Route{"GET", "/api/v1/projects", ProjectList}, "workspace_id", "List accessible projects.", false},
	{Route{"POST", "/api/v1/projects", ProjectCreate}, "workspace_id name repositories", "Create a project with repository aliases.", true},
	{Route{"GET", "/api/v1/projects/{project_id}/members", ProjectMembers}, "project_id", "List project members.", false},
	{Route{"POST", "/api/v1/projects/{project_id}/members", ProjectMember}, "project_id principal role active", "Set project membership.", true},
	{Route{"GET", "/api/v1/projects/{project_id}/insights", ProjectInsights}, "project_id agent run_id cursor limit", "Read authorized project execution, usage and capacity.", false},
	{Route{"GET", "/api/v1/issues", IssueFind}, "project_id search stage assignee cursor limit", "Search visible issues.", false},
	{Route{"GET", "/api/v1/issues/{issue_id}", IssueGet}, "issue_id", "Read one visible issue.", false},
	{Route{"POST", "/api/v1/issues", IssueCreate}, "project_id title objective", "Create an issue.", true},
	{Route{"PATCH", "/api/v1/issues/{issue_id}", IssueUpdate}, "issue_id revision patch", "Update collaboration fields at a revision.", true},
	{Route{"POST", "/api/v1/issues/batch", IssueBatch}, "items", "Update issues independently. Supply an issue_id, revision, request_id and patch per item.", true},
	{Route{"POST", "/api/v1/issues/{issue_id}/assignments", IssueAssign}, "issue_id revision principal reason", "Assign an issue and record the reason.", true},
	{Route{"POST", "/api/v1/issues/{issue_id}/shares", IssueShare}, "issue_id revision principal active", "Set explicit issue sharing for a guest.", true},
	{Route{"POST", "/api/v1/issues/{issue_id}/deliveries", IssueDelivery}, "issue_id revision task_id url error", "Record a result link or error for the issue's linked task.", true},
	{Route{"POST", "/api/v1/issues/{issue_id}/comments", IssueComment}, "issue_id revision text mentions attachments", "Record a discussion comment and immutable text attachments.", true},
	{Route{"GET", "/api/v1/issues/{issue_id}/attachments/{attachment_id}", IssueAttachment}, "issue_id attachment_id", "Read a permitted immutable attachment.", false},
	{Route{"POST", "/api/v1/issues/{issue_id}/relationships", IssueRelate}, "issue_id revision related_issue_id", "Relate two visible issues.", true},
	{Route{"GET", "/api/v1/tasks/{task_id}/delivery-facts", TaskDeliveryFacts}, "task_id", "Read authorized task-level delivery reports from retained issue records.", false},
	{Route{"GET", "/api/v1/issues/{issue_id}/timeline", IssueTimeline}, "issue_id cursor limit", "Page through authorized issue events.", false},
	{Route{"GET", "/api/v1/issues/{issue_id}/subscription", IssueSubscription}, "issue_id", "Read the caller's issue subscription.", false},
	{Route{"POST", "/api/v1/issues/{issue_id}/subscription", IssueSubscribe}, "issue_id active", "Enable or cancel the caller's issue subscription.", true},
	{Route{"GET", "/api/v1/issues/{issue_id}/subscription/events", IssueSubscriptionEvents}, "issue_id cursor limit", "Read currently authorized subscribed issue events.", false},
	{Route{"GET", "/api/v1/issues/{issue_id}/insights", IssueInsights}, "issue_id agent run_id", "Read authorized issue execution and usage.", false},
	{Route{"GET", "/api/v1/issues/{issue_id}/task-links", IssueLinks}, "issue_id", "List authorized task links.", false},
	{Route{"POST", "/api/v1/issues/{issue_id}/task-links", IssueLink}, "issue_id revision expected_revision task_id root_task_id purpose primary share", "Link an existing standalone or root task.", true},
	{Route{"POST", "/api/v1/issues/{issue_id}/dispatches", IssueDispatch}, "issue_id revision expected_revision repo node spec purpose share agents plan continuation", "Queue native submission for an issue.", true},
	{Route{"GET", "/api/v1/issues/{issue_id}/dispatches/{dispatch_id}", IssueDispatchGet}, "issue_id dispatch_id", "Read a dispatch receipt.", false},
	{Route{"GET", "/api/v1/issues/{issue_id}/tasks/{root_task_id}", IssueTaskRead}, "issue_id root_task_id child_task_id operation section cursor limit run_id attempt", "Read authorized task surface or evidence.", false},
	{Route{"POST", "/api/v1/issues/{issue_id}/tasks/{root_task_id}/actions", IssueTaskAct}, "issue_id root_task_id child_task_id operation arguments", "Run a native input_add, answer, accept or resume operation on a linked task.", true},
	{Route{"GET", "/api/v1/me/drafts", DraftList}, "cursor limit", "List the caller's private drafts.", false},
	{Route{"POST", "/api/v1/me/drafts", DraftSave}, "draft", "Create or edit a private draft with optional template version and private messages.", true},
	{Route{"POST", "/api/v1/me/drafts/{draft_id}/publish", DraftPublish}, "draft_id revision selected dispatch", "Publish a draft and selected message IDs. Optionally queue its native specification.", true},
	{Route{"GET", "/api/v1/projects/{project_id}/templates", TemplateList}, "project_id cursor limit", "List current project templates.", false},
	{Route{"POST", "/api/v1/projects/{project_id}/templates", TemplateSave}, "project_id template", "Save a versioned project template.", true},
	{Route{"GET", "/api/v1/projects/{project_id}/views", ViewList}, "project_id cursor limit", "List personal saved views for a project.", false},
	{Route{"POST", "/api/v1/projects/{project_id}/views", ViewSave}, "project_id view", "Save a personal issue filter and layout.", true},
	{Route{"GET", "/api/v1/me/inbox", PersonalInbox}, "project_id kind cursor limit include_snoozed", "Read the caller's actionable issues and questions.", false},
	{Route{"POST", "/api/v1/me/inbox/snooze", InboxSnooze}, "issue_id until", "Snooze a visible issue until an RFC3339 time, or clear with the zero time.", true},
}

func init() {
	for _, entry := range workbench {
		op := entry.route.Operation
		scope := ports.ScopeRead
		if entry.mutation {
			scope = ports.ScopeControl
			if op == IssueTaskAct || op == IssueSubscribe {
				scope = ports.ScopeRead
			}
			if op != IssueBatch {
				entry.fields += " request_id"
				Mutations[op] = true
			}
		}
		WorkbenchFields[op] = entry.fields
		LocalOperations[op] = OperationMeta{op, scope, entry.description, entry.mutation, "ato_" + string(op)}
		LocalRoutes = append(LocalRoutes, entry.route)
	}
}

var WorkbenchFields = map[ports.Operation]string{}

// WithoutWorkbench preserves existing routes when collaboration is unconfigured.
func WithoutWorkbench(ops map[ports.Operation]OperationMeta) map[ports.Operation]OperationMeta {
	out := make(map[ports.Operation]OperationMeta, len(ops))
	for op, meta := range ops {
		if !WorkbenchOperation(op) {
			out[op] = meta
		}
	}
	return out
}

// WorkbenchOperation identifies the collaboration API exposed through a personal session.
func WorkbenchOperation(op ports.Operation) bool {
	_, core := WorkbenchFields[op]
	_, automation := AutomationOperations[op]
	_, history := HistoricalOperations[op]
	return history || core || Collaboration(op) || automation || IsResourceOperation(op)
}
