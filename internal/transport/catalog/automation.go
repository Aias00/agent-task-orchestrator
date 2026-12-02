package catalog

import (
	"maps"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

const (
	OpTriggerList      ports.Operation = "trigger_rule_list"
	OpTriggerPut       ports.Operation = "trigger_rule_put"
	OpTriggerGet       ports.Operation = "trigger_rule_get"
	OpTriggerFire      ports.Operation = "trigger_fire"
	OpTriggerReconcile ports.Operation = "trigger_reconcile"
	OpVCSSettle        ports.Operation = "vcs_settle"
	OpTriggerReceipts  ports.Operation = "trigger_receipts"
	OpVCSCreate        ports.Operation = "vcs_create"
	OpVCSBind          ports.Operation = "vcs_bind"
	OpVCSRefresh       ports.Operation = "vcs_refresh"
	OpVCSReconcile     ports.Operation = "vcs_reconcile"
	OpVCSTimeline      ports.Operation = "vcs_timeline"
	OpWakeupInbox      ports.Operation = "wakeup_inbox"
	OpTaskVCS          ports.Operation = "task_vcs"
)

var AutomationOperations = map[ports.Operation]OperationMeta{
	OpTriggerList:     {OpTriggerList, ports.ScopeRead, "List current project trigger rules.", false, "ato_trigger_rule_list"},
	OpTriggerPut:      {OpTriggerPut, ports.ScopeControl, "Publish, pause, or revoke a versioned trigger rule.", true, "ato_trigger_rule_put"},
	OpTriggerGet:      {OpTriggerGet, ports.ScopeRead, "Read a current or historical trigger rule version.", false, "ato_trigger_rule_get"},
	OpTriggerFire:     {OpTriggerFire, ports.ScopeControl, "Admit a manual trigger or a due external scheduler occurrence.", true, "ato_trigger_fire"},
	OpTriggerReceipts: {OpTriggerReceipts, ports.ScopeRead, "Read original and merged trigger receipts.", false, "ato_trigger_receipts"},
	OpVCSCreate:       {OpVCSCreate, ports.ScopeControl, "Create a same-repository pull or merge request using an authorized Git write grant.", true, "ato_vcs_create"},
	OpVCSBind:         {OpVCSBind, ports.ScopeControl, "Associate an existing pull or merge request with a task.", true, "ato_vcs_bind"},
	OpVCSRefresh:      {OpVCSRefresh, ports.ScopeRead, "Refresh verified pull request, CI and merge facts.", true, "ato_vcs_refresh"},
	OpVCSReconcile:    {OpVCSReconcile, ports.ScopeRead, "Look up an ambiguous Git write by its recorded correlation marker.", true, "ato_vcs_reconcile"},
	OpVCSTimeline:     {OpVCSTimeline, ports.ScopeRead, "Read the authorized Git records linked to an issue.", false, "ato_vcs_timeline"},
	OpWakeupInbox:     {OpWakeupInbox, ports.ScopeRead, "Read reminders routed to your currently assigned issues.", false, "ato_wakeup_inbox"},
	OpTaskVCS:         {OpTaskVCS, ports.ScopeRead, "Read Git deliveries associated with a task through its primary issue.", false, "ato_task_vcs"},
}

var HistoricalOperations = map[ports.Operation]OperationMeta{
	OpTriggerList:      AutomationOperations[OpTriggerList],
	OpTriggerGet:       AutomationOperations[OpTriggerGet],
	OpTriggerReceipts:  AutomationOperations[OpTriggerReceipts],
	OpWakeupInbox:      AutomationOperations[OpWakeupInbox],
	OpTaskVCS:          AutomationOperations[OpTaskVCS],
	OpVCSTimeline:      AutomationOperations[OpVCSTimeline],
	OpVCSReconcile:     {OpVCSReconcile, ports.ScopeRead, "Read a historical delivery receipt by ID.", false, "ato_vcs_reconcile"},
	OpVCSSettle:        {OpVCSSettle, ports.ScopeControl, "Record an external outcome for a pending historical delivery.", true, "ato_vcs_settle"},
	OpTriggerReconcile: {OpTriggerReconcile, ports.ScopeControl, "Reconcile a historical trigger delivery from retained receipts.", true, "ato_trigger_reconcile"},
}

func init() {
	Mutations[OpVCSSettle], Mutations[OpTriggerReconcile] = true, true
}

var automationRoutes = []Route{
	{"GET", "/api/v1/projects/{project_id}/trigger-rules", OpTriggerList},
	{"POST", "/api/v1/projects/{project_id}/trigger-rules", OpTriggerPut},
	{"GET", "/api/v1/projects/{project_id}/trigger-rules/{rule_id}", OpTriggerGet},
	{"POST", "/api/v1/projects/{project_id}/trigger-rules/{rule_id}/deliveries", OpTriggerFire},
	{"GET", "/api/v1/projects/{project_id}/trigger-rules/{rule_id}/deliveries", OpTriggerReceipts},
	{"POST", "/api/v1/vcs/pull-requests", OpVCSCreate},
	{"POST", "/api/v1/vcs/bindings", OpVCSBind},
	{"POST", "/api/v1/vcs/{receipt_id}/refresh", OpVCSRefresh},
	{"POST", "/api/v1/vcs/{receipt_id}/reconcile", OpVCSReconcile},
	{"GET", "/api/v1/vcs/{receipt_id}", OpVCSReconcile},
	{"POST", "/api/v1/vcs/{receipt_id}/settle", OpVCSSettle},
	{"POST", "/api/v1/projects/{project_id}/trigger-rules/{rule_id}/deliveries/{receipt_id}/reconcile", OpTriggerReconcile},
	{"GET", "/api/v1/issues/{issue_id}/vcs", OpVCSTimeline},
	{"GET", "/api/v1/me/wakeups", OpWakeupInbox},
	{"GET", "/api/v1/tasks/{task_id}/vcs", OpTaskVCS},
}

func Operations(automation bool) map[ports.Operation]OperationMeta {
	ops := maps.Clone(LocalOperations)
	maps.Copy(ops, HistoricalOperations)
	if automation {
		maps.Copy(ops, AutomationOperations)
	}
	return ops
}

func Metadata(op ports.Operation) (OperationMeta, bool) {
	if m, ok := LocalOperations[op]; ok {
		return m, true
	}
	if m, ok := HistoricalOperations[op]; ok {
		return m, true
	}
	m, ok := AutomationOperations[op]
	return m, ok
}
