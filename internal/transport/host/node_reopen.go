package host

import (
	"context"
	"os"
	"path/filepath"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
)

// reopenNode clears only the local migration drain. The controller retains
// its own admission state until all nodes and their heartbeats are verified.
func reopenNode(ctx context.Context, layout Layout) (any, error) {
	if !filepath.IsAbs(os.Getenv("ATO_HOME")) || !filepath.IsAbs(os.Getenv("CODEX_HOME")) || layout != LayoutFromEnv() {
		return nil, contract.Error(ports.ErrInvalidServerConfig, nil)
	}
	if fi, err := os.Lstat(layout.NodeJournalDB); err != nil || !fi.Mode().IsRegular() {
		return nil, contract.Error(ports.ErrClusterTaskConfigRequired, nil)
	}
	for _, path := range []string{filepath.Join(filepath.Dir(layout.NodeJournalDB), "service.lock"), filepath.Join(layout.StateRoot, "observer.lock")} {
		lease, err := (platform.Locks{}).TryAcquire(ctx, path, true)
		if err != nil {
			return nil, contract.Error(ports.ErrBusy, nil)
		}
		defer lease.Release()
	}
	report, err := UpgradePreflight(ctx, nil)
	if err != nil {
		return nil, err
	}
	if len(report.ActiveRuns) != 0 || report.Observer == nil || report.Observer.Current {
		return nil, contract.Error(ports.ErrBusy, nil)
	}
	// The read-only preflight also supports older workflow schemas. Verify
	// that the node can open the current writable schema before admission.
	codec := contract.Codec{Exec: platform.Executor{}, ATOHome: layout.Home}
	parents, err := sqlite.OpenParents(ctx, layout.TasksDB, codec, false)
	if err != nil {
		return nil, err
	}
	defer parents.Close()
	store, err := sqlite.OpenLocal(ctx, layout.TasksDB, codec, "local", false, platform.Inspector{})
	if err != nil {
		return nil, err
	}
	defer store.Close()
	return store.CommitDrain(ctx, "local-operator", ports.Open)
}
