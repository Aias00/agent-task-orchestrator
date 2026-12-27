package task

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func ValidHistoryReason(reason string) bool {
	return reason != "" && reason == strings.TrimSpace(reason) && len(reason) <= 512 &&
		utf8.ValidString(reason) && !strings.ContainsFunc(reason, unicode.IsControl)
}

func ValidHistoryView(view ports.TaskHistoryView) bool {
	switch view {
	case ports.HistoryDefault, ports.HistoryOnly, ports.HistoryArchived, ports.HistoryAll, ports.HistoryPendingAcceptance:
		return true
	}
	return false
}

func ValidateHistoryRequest(req ports.TaskHistoryRequest) error {
	if !contract.ValidID(string(req.Task), "task") || !ValidHistoryReason(req.Reason) ||
		req.Key != nil && !contract.ValidRequestKey(string(*req.Key)) {
		return contract.Error(ports.ErrUsage, nil)
	}
	switch req.Action {
	case ports.HistorySupersede:
		if contract.ValidID(string(req.By), "task") && req.By != req.Task {
			return nil
		}
	case ports.HistoryWithdraw, ports.HistoryArchive, ports.HistoryRestore:
		if req.By == "" {
			return nil
		}
	}
	return contract.Error(ports.ErrUsage, nil)
}

func MatchesHistoryView(row ports.TaskSummary, view ports.TaskHistoryView) bool {
	archived := row.History != nil && row.History.Archived
	switch view {
	case ports.HistoryDefault:
		return !archived
	case ports.HistoryArchived:
		return archived
	case ports.HistoryOnly:
		return row.History != nil
	case ports.HistoryPendingAcceptance:
		return row.PendingAcceptance
	case ports.HistoryAll:
		return true
	}
	return false
}
