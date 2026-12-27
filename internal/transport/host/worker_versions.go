package host

import (
	"context"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/provider"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
)

func LocalWorkerVersions(ctx context.Context, layout Layout, op ports.Operation, q ports.WorkerVersionRequest) (any, error) {
	ctx, stop := context.WithTimeout(ctx, ports.WorkerVersionWorkTimeout)
	defer stop()
	cfg, err := readSettings(layout)
	if err != nil {
		return nil, err
	}
	m := provider.WorkerVersions{Adapter: providerAdapter(layout, cfg), Config: cfg.WorkerReleases}
	switch op {
	case ports.OpWorkerVersions:
		report, err := m.Refresh(ctx)
		return contract.WorkerInventory(ports.NodeBinding{}, true, report.WorkerDiagnostics, time.Now()), err
	case ports.OpWorkerVersionPreview:
		return m.Preview(ctx, ports.NodeBinding{}, q)
	case ports.OpWorkerVersionStatus:
		return m.Status(q)
	case ports.OpWorkerVersionUpgrade:
		if err := contract.ValidateWorkerVersionRequest(op, q); err != nil {
			return nil, err
		}
		// A cluster-managed ledger also has reservations in PostgreSQL. The
		// controller operation is the entry point that fences both ledgers.
		if nodeJournalExists(layout.NodeJournalDB) {
			return nil, contract.Error(ports.ErrClusterTaskConfigRequired, nil)
		}
		codec := contract.Codec{Exec: platform.Executor{}, ATOHome: layout.Home}
		store, err := sqlite.OpenLocal(ctx, layout.TasksDB, codec, "local", true)
		if err != nil {
			return nil, err
		}
		defer store.Close()
		m.Maintenance = store.LockWorkerMaintenance
		return m.Upgrade(ctx, ports.NodeBinding{}, q)
	default:
		return nil, contract.Error(ports.ErrUsage, nil)
	}
}
