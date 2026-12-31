// Package catalog holds the shared operation, route, and scope manifest for transports.
package catalog

import (
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// Route binds an HTTP method and path pattern to a task operation.
type Route struct {
	Method    string
	Path      string
	Operation ports.Operation
}

// ExecutionBoardRoute is available when the execution board is enabled.
var ExecutionBoardRoute = Route{"GET", "/api/v1/execution-board", ports.OpExecutionBoard}

// SourceRead is the common allowlist for read-only source routing and discovery.
func SourceRead(op ports.Operation) bool {
	switch op {
	case ports.OpList, ports.OpStatus, ports.OpTrace, ports.OpActivity, ports.OpTaskSurface,
		ports.OpDiff, ports.OpReviews, ports.OpEvidence, ports.OpInputList, ports.OpInbox,
		ports.OpActionItems, ports.OpExecutionBoard, ports.OpDecisionReceipt, ports.OpReceipts:
		return true
	}
	return false
}

// LocalRoutes are served for a single-node deployment.
var LocalRoutes = []Route{
	{"GET", "/api/v1/github/pr-evidence", ports.OpGithubPREvidence},
	{"POST", "/api/v1/github/pr-evidence", ports.OpGithubPRRefresh},
	{"GET", "/api/v1/github/board", ports.OpGithubBoard},
	{"POST", "/api/v1/github/sync", ports.OpGithubSync},
	{"POST", "/api/v1/github/repositories", ports.OpGithubRepoAdd},
	{"POST", "/api/v1/github/repositories/{repo}/update", ports.OpGithubRepoUpdate},
	{"POST", "/api/v1/github/repositories/{repo}/remove", ports.OpGithubRepoRemove},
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
	ports.OpBoardNotificationRead:  {ports.OpBoardNotificationRead, ports.ScopeRead, "Read authorized notification routes and deliveries.", false, ""},
	ports.OpFeishuAccess:           {ports.OpFeishuAccess, ports.ScopeRead, "Check the current authority for a Feishu task association.", false, ""},
	ports.OpBoardNotificationRoute: {ports.OpBoardNotificationRoute, ports.ScopeRead, "Create and revoke explicitly authorized notification subscriptions.", true, ""},
	ports.OpBoardNotificationSend:  {ports.OpBoardNotificationSend, ports.ScopeRead, "Reserve or confirm a delivery on an enrolled Feishu route.", true, ""},
	ports.OpExecutionBoard:         {ports.OpExecutionBoard, ports.ScopeRead, "Read the authorized execution workbench.", false, ""},
}

func init() {
	for _, cluster := range []bool{false, true} {
		operations, err := contract.Operations(cluster, false)
		if err != nil {
			panic(err)
		}
		for _, entry := range operations {
			tool := "ato_" + string(entry.Operation)
			switch entry.Operation {
			case ports.OpWorktreeFacts, ports.OpTaskBrief, ports.OpTaskChanges, ports.OpTaskEvent, ports.OpTaskGoal,
				ports.OpLand, ports.OpRecheck, ports.OpCleanup, ports.OpAsk, ports.OpSetReviewer:
				tool = ""
			}
			LocalOperations[entry.Operation] = OperationMeta{entry.Operation, entry.Scope, entry.Description, entry.Mutation, tool}
		}
	}
}

// RequiresRequestKey reports whether the caller supplies a durable key.
// Batch edits carry keys per item and Feishu delivery operations use their
// own receipt keys.
func RequiresRequestKey(op ports.Operation) bool {
	switch op {
	case IssueBatch, ports.OpBoardNotificationRoute, ports.OpBoardNotificationSend:
		return false
	}
	meta, ok := Metadata(op)
	return ok && meta.Mutation
}

// ServerOperations combines authority-specific task operations with enabled automation.
func ServerOperations(authority ports.Authority, automation bool) map[ports.Operation]OperationMeta {
	ops := Operations()
	if authority != ports.LocalAuthority {
		delete(ops, ports.OpGithubPREvidence)
		delete(ops, ports.OpGithubPRRefresh)
		delete(ops, ports.OpGithubBoard)
		delete(ops, ports.OpGithubSync)
		delete(ops, ports.OpGithubRepoAdd)
		delete(ops, ports.OpGithubRepoUpdate)
		delete(ops, ports.OpGithubRepoRemove)
	}
	if authority != ports.LocalAuthority {
		delete(ops, ports.OpTaskGoal)
		delete(ops, ports.OpTaskBrief)
		delete(ops, ports.OpTaskChanges)
		delete(ops, ports.OpTaskEvent)
	}
	if authority != ports.ClusterAuthority {
		delete(ops, ports.OpRepositoryProvision)
		for op := range ops {
			if IsWorkerVersionOperation(op) {
				delete(ops, op)
			}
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
		if _, ok := ops[r.Operation]; ok {
			out = append(out, r)
		}
	}
	return out
}
