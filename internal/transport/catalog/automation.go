package catalog

import (
	"maps"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

const (
	OpTriggerList      ports.Operation = "trigger_rule_list"
	OpTriggerGet       ports.Operation = "trigger_rule_get"
	OpTriggerReconcile ports.Operation = "trigger_reconcile"
	OpVCSSettle        ports.Operation = "vcs_settle"
	OpTriggerReceipts  ports.Operation = "trigger_receipts"
	OpVCSReconcile     ports.Operation = "vcs_reconcile"
	OpVCSTimeline      ports.Operation = "vcs_timeline"
	OpWakeupInbox      ports.Operation = "wakeup_inbox"
	OpTaskVCS          ports.Operation = "task_vcs"
)

var HistoricalOperations = map[ports.Operation]OperationMeta{
	OpTriggerList:      {OpTriggerList, ports.ScopeRead, "List current project trigger rules.", false, "ato_trigger_rule_list"},
	OpTriggerGet:       {OpTriggerGet, ports.ScopeRead, "Read a current or historical trigger rule version.", false, "ato_trigger_rule_get"},
	OpTriggerReceipts:  {OpTriggerReceipts, ports.ScopeRead, "Read original and merged trigger receipts.", false, "ato_trigger_receipts"},
	OpVCSTimeline:      {OpVCSTimeline, ports.ScopeRead, "Read the authorized Git records linked to an issue.", false, "ato_vcs_timeline"},
	OpWakeupInbox:      {OpWakeupInbox, ports.ScopeRead, "Read reminders routed to your currently assigned issues.", false, "ato_wakeup_inbox"},
	OpTaskVCS:          {OpTaskVCS, ports.ScopeRead, "Read Git deliveries associated with a task through its primary issue.", false, "ato_task_vcs"},
	OpVCSReconcile:     {OpVCSReconcile, ports.ScopeRead, "Read a historical delivery receipt by ID.", false, "ato_vcs_reconcile"},
	OpVCSSettle:        {OpVCSSettle, ports.ScopeControl, "Record an external outcome for a pending historical delivery.", true, "ato_vcs_settle"},
	OpTriggerReconcile: {OpTriggerReconcile, ports.ScopeControl, "Reconcile a historical trigger delivery from retained receipts.", true, "ato_trigger_reconcile"},
}

var automationRoutes = []Route{
	{"GET", "/api/v1/projects/{project_id}/trigger-rules", OpTriggerList},
	{"GET", "/api/v1/projects/{project_id}/trigger-rules/{rule_id}", OpTriggerGet},
	{"GET", "/api/v1/projects/{project_id}/trigger-rules/{rule_id}/deliveries", OpTriggerReceipts},
	{"GET", "/api/v1/vcs/{receipt_id}", OpVCSReconcile},
	{"POST", "/api/v1/vcs/{receipt_id}/settle", OpVCSSettle},
	{"POST", "/api/v1/projects/{project_id}/trigger-rules/{rule_id}/deliveries/{receipt_id}/reconcile", OpTriggerReconcile},
	{"GET", "/api/v1/issues/{issue_id}/vcs", OpVCSTimeline},
	{"GET", "/api/v1/me/wakeups", OpWakeupInbox},
	{"GET", "/api/v1/tasks/{task_id}/vcs", OpTaskVCS},
}

func Operations() map[ports.Operation]OperationMeta {
	ops := maps.Clone(LocalOperations)
	maps.Copy(ops, HistoricalOperations)
	return ops
}

func Metadata(op ports.Operation) (OperationMeta, bool) {
	if m, ok := LocalOperations[op]; ok {
		return m, true
	}
	m, ok := HistoricalOperations[op]
	return m, ok
}
