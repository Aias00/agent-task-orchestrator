package presentation

import (
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type workerReceiptView struct {
	Provider        ports.ProviderKind         `json:"provider"`
	Protocol        string                     `json:"protocol"`
	Kind            string                     `json:"kind"`
	Fact            ports.WorkerDiagnosticFact `json:"fact"`
	MeasuredVersion string                     `json:"measured_version,omitempty"`
	Task            ports.TaskID               `json:"task_id"`
	Run             ports.RunID                `json:"run_id"`
	Event           ports.EventID              `json:"event_id"`
}

// BoardWorkerNodes projects the saved node evidence used in dispatch forms.
func BoardWorkerNodes(nodes []ports.NodeObservation) map[string]any {
	now := time.Now()
	rows := make([]map[string]any, 0, len(nodes))
	for _, node := range nodes {
		row := workerNodeFields(node, now)
		row["capacity"], row["reservations"] = node.Capacity, node.Reservations
		// The service has already filtered aliases by node grants. Diagnostic
		// samples can be absent or truncated and cannot authorize placement.
		row["repositories"] = node.Repositories
		rows = append(rows, row)
	}
	return map[string]any{"nodes": rows}
}

func workerNodeFields(node ports.NodeObservation, now time.Time) map[string]any {
	row := map[string]any{"node_id": string(node.Binding.Node), "current": node.Current, "ready": node.Ready}
	if node.Heartbeat != nil {
		row["heartbeat_at"] = node.Heartbeat.Unix()
	}
	if node.ObservedAt != nil {
		row["observed_at"] = node.ObservedAt.Unix()
	}
	if diagnostics := nodeWorkerDiagnostics(node, now); len(diagnostics) != 0 {
		row["worker_diagnostics"] = diagnostics
	}
	return row
}

func diagnosticFactAt(f ports.WorkerDiagnosticFact, now time.Time, current bool) ports.WorkerDiagnosticFact {
	f = contract.WorkerFactAt(f, now)
	if !current && f.ObservedAt != nil {
		f.State, f.NextStep = ports.WorkerExpired, "inspect_evidence"
	}
	return f
}

func nodeWorkerDiagnostics(node ports.NodeObservation, now time.Time) map[string]any {
	rows := contract.PublicWorkerDiagnostics(node.Capabilities.WorkerDiagnostics)
	for i := range rows {
		r := &rows[i]
		at := func(f ports.WorkerDiagnosticFact) ports.WorkerDiagnosticFact {
			return diagnosticFactAt(f, now, node.Current)
		}
		r.Installation, r.Preflight = at(r.Installation), at(r.Preflight)
		r.CLILogin, r.Model, r.Quota = at(r.CLILogin), at(r.Model), at(r.Quota)
		for j := range r.Sandbox {
			r.Sandbox[j].Fact = at(r.Sandbox[j].Fact)
		}
	}
	var receipts []workerReceiptView
	in := node.Capabilities.WorkerReceipts
	for _, r := range in[:min(len(in), ports.WorkerReceiptLimit)] {
		r, ok := contract.PublicWorkerReceipt(r)
		if !ok || r.Node == nil || *r.Node != node.Binding {
			continue
		}
		fact := diagnosticFactAt(r.Fact, now, node.Current && node.Ready)
		receipts = append(receipts, workerReceiptView{r.Provider, r.Protocol, r.Kind, fact, r.MeasuredVersion, r.Task, r.Run, r.EventID})
	}
	out := map[string]any{}
	expired := false
	for _, r := range rows {
		expired = expired || r.Preflight.State == ports.WorkerExpired || r.Installation.State == ports.WorkerExpired
		for _, mode := range r.Sandbox {
			expired = expired || mode.Fact.State == ports.WorkerExpired
		}
	}
	if len(rows) > 0 {
		out["workers"] = rows
		repositories := make([]map[string]any, 0, min(len(node.RepositoryStates), 64))
		for _, state := range node.RepositoryStates[:min(len(node.RepositoryStates), 64)] {
			if contract.ValidAlias(string(state.Alias)) {
				repositories = append(repositories, map[string]any{
					"alias": state.Alias, "access": nodeRepositoryAccess(state, now, node.Current),
				})
			}
		}
		if len(repositories) != 0 {
			out["repositories"] = repositories
		}
	}
	if len(receipts) > 0 {
		out["run_receipts"] = receipts
	}
	if f := node.Capabilities.WorktreeStorage; f != nil && f.Source == ports.WorkerStorageSource {
		storage := diagnosticFactAt(*f, now, node.Current)
		out["worktree_storage"] = storage
		expired = expired || storage.State == ports.WorkerExpired
	}
	if expired {
		out["refresh_hint"] = "refresh_worker_versions"
		if !node.Current {
			out["refresh_hint"] = "check_node_heartbeat"
		}
	}
	return out
}

func nodeRepositoryAccess(state ports.RepositoryState, now time.Time, current bool) ports.WorkerDiagnosticFact {
	fact, next := ports.WorkerPassed, "none"
	switch state.Error {
	case "", ports.ErrBaseCommitUnavailable:
	case ports.ErrInvalidRepo:
		fact, next = ports.WorkerFailedState, "check_repository"
	default:
		fact, next = ports.WorkerUnknown, "inspect_evidence"
	}
	return diagnosticFactAt(contract.WorkerFact(fact, ports.WorkerRepositorySource, state.ObservedAt, next), now, current)
}
