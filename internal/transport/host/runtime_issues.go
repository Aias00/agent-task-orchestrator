package host

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

func openRuntimeInventory(ctx context.Context) (*Services, ports.RuntimeReport, error) {
	s, err := BootstrapReadOnly(ctx)
	if err != nil {
		return nil, ports.RuntimeReport{}, err
	}
	s.Requests, err = sqlite.OpenRequests(ctx, s.Layout.RequestsDB, s.Gateway.Backend.Codec, true)
	if err != nil {
		s.Close()
		return nil, ports.RuntimeReport{}, err
	}
	s.App.Journal = s.Requests
	report, err := s.Queries.RuntimeStatus(ctx, auth.LocalCaller())
	if err != nil {
		s.Close()
		return nil, ports.RuntimeReport{}, err
	}
	return s, report, nil
}

type issueTask struct {
	Task       ports.TaskID     `json:"task_id"`
	Status     ports.TaskState  `json:"status"`
	Reason     *ports.ErrorCode `json:"reason,omitempty"`
	Alerts     int              `json:"active_alerts"`
	Registered string           `json:"worktree_state,omitempty"`
	Observed   string           `json:"worktree_observation,omitempty"`
}

type issueIncident struct {
	Task   ports.TaskID    `json:"task_id,omitempty"`
	Reason ports.ErrorCode `json:"reason"`
}

type RuntimeIssues struct {
	Scope         string          `json:"scope"`
	Tasks         []issueTask     `json:"tasks"`
	Observed      int             `json:"recorded_present"`
	Discrepancies int             `json:"checkout_discrepancies"`
	Unresolved    []issueIncident `json:"unresolved"`
	Historical    []issueIncident `json:"historical_unresolved"`
	Pending       int             `json:"pending_commands"`
}

// LocalRuntimeIssues is a trusted, read-only CLI inspection of the local
// execution ledger. Never serialize incident details or recovery handles.
func LocalRuntimeIssues(ctx context.Context) (RuntimeIssues, error) {
	s, report, err := openRuntimeInventory(ctx)
	if err != nil {
		return RuntimeIssues{}, err
	}
	defer s.Close()
	rows, err := s.Local.Tasks(ctx, nil)
	if err != nil {
		return RuntimeIssues{}, err
	}
	counts, err := s.Local.ActiveAlertCounts(ctx)
	if err != nil {
		return RuntimeIssues{}, err
	}
	project := func(list []ports.Incident) []issueIncident {
		result := make([]issueIncident, 0, len(list))
		for _, i := range list {
			result = append(result, issueIncident{Task: i.Ref.TaskID, Reason: i.Reason})
		}
		return result
	}
	out := RuntimeIssues{Scope: "local_execution", Tasks: []issueTask{}, Pending: len(report.PendingCommands),
		Unresolved: project(report.Unresolved), Historical: project(report.HistoricalUnresolved)}
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return RuntimeIssues{}, err
		}
		id := row.Summary.Task.ID
		item := issueTask{Task: id, Status: row.Summary.State, Reason: row.Summary.Blocker, Alerts: counts[id], Registered: row.WorktreeState}
		include := item.Status == "blocked" || item.Alerts > 0
		if row.WorktreeState == "present" {
			out.Observed++
			item.Observed = observeTaskCheckout(row)
			if item.Observed != "linked" {
				out.Discrepancies++
				include = true
			}
		}
		if include {
			out.Tasks = append(out.Tasks, item)
		}
	}
	return out, nil
}
