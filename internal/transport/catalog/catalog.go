// Package catalog holds the shared operation, route, and scope manifest for transports.
package catalog

import (
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// Route binds an HTTP method and path pattern to a task operation.
type Route struct {
	Method    string
	Path      string
	Operation ports.Operation
}

// LocalRoutes are served for a single-node deployment.
var LocalRoutes = []Route{
	{"GET", "/api/v1/tasks/{task_id}/feishu-access", ports.OpFeishuAccess},
	{"GET", "/api/v1/notification-routes", ports.OpBoardNotificationRead},
	{"GET", "/api/v1/notification-routes/{route_id}/outbox", ports.OpBoardNotificationRead},
	{"GET", "/api/v1/notification-routes/{route_id}/outbox/{delivery_id}", ports.OpBoardNotificationRead},
	{"POST", "/api/v1/notification-routes", ports.OpBoardNotificationRoute},
	{"POST", "/api/v1/notification-routes/{route_id}/{action}", ports.OpBoardNotificationRoute},
	{"POST", "/api/v1/notification-routes/{route_id}/outbox/{delivery_id}/{action}", ports.OpBoardNotificationSend},
	{"GET", "/api/v1/runtime", ports.OpRuntimeStatus},
	{"POST", "/api/v1/runtime/drain", ports.OpRuntimeDrain},
	{"GET", "/api/v1/repositories", ports.OpRepositories},
	{"GET", "/api/v1/repositories/{repo}/worktrees", ports.OpWorktreeFacts},
	{"POST", "/api/v1/validate", ports.OpValidate},
	{"POST", "/api/v1/tasks", ports.OpSubmit},
	{"GET", "/api/v1/tasks", ports.OpList},
	{"GET", "/api/v1/brief", ports.OpTaskBrief},
	{"GET", "/api/v1/tasks/{task_id}/changes", ports.OpTaskChanges},
	{"GET", "/api/v1/tasks/{task_id}/events/{event_id}", ports.OpTaskEvent},
	{"GET", "/api/v1/tasks/{task_id}", ports.OpStatus},
	{"GET", "/api/v1/tasks/{task_id}/activity", ports.OpActivity},
	{"GET", "/api/v1/tasks/{task_id}/activity/stream", ports.OpActivity},
	{"GET", "/v1/tasks/{task_id}/activity", ports.OpActivity},
	{"GET", "/v1/tasks/{task_id}/activity/stream", ports.OpActivity},
	{"GET", "/api/v1/tasks/{task_id}/surface", ports.OpTaskSurface},
	{"GET", "/api/v1/tasks/{task_id}/goal", ports.OpTaskGoal},
	{"GET", "/api/v1/tasks/{task_id}/diff", ports.OpDiff},
	{"GET", "/api/v1/tasks/{task_id}/trace", ports.OpTrace},
	{"GET", "/api/v1/tasks/{task_id}/reviews", ports.OpReviews},
	{"POST", "/api/v1/tasks/{task_id}/stop", ports.OpStop},
	{"POST", "/api/v1/tasks/{task_id}/resume", ports.OpResume},
	{"POST", "/api/v1/tasks/{task_id}/recover", ports.OpRecover},
	{"POST", "/api/v1/tasks/{task_id}/inputs", ports.OpInputAdd},
	{"GET", "/api/v1/tasks/{task_id}/inputs", ports.OpInputList},
	{"GET", "/api/v1/tasks/{task_id}/receipts", ports.OpReceipts},
	{"POST", "/api/v1/tasks/{task_id}/receipts/ack", ports.OpReceiptAck},
	{"GET", "/api/v1/tasks/{task_id}/inbox", ports.OpInbox},
	{"GET", "/api/v1/action-items", ports.OpActionItems},
	{"POST", "/api/v1/tasks/{task_id}/questions/{question_id}/answer", ports.OpAnswer},
	{"POST", "/api/v1/tasks/{task_id}/accept", ports.OpAccept},
	{"GET", "/api/v1/tasks/{task_id}/decisions/{occurrence_id}", ports.OpDecisionReceipt},
	{"POST", "/api/v1/tasks/{task_id}/resolve", ports.OpResolve},
	{"GET", "/api/v1/tasks/{task_id}/evidence", ports.OpEvidence},
	{"GET", "/api/v1/tasks/{task_id}/artifact", ports.OpArtifact},
	{"GET", "/api/v1/tasks/{task_id}/artifacts/{artifact_id}", ports.OpArtifactRead},
}

// ClusterRoutes extend the local surface for shared control planes.
var ClusterRoutes = []Route{
	{"GET", "/api/v1/nodes", ports.OpNodes},
	{"POST", "/api/v1/repositories/provision", ports.OpRepositoryProvision},
	{"POST", "/api/v1/tasks/{task_id}/land", ports.OpLand},
	{"POST", "/api/v1/tasks/{task_id}/recheck", ports.OpRecheck},
	{"POST", "/api/v1/tasks/{task_id}/cleanup", ports.OpCleanup},
	{"POST", "/api/v1/tasks/{task_id}/ask", ports.OpAsk},
	{"POST", "/api/v1/tasks/{task_id}/reviewer", ports.OpSetReviewer},
}

// OperationMeta describes scope and MCP visibility for one operation.
type OperationMeta struct {
	Operation   ports.Operation
	Scope       ports.Scope
	Description string
	Mutation    bool
	MCPTool     string
}

// LocalOperations is the v2.4.0 local+cluster task surface from docs/go/operation-matrix.json.
var LocalOperations = map[ports.Operation]OperationMeta{
	ports.OpLand:          {ports.OpLand, ports.ScopeMaintain, "Land a completed standalone product on the execution host.", true, ""},
	ports.OpRecheck:       {ports.OpRecheck, ports.ScopeMaintain, "Recheck a retained verification run.", true, ""},
	ports.OpCleanup:       {ports.OpCleanup, ports.ScopeMaintain, "Remove an eligible worktree.", true, ""},
	ports.OpAsk:           {ports.OpAsk, ports.ScopeControl, "Record a human question.", true, ""},
	ports.OpSetReviewer:   {ports.OpSetReviewer, ports.ScopeMaintain, "Configure the task's reviewer.", true, ""},
	ports.OpRuntimeStatus: {ports.OpRuntimeStatus, ports.ScopeMaintain, "Read witnessed service identity, compatibility and drain inventory.", false, "ato_runtime_status"},
	ports.OpRuntimeDrain:  {ports.OpRuntimeDrain, ports.ScopeMaintain, "Persist a runtime admission drain or reopen admission.", true, "ato_runtime_drain"},
	ports.OpRepositories:  {ports.OpRepositories, ports.ScopeRead, "List repository aliases available to this principal.", false, "ato_repositories"},
	ports.OpWorktreeFacts: {ports.OpWorktreeFacts, ports.ScopeRead, "Read narrowly granted live Git worktree facts for one repository.", false, ""},
	ports.OpValidate:      {ports.OpValidate, ports.ScopeControl, "Validate a local workspace spec or an allowed repository task spec.", false, "ato_validate"},
	ports.OpSubmit:        {ports.OpSubmit, ports.ScopeControl, "Submit asynchronously and poll status by task ID.", true, "ato_submit"},
	ports.OpList:          {ports.OpList, ports.ScopeRead, "List authorized standalone tasks, parents and children.", false, "ato_list"},
	ports.OpActivity:      {ports.OpActivity, ports.ScopeRead, "Read incremental live activity.", false, "ato_activity"},
	ports.OpStatus:        {ports.OpStatus, ports.ScopeRead, "Read current task, run, Observer samples, checks, reviewer, STOP and opt-in host Git finalization facts.", false, "ato_status"},
	ports.OpTaskBrief:     {ports.OpTaskBrief, ports.ScopeRead, "Read the authorized local task brief.", false, ""},
	ports.OpTaskChanges:   {ports.OpTaskChanges, ports.ScopeRead, "Read changes strictly after a task event.", false, ""},
	ports.OpTaskEvent:     {ports.OpTaskEvent, ports.ScopeRead, "Read one authorized task event.", false, ""},
	ports.OpTaskGoal:      {ports.OpTaskGoal, ports.ScopeRead, "Read the task's authorized goal lineage and evidence coverage.", false, ""},
	ports.OpTaskSurface:   {ports.OpTaskSurface, ports.ScopeRead, "Read who is waiting, why, the next action, and task input coverage.", false, "ato_task_surface"},
	ports.OpDiff:          {ports.OpDiff, ports.ScopeRead, "Read bounded task changes.", false, "ato_diff"},
	ports.OpReviews:       {ports.OpReviews, ports.ScopeRead, "Read paginated review history.", false, "ato_reviews"},
	ports.OpTrace:         {ports.OpTrace, ports.ScopeRead, "Read recent task events or page forward by task event ID.", false, "ato_trace"},
	ports.OpStop:          {ports.OpStop, ports.ScopeControl, "Request durable STOP.", true, "ato_stop"},
	ports.OpRecover:       {ports.OpRecover, ports.ScopeHuman, "Record a human reconciliation of the specific unknown execution or input delivery.", true, "ato_recover"},
	ports.OpResume:        {ports.OpResume, ports.ScopeControl, "Resume an eligible task.", true, "ato_resume"},
	ports.OpInputAdd:      {ports.OpInputAdd, ports.ScopeControl, "Persist bounded task material.", true, "ato_input_add"},
	ports.OpInputList:     {ports.OpInputList, ports.ScopeRead, "Read ordered task input records.", false, "ato_input_list"},
	ports.OpReceipts:      {ports.OpReceipts, ports.ScopeRead, "Read a parent receipt page or one receipt by ID. Omit cursor and limit for detail.", false, "ato_receipts"},
	ports.OpReceiptAck:    {ports.OpReceiptAck, ports.ScopeControl, "Acknowledge processing through a receipt cursor.", true, "ato_receipt_ack"},
	ports.OpInbox:         {ports.OpInbox, ports.ScopeRead, "Read open human questions for one allowed task.", false, "ato_inbox"},
	ports.OpActionItems:   {ports.OpActionItems, ports.ScopeRead, "Page authorized human questions, manual acceptance, and reconciliation.", false, "ato_action_items"},
	ports.OpAnswer:        {ports.OpAnswer, ports.ScopeHuman, "Record an explicit human answer.", true, "ato_answer"},
	ports.OpAccept:        {ports.OpAccept, ports.ScopeHuman, "Record human acceptance.", true, "ato_accept"},
	ports.OpResolve:       {ports.OpResolve, ports.ScopeControl, "Record the exact resolved integration commit.", true, "ato_resolve"},
	ports.OpEvidence:      {ports.OpEvidence, ports.ScopeRead, "Read task evidence.", false, "ato_evidence"},
	ports.OpNodes:         {ports.OpNodes, ports.ScopeRead, "List execution nodes visible to this principal.", false, "ato_nodes"},
	ports.OpArtifact:      {ports.OpArtifact, ports.ScopeRead, "Read artifact manifest for a local workspace or cluster task.", false, "ato_artifact"},
	ports.OpArtifactRead:  {ports.OpArtifactRead, ports.ScopeRead, "Read artifact bytes for a local workspace or cluster task.", false, "ato_artifact_read"},
	ports.OpBinding:       {ports.OpBinding, ports.ScopeRead, "Read agent binding witnessed for a task.", false, "ato_binding"},

	ports.OpDecisionReceipt: {ports.OpDecisionReceipt, ports.ScopeHuman, "Read a recorded answer or acceptance decision.", false, "ato_decision_receipt"},
}

func init() {
	LocalOperations[ports.OpRepositoryProvision] = OperationMeta{ports.OpRepositoryProvision, ports.ScopeMaintain, "Provision a managed Git repository for the calling operator.", true, "ato_repository_provision"}
	LocalOperations[ports.OpBoardNotificationRead] = OperationMeta{ports.OpBoardNotificationRead, ports.ScopeRead, "Read authorized notification routes and deliveries.", false, ""}
	LocalOperations[ports.OpFeishuAccess] = OperationMeta{ports.OpFeishuAccess, ports.ScopeRead, "Check the current authority for a Feishu task association.", false, ""}
	LocalOperations[ports.OpBoardNotificationRoute] = OperationMeta{ports.OpBoardNotificationRoute, ports.ScopeRead, "Create and revoke explicitly authorized notification subscriptions.", true, ""}
	LocalOperations[ports.OpBoardNotificationSend] = OperationMeta{ports.OpBoardNotificationSend, ports.ScopeRead, "Reserve or confirm a delivery on an enrolled Feishu route.", true, ""}
	LocalOperations[ports.OpExecutionBoard] = OperationMeta{ports.OpExecutionBoard, ports.ScopeRead, "Read the authorized execution workbench.", false, ""}
}

// Mutations lists operations with durable idempotency keys on the network.
var Mutations = map[ports.Operation]bool{
	ports.OpRepositoryProvision: true,
	ports.OpLand:                true,
	ports.OpRecheck:             true,
	ports.OpCleanup:             true,
	ports.OpAsk:                 true,
	ports.OpSetReviewer:         true,
	ports.OpRuntimeDrain:        true,
	ports.OpSubmit:              true,
	ports.OpResume:              true,
	ports.OpRecover:             true,
	ports.OpStop:                true,
	ports.OpAnswer:              true,
	ports.OpAccept:              true,
	ports.OpResolve:             true,
	ports.OpInputAdd:            true,
	ports.OpReceiptAck:          true,
}

func NetworkOperations(authority ports.Authority) map[ports.Operation]OperationMeta {
	return ServerOperations(authority, false)
}

// ServerOperations combines authority-specific task operations with enabled automation.
func ServerOperations(authority ports.Authority, automation bool) map[ports.Operation]OperationMeta {
	ops := Operations(automation)
	if authority != ports.LocalAuthority {
		delete(ops, ports.OpTaskGoal)
		delete(ops, ports.OpTaskBrief)
		delete(ops, ports.OpTaskChanges)
		delete(ops, ports.OpTaskEvent)
	}
	if authority != ports.ClusterAuthority {
		delete(ops, ports.OpRepositoryProvision)
		for op := range WorkerVersionOperations {
			delete(ops, op)
		}
	}
	if !automation {
		delete(ops, ports.OpProjectResourceContent)
	}
	for op, meta := range LocalOperations {
		if !ports.CommandKind(op).StandaloneMaintenance() {
			continue
		}
		if authority != ports.ClusterAuthority {
			delete(ops, op)
			continue
		}
		meta.MCPTool = "ato_" + string(op)
		ops[op] = meta
	}
	return ops
}

// RoutesFor returns the active HTTP routes for the configured operation set.
func RoutesFor(ops map[ports.Operation]OperationMeta) []Route {
	var out []Route
	for _, r := range append(append(append([]Route{}, LocalRoutes...), ClusterRoutes...), automationRoutes...) {
		meta, ok := ops[r.Operation]
		// The legacy provider operation used POST. Historical reads use GET.
		if ok && (r.Operation != OpVCSReconcile || meta.Mutation == (r.Method == "POST")) {
			out = append(out, r)
		}
	}
	return out
}
