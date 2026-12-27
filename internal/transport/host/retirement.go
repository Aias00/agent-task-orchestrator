package host

import (
	"context"
	"path/filepath"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
)

// RetireParentWorktrees opens only the two ledgers used by parent cleanup.
func RetireParentWorktrees(ctx context.Context, layout Layout, caller ports.Caller, id ports.TaskID, tokens []ports.SHA256) (out ports.ParentCleanupReport, err error) {
	root, err := localArchiveRoot(layout, caller)
	if err != nil {
		return out, err
	}
	taskDB := filepath.Join(root, filepath.Base(layout.TasksDB))
	for _, path := range []string{taskDB, sqlite.ParentPath(taskDB)} {
		exists, err := archiveLedger(path)
		if err != nil {
			return out, err
		}
		if !exists {
			return out, contract.Error(ports.ErrNotFound, &id)
		}
	}
	run := func() error {
		codec := contract.Codec{Exec: platform.Executor{}, ATOHome: layout.Home}
		store, err := sqlite.OpenParentCleanupLocal(ctx, taskDB, codec, platform.Inspector{})
		if err != nil {
			return err
		}
		defer store.Close()
		parents, err := sqlite.OpenParents(ctx, taskDB, codec, false)
		if err != nil {
			return err
		}
		defer parents.Close()
		git := &gitops.Repository{
			WorktreesDir:  filepath.Join(root, "worktrees"),
			LocalStorage:  localWorktreeStorage(root),
			ArtifactsDir:  filepath.Join(root, "artifacts"),
			CanonicalJSON: codec.CanonicalJSON,
			FrozenSpec: func(ctx context.Context, b ports.TaskBinding) (ports.FrozenSpec, error) {
				row, err := store.Task(ctx, b.ID)
				return row.Spec, err
			},
		}
		engine := parent.NewLocalEngine(parents, parent.LocalBackend{Store: store, Git: git}, git, nil)
		out, err = engine.RetireLocal(ctx, id, tokens, platform.CheckCheckoutUse)
		return err
	}
	if len(tokens) > 0 {
		err = sqlite.WithParentCleanupSchemas(ctx, taskDB, run)
	} else {
		err = run()
	}
	return out, err
}
