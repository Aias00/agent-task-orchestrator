package host

import (
	"context"
	"encoding/json"
	"os"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent/activity"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

func (q *LocalQueries) RuntimeStatus(ctx context.Context, c ports.Caller) (ports.RuntimeReport, error) {
	if err := q.authorize(ctx, c, ports.OpRuntimeStatus, nil, nil); err != nil {
		return ports.RuntimeReport{}, err
	}
	draining, err := q.Store.IsDraining(ctx)
	if err != nil {
		return ports.RuntimeReport{}, err
	}
	observer, err := q.Layout.ObserverStatus(ctx)
	if err != nil {
		return ports.RuntimeReport{}, err
	}
	report := ports.RuntimeReport{
		Runtime: ports.RuntimeInstance{Declaration: ports.RuntimeDeclaration{
			Role: "reporting_code", Version: Version, Schema: ports.LocalSchemaVersion,
			Handover: ports.RuntimeHandoverVersion, Policy: ports.ObserverOnly,
		}},
		Draining: draining, Observer: &observer, ActiveRuns: []ports.RunRecord{},
		Unresolved: []ports.Incident{}, HistoricalUnresolved: []ports.Incident{}, PendingCommands: []ports.CommandRecord{},
	}
	rows, err := q.Store.Tasks(ctx, nil)
	if err != nil {
		return ports.RuntimeReport{}, err
	}
	terminalTasks := make(map[ports.TaskID]bool, len(rows))
	for _, row := range rows {
		id := row.Summary.Task.ID
		terminalTasks[id] = task.TerminalState(string(row.Summary.State))
		if c.Origin != ports.OriginCLI {
			principal, ok := auth.PrincipalFromContext(ctx)
			if !ok || !principal.HasScope(ports.OpRuntimeStatus) || !(LocalTrust{Repos: q.Repos, WorkspaceDir: q.App.WorkspaceDir}).visibleTask(row.Summary.Task, principal) {
				continue
			}
		}
		run, owner, incident, err := q.Store.RuntimeTask(ctx, id)
		if err != nil {
			return ports.RuntimeReport{}, err
		}
		// A terminal task can retain an old failed attempt or cleanup marker in
		// its run history. It is historical only after the current run is also
		// quiescent. A retained child or unsettled run remains a live blocker.
		if incident != nil {
			if terminalTasks[id] && run == nil {
				report.HistoricalUnresolved = append(report.HistoricalUnresolved, *incident)
			} else {
				report.Unresolved = append(report.Unresolved, *incident)
			}
		}
		if run == nil {
			continue
		}
		report.ActiveRuns = append(report.ActiveRuns, *run)
		if owner != nil {
			obs, err := (platform.Inspector{}).Inspect(ctx, *owner.Process)
			owner.Current = err == nil && obs.Disposition == ports.ProcessLive && obs.Identity == *owner.Process
			if owner.Current && owner.Declaration.Version != "" {
				owner.State = ports.ObservationWitnessed
			}
			report.RunOwners = append(report.RunOwners, ports.RuntimeRunOwner{TaskID: id, RunID: run.Binding.RunID, Runtime: *owner})
		}
	}
	// Host-wide journals can include unbound requests or cluster task IDs.
	// Their inventory is only available to the local operator.
	if c == auth.LocalCaller() {
		journal, ok := q.App.Journal.(*sqlite.Requests)
		if gated, hasPolicy := q.App.Journal.(landingJournal); hasPolicy {
			journal, ok = gated.Requests, true
		}
		if !ok || journal == nil {
			return ports.RuntimeReport{}, contract.Error(ports.ErrUnsupportedCapability, nil)
		}
		requests, err := journal.UnresolvedRequests(ctx)
		if err != nil {
			return ports.RuntimeReport{}, err
		}
		for _, request := range requests {
			// Requests attached to completed or stopped tasks are historical
			// transport reservations. They remain available in the request
			// journal for audit, but must not keep a new controller in a
			// permanent upgrade-blocked state.
			if terminalTasks[request.Ref.TaskID] && !terminalReservationBlocks(request) {
				report.HistoricalUnresolved = append(report.HistoricalUnresolved, request)
			} else {
				report.Unresolved = append(report.Unresolved, request)
			}
		}
		if _, err := os.Stat(q.Layout.NodeJournalDB); err == nil {
			node, err := sqlite.OpenNode(ctx, q.Layout.NodeJournalDB, nil, true)
			if err != nil {
				return ports.RuntimeReport{}, err
			}
			defer node.Close()
			commands, err := node.PendingCommands(ctx)
			if err != nil {
				return ports.RuntimeReport{}, err
			}
			report.PendingCommands = append(report.PendingCommands, commands...)
		} else if !os.IsNotExist(err) {
			return ports.RuntimeReport{}, err
		}
	}
	return report, nil
}

// terminalReservationBlocks keeps effects whose external result can still be
// changed after the task reaches a terminal state in the local task table.
// Unknown or malformed operation details remain unresolved by default.
func terminalReservationBlocks(incident ports.Incident) bool {
	var detail struct {
		Operation ports.Operation `json:"operation"`
	}
	if err := json.Unmarshal(incident.Detail, &detail); err != nil {
		return true
	}
	return detail.Operation == ports.OpLand || detail.Operation == ports.OpAccept
}

func (q *LocalQueries) Nodes(ctx context.Context, c ports.Caller) ([]ports.NodeObservation, error) {
	if err := q.authorize(ctx, c, ports.OpNodes, nil, nil); err != nil {
		return nil, err
	}
	return nil, contract.Error(ports.ErrClusterTaskConfigRequired, nil)
}

func (q *LocalQueries) Health(ctx context.Context, c ports.Caller) (ports.HealthView, error) {
	if _, err := q.Store.IsDraining(ctx); err != nil {
		return ports.HealthView{}, err
	}
	return ports.HealthView{Authority: ports.LocalAuthority, Schema: ptr(ports.LocalSchemaVersion), Database: "sqlite", Status: "ready"}, nil
}

func (q *LocalQueries) activity(ctx context.Context, row ports.TaskRecord, run *ports.RunRecord, query ports.ActivityQuery) (ports.ActivityPage, error) {
	page := ports.ActivityPage{Events: []ports.ActivityEvent{}}
	for _, criterion := range row.Spec.Contract.Acceptance {
		if criterion.Kind == ports.CommandCriterion {
			page.Summary.ChecksTotal++
		}
	}
	if run == nil {
		return page, nil
	}
	stage := parentactivity.ReadStage(run.Stage, run.Binding.RunID)
	trend, passed, err := q.Store.ActivityReceipts(ctx, row.Summary.Task.ID, run.Binding.RunID, max(stage.Attempt, run.Binding.Attempt))
	if err != nil {
		return page, err
	}
	page.Summary.ReviewTrend, page.Summary.ChecksPassed = trend, passed
	if q.Runtime != "" {
		if err := runtime.ReadActivity(ctx, q.Runtime, *run, query.After, query.Limit, &page); err != nil {
			return page, err
		}
	}
	if q.App != nil && q.App.RejectMaterial != nil {
		page.ProtectText(func(s string) bool { return q.App.RejectMaterial([]byte(s)) })
	}
	return page, nil
}
