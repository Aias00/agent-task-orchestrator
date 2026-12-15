package host

import (
	"context"
	"os"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
)

// WorkerDoctor is the local operator surface. Filesystem discovery is available
// without executing discovered CLIs. Version probing opts into the existing
// Worker identity and protocol checks before measuring the selected CLI.
func WorkerDoctor(ctx context.Context, layout Layout, versions bool) (ports.DoctorReport, error) {
	cfg, err := readSettings(layout)
	if err != nil {
		return ports.DoctorReport{}, err
	}
	adapter := providerAdapter(layout, cfg)
	report, err := adapter.Diagnose(ctx, ports.DoctorRequest{ProbeVersions: versions, InspectOnly: !versions})
	if err != nil {
		return report, err
	}
	codec := contract.Codec{Exec: platform.Executor{}, ATOHome: layout.Home}
	repository := contract.WorkerFact(ports.WorkerNotChecked, "", time.Time{}, "check_repository")
	if os.Getenv("ATO_REPO_ROOT") != "" {
		repos, err := repositoriesFromEnv(ctx, codec)
		state, next := ports.WorkerPassed, "none"
		if err != nil || len(repos) == 0 {
			state, next = ports.WorkerFailedState, "check_repository"
		}
		repository = contract.WorkerFact(state, ports.WorkerRepositorySource, time.Now(), next)
	}
	report.RepositoryAccess = &repository
	report.WorktreeStorage = worktreeStorageFact(layout, cfg.WorktreeStorage)
	if _, err := os.Stat(layout.TasksDB); err == nil && !nodeJournalExists(layout.NodeJournalDB) {
		if store, err := sqlite.OpenLocal(ctx, layout.TasksDB, codec, "local", true); err == nil {
			readCtx, cancel := context.WithTimeout(ctx, time.Second)
			report.WorkerReceipts, _ = store.WorkerDiagnosticReceipts(readCtx, nil, nil)
			cancel()
			store.Close()
		}
	}
	public := record.PublicCapabilities(report, ports.NodeBinding{})
	for i, diagnostic := range report.Diagnostics {
		public.Diagnostics[i].Detail = diagnostic.MissingCodexComponent
	}
	report = public
	now := time.Now()
	for i := range report.WorkerReceipts {
		report.WorkerReceipts[i].Fact = contract.WorkerFactAt(report.WorkerReceipts[i].Fact, now)
	}
	return report, ctx.Err()
}

func worktreeStorageFact(layout Layout, configured gitops.WorktreeStorage) *ports.WorkerDiagnosticFact {
	if configured == (gitops.WorktreeStorage{}) {
		return nil
	}
	storage := localWorktreeStorage(layout.StateRoot)
	target, err := storage.Current()
	state, next := ports.WorkerPassed, "none"
	if err != nil || target != configured || storage.Status(target) != nil {
		state, next = ports.WorkerFailedState, "check_storage"
	}
	fact := contract.WorkerFact(state, ports.WorkerStorageSource, time.Now(), next)
	return &fact
}

// Node worktrees use the service layout. Inspect the directory without
// creating worktrees or testing writes on a repository volume.
func nodeWorktreeStorageFact(layout Layout) *ports.WorkerDiagnosticFact {
	state, next := ports.WorkerPassed, "none"
	root, err := os.OpenRoot(layout.WorktreesDir)
	switch {
	case err == nil:
		root.Close()
	case os.IsNotExist(err):
		state, next = ports.WorkerNotChecked, "check_storage"
		if parent, err := os.OpenRoot(layout.StateRoot); err != nil {
			state = ports.WorkerFailedState
		} else {
			parent.Close()
		}
	default:
		state, next = ports.WorkerFailedState, "check_storage"
	}
	fact := contract.WorkerFact(state, ports.WorkerStorageSource, time.Now(), next)
	return &fact
}
