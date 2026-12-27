package validate

import (
	"strings"
	"unicode/utf8"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// ExecutionBoardQuery canonicalizes selectors for the reader and the HTTP cache.
func ExecutionBoardQuery(args map[string]any) (ports.ExecutionBoardQuery, error) {
	q := ports.ExecutionBoardQuery{Limit: ports.ExecutionBoardDefaultLimit, MemberLimit: ports.ExecutionBoardDefaultLimit}
	for field, value := range args {
		text, _ := value.(string)
		switch field {
		case "project_id":
			if !contract.ValidID(text, "project") {
				return q, usage()
			}
			id := ports.ProjectID(text)
			q.ProjectID = &id
		case "root_task_id":
			if !contract.ValidID(text, "task") {
				return q, usage()
			}
			id := ports.TaskID(text)
			q.RootTaskID = &id
		case "node":
			if !contract.ValidAlias(text) {
				return q, usage()
			}
			node := ports.NodeID(text)
			q.Node = &node
		case "display_phase":
			q.DisplayPhase = ports.DisplayPhase(text)
			switch q.DisplayPhase {
			case ports.PhaseStopping, ports.PhaseStopped, ports.PhaseReconciling, ports.PhaseAwaitingAcceptance,
				ports.PhasePassed, ports.PhaseBlocked, ports.PhaseNeedsInput, ports.PhaseAwaitingParentReceipt,
				ports.PhaseVerifying, ports.PhaseRunning, ports.PhaseQueued, ports.PhaseWaitingDependency,
				ports.PhaseUnknown, ports.PhaseNotifying:
			default:
				return q, usage()
			}
		case "responsible":
			q.Responsible = ports.ExecutionResponsible(text)
			switch q.Responsible {
			case ports.ResponsibleNone, ports.ResponsibleExecutionHost, ports.ResponsibleParentScheduler,
				ports.ResponsibleOperator, ports.ResponsibleController, ports.ResponsibleHuman,
				ports.ResponsibleWorker, ports.ResponsibleReviewer, ports.ResponsibleNode, ports.ResponsibleUpstreamMember:
			default:
				return q, usage()
			}
		case "assigned_to_me", "standalone_only":
			switch value {
			case true, "true":
				if field == "assigned_to_me" {
					q.AssignedToMe = true
				} else {
					q.StandaloneOnly = true
				}
			case false, "false":
			default:
				return q, usage()
			}
		case "search":
			if _, ok := value.(string); !ok || len(text) > 512 || !utf8.ValidString(text) {
				return q, usage()
			}
			q.Search = strings.ToLower(strings.TrimSpace(text))
		case "sort":
			q.Sort = ports.ExecutionBoardSort(text)
			if !q.Sort.Temporal() {
				return q, usage()
			}
		case "cursor", "member_cursor":
			if len(text) > 1024 || strings.IndexFunc(text, func(r rune) bool { return r < 33 || r > 126 }) >= 0 {
				return q, usage()
			}
			if _, ok := value.(string); !ok {
				return q, usage()
			}
			if field == "cursor" {
				q.Cursor = text
			} else {
				q.MemberCursor = text
			}
		case "limit", "member_limit":
			n, err := asInt(value)
			if err != nil || n < 1 {
				return q, usage()
			}
			if field == "limit" {
				q.Limit = int(min(n, ports.ExecutionBoardMaxLimit))
			} else {
				q.MemberLimit = int(min(n, ports.ExecutionBoardMaxLimit))
			}
		default:
			return q, usage()
		}
	}
	if q.RootTaskID == nil && q.MemberCursor != "" || q.RootTaskID != nil && q.Cursor != "" {
		return q, usage()
	}
	return q, nil
}
