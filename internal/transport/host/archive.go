package host

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

func ArchiveWorktree(ctx context.Context, layout Layout, caller ports.Caller, req ports.WorktreeArchiveRequest) (out ports.ArchiveReceipt, err error) {
	root, err := localArchiveRoot(layout, caller)
	if err != nil {
		return out, err
	}
	taskDB := filepath.Join(root, filepath.Base(layout.TasksDB))
	exists, err := archiveLedger(taskDB)
	if err != nil {
		return out, err
	}
	if !exists {
		return out, contract.Error(ports.ErrNotFound, nil)
	}
	codec := contract.Codec{Exec: platform.Executor{}, ATOHome: layout.Home}
	store, err := sqlite.OpenArchiveLocal(ctx, taskDB, codec, platform.Inspector{})
	if err != nil {
		return out, err
	}
	defer store.Close()
	var parents *sqlite.Parents
	exists, err = archiveLedger(sqlite.ParentPath(taskDB))
	if err != nil {
		return out, err
	}
	if exists {
		parents, err = sqlite.OpenArchiveParents(ctx, taskDB, codec)
		if err != nil {
			return out, err
		}
		defer parents.Close()
	}
	git := &gitops.Repository{WorktreesDir: filepath.Join(root, "worktrees"), LocalStorage: localWorktreeStorage(root)}
	fs := gitops.WorktreeArchive{Repository: git}
	return store.ArchiveWorktree(ctx, parents, req, fs)
}

func localArchiveRoot(layout Layout, caller ports.Caller) (string, error) {
	if caller != auth.LocalCaller() || os.Getuid() != os.Geteuid() {
		return "", contract.Error(ports.ErrForbidden, nil)
	}
	// Canonicalize the configured root to bind ledgers and checkout paths.
	root, err := filepath.EvalSymlinks(layout.StateRoot)
	if err != nil {
		return "", contract.Error(ports.ErrNotFound, nil)
	}
	if _, err := os.Lstat(filepath.Join(root, "cluster-node", "node-journal.db")); !errors.Is(err, os.ErrNotExist) {
		return "", contract.Error(ports.ErrClusterTaskConfigRequired, nil)
	}
	return root, nil
}

func archiveLedger(path string) (bool, error) {
	st, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil || !st.Mode().IsRegular() {
		return false, contract.Error(ports.ErrBindingChanged, nil)
	}
	if owner, ok := st.Sys().(*syscall.Stat_t); !ok || int(owner.Uid) != os.Geteuid() {
		return false, contract.Error(ports.ErrForbidden, nil)
	}
	return true, nil
}
