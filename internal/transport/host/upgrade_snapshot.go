package host

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
)

// SnapshotUpgradeSource saves the existing standalone ledgers into a new private home.
// The activation script rehearses against a disposable copy of this home.
func SnapshotUpgradeSource(ctx context.Context, layout Layout, destination string) (map[string]any, error) {
	if !filepath.IsAbs(destination) {
		return nil, contract.Error(ports.ErrUsage, nil)
	}
	if _, err := os.Lstat(layout.NodeJournalDB); !errors.Is(err, os.ErrNotExist) {
		return nil, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	schema, _, err := sqlite.UpgradeSourceSchema(ctx, layout.TasksDB)
	if err != nil {
		return nil, err
	}
	if schema != 7 {
		return nil, contract.Error(ports.ErrLocalSchemaMismatch, nil)
	}
	if err := os.Mkdir(destination, 0700); err != nil {
		return nil, err
	}
	dir := filepath.Join(destination, "v2")
	if err := os.Mkdir(dir, 0700); err != nil {
		return nil, err
	}
	task := filepath.Join(dir, "ato.db")
	for _, file := range []struct {
		source, target string
		optional       bool
	}{
		{layout.TasksDB, task, false}, {layout.RequestsDB, sqlite.RequestPath(task), false},
		{sqlite.ParentPath(layout.TasksDB), sqlite.ParentPath(task), true},
		{sqlite.ProjectPath(layout.TasksDB), sqlite.ProjectPath(task), true},
	} {
		if _, err := os.Stat(file.source); file.optional && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err := sqlite.BackupLedger(ctx, file.source, file.target); err != nil {
			return nil, err
		}
	}
	schema, draining, err := sqlite.UpgradeSourceSchema(ctx, task)
	if err == nil && schema != 7 {
		return nil, contract.Error(ports.ErrLocalSchemaMismatch, nil)
	}
	return map[string]any{"schema": 7, "draining": draining}, err
}
