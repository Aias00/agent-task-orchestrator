package host

import (
	"context"
	"os"
	"path/filepath"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
)

// Maintenance uses the repositories' own schema transaction and drain fences.
// Each database has its own checkpoint and can be retried independently.
func Maintenance(ctx context.Context, layout Layout, action, target string) (any, error) {
	switch action {
	case "reopen-node":
		if target == "node" {
			return reopenNode(ctx, layout)
		}
	case "drain-legacy":
		if target == "local" {
			err := sqlite.DrainLegacyLocal(ctx, layout.TasksDB, "local-operator")
			return map[string]bool{"draining": true}, err
		}
	case "initialize":
		if err := os.MkdirAll(layout.StateRoot, 0700); err != nil {
			return nil, err
		}
		switch target {
		case "local", "node":
			if target == "node" && (!filepath.IsAbs(os.Getenv("ATO_HOME")) || !filepath.IsAbs(os.Getenv("CODEX_HOME"))) {
				return nil, contract.Error(ports.ErrInvalidServerConfig, nil)
			}
			if err := sqlite.InitializeLocal(ctx, layout.TasksDB); err != nil {
				return nil, err
			}
			if err := sqlite.InitializeRequests(ctx, layout.RequestsDB); err != nil {
				return nil, err
			}
			if err := sqlite.InitializeParents(ctx, layout.TasksDB); err != nil {
				return nil, err
			}
			schemas := map[string]int{"local": ports.LocalSchemaVersion, "parent": ports.ParentSchemaVersion}
			if target == "node" {
				if err := os.MkdirAll(filepath.Dir(layout.NodeJournalDB), 0700); err != nil {
					return nil, err
				}
				if err := sqlite.InitializeNode(ctx, layout.NodeJournalDB); err != nil {
					return nil, err
				}
				schemas["node"] = ports.NodeJournalVersion
			}
			return schemas, nil
		}
	case "migrate", "rollback":
		rollback := action == "rollback"
		switch target {
		case "local":
			if !rollback {
				version, err := sqlite.MigrateLocal(ctx, layout.TasksDB)
				return map[string]int{"local": version}, err
			}
		case "parent":
			if err := sqlite.MigrateParents(ctx, layout.TasksDB, rollback); err != nil {
				return nil, err
			}
			version := ports.ParentSchemaVersion
			if rollback {
				version--
			}
			return map[string]int{"parent": version}, nil
		}
	}
	return nil, contract.Error(ports.ErrUsage, nil)
}
