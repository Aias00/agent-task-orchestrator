package host

import (
	"context"
	"os"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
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
		Unresolved: []ports.Incident{}, PendingCommands: []ports.CommandRecord{},
	}
	rows, err := q.Store.Tasks(ctx, nil)
	if err != nil {
		return ports.RuntimeReport{}, err
	}
	for _, row := range rows {
		id := row.Summary.Task.ID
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
		if incident != nil {
			report.Unresolved = append(report.Unresolved, *incident)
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
		if !ok || journal == nil {
			return ports.RuntimeReport{}, contract.Error(ports.ErrUnsupportedCapability, nil)
		}
		requests, err := journal.UnresolvedRequests(ctx)
		if err != nil {
			return ports.RuntimeReport{}, err
		}
		report.Unresolved = append(report.Unresolved, requests...)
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
