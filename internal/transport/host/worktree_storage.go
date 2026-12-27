package host

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

const worktreeStorageSetting = "worktree_storage"

type WorktreeStorageStatus struct {
	Root       string `json:"root"`
	Worktrees  string `json:"worktrees"`
	Archives   string `json:"archives"`
	Configured bool   `json:"configured"`
	Available  bool   `json:"available"`
}

func localWorktreeStorage(stateRoot string) *gitops.LocalWorktreeStorage {
	return &gitops.LocalWorktreeStorage{StateRoot: stateRoot, Current: func() (gitops.WorktreeStorage, error) {
		cfg, err := readSettings(Layout{StateRoot: stateRoot})
		if err == nil && cfg.WorktreeStorage != (gitops.WorktreeStorage{}) {
			f, openErr := openOwnedSettings(filepath.Join(stateRoot, "settings.json"))
			if openErr != nil {
				return gitops.WorktreeStorage{}, contract.Error(ports.ErrInvalidServerConfig, nil)
			}
			defer f.Close()
			// Read the value from the same descriptor whose ownership was verified.
			cfg = settings{}
			err = json.NewDecoder(f).Decode(&cfg)
			if err != nil {
				err = contract.Error(ports.ErrInvalidServerConfig, nil)
			}
		}
		return cfg.WorktreeStorage, err
	}}
}

// ConfigureWorktreeStorage applies a local CLI change to the instance settings.
// Existing checkout reservations are independent of this setting.
func ConfigureWorktreeStorage(ctx context.Context, layout Layout, action, path string) (out WorktreeStorageStatus, err error) {
	if os.Getuid() != os.Geteuid() {
		return out, contract.Error(ports.ErrForbidden, nil)
	}
	state, err := filepath.EvalSymlinks(layout.StateRoot)
	if err != nil {
		return out, contract.Error(ports.ErrLocalSchemaMismatch, nil)
	}
	if _, err := os.Lstat(layout.NodeJournalDB); !errors.Is(err, os.ErrNotExist) {
		return out, contract.Error(ports.ErrClusterTaskConfigRequired, nil)
	}
	if ok, err := archiveLedger(filepath.Join(state, filepath.Base(layout.TasksDB))); err != nil || !ok {
		if err != nil {
			return out, err
		}
		return out, contract.Error(ports.ErrLocalSchemaMismatch, nil)
	}
	storage := localWorktreeStorage(state)
	settingsPath := filepath.Join(state, "settings.json")
	var target gitops.WorktreeStorage
	switch action {
	case "get":
		target, err = storage.Current()
	case "set", "reset":
		target, err = updateWorktreeStorage(ctx, storage, settingsPath, action, path)
	default:
		return out, contract.Error(ports.ErrUsage, nil)
	}
	if err != nil {
		return out, err
	}
	root, available := state, true
	if target != (gitops.WorktreeStorage{}) {
		root, available = target.Root, storage.Status(target) == nil
	}
	return WorktreeStorageStatus{Root: root, Worktrees: filepath.Join(root, "worktrees"),
		Archives: filepath.Join(root, "worktree-archives"), Configured: target != (gitops.WorktreeStorage{}), Available: available}, nil
}

func updateWorktreeStorage(ctx context.Context, storage *gitops.LocalWorktreeStorage, settingsPath, action, path string) (target gitops.WorktreeStorage, err error) {
	lease, err := (platform.Locks{}).Acquire(ctx, settingsPath+".lock", true)
	if err != nil {
		return target, err
	}
	defer lease.Release()
	fields, err := readSettingsFields(settingsPath)
	if err != nil {
		return target, err
	}
	if action == "set" {
		var prior gitops.WorktreeStorage
		if raw := fields[worktreeStorageSetting]; raw != nil && json.Unmarshal(raw, &prior) != nil {
			return target, contract.Error(ports.ErrInvalidServerConfig, nil)
		}
		if prior.Root != "" && prior.Root == path {
			return prior, storage.Status(prior)
		}
		target, err = storage.Initialize(path)
		if err != nil {
			return target, err
		}
		raw, err := json.Marshal(target)
		if err != nil {
			return target, err
		}
		fields[worktreeStorageSetting] = raw
	} else {
		if fields[worktreeStorageSetting] == nil {
			return target, nil
		}
		delete(fields, worktreeStorageSetting)
	}
	return target, writeSettingsFields(settingsPath, fields)
}

func readSettingsFields(path string) (map[string]json.RawMessage, error) {
	fields := make(map[string]json.RawMessage)
	f, err := openOwnedSettings(path)
	if errors.Is(err, os.ErrNotExist) {
		return fields, nil
	}
	bad := contract.Error(ports.ErrInvalidServerConfig, nil)
	if err != nil {
		return nil, bad
	}
	defer f.Close()
	raw, err := io.ReadAll(f)
	if err != nil || json.Unmarshal(raw, &fields) != nil || fields == nil {
		return nil, bad
	}
	return fields, nil
}

func openOwnedSettings(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0022 == 0 {
		if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) == os.Geteuid() {
			return f, nil
		}
	}
	f.Close()
	return nil, contract.Error(ports.ErrInvalidServerConfig, nil)
}

func writeSettingsFields(path string, fields map[string]json.RawMessage) error {
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	f, err := os.CreateTemp(filepath.Dir(path), ".settings-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	if err := errors.Join(enc.Encode(fields), f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	return dir.Sync()
}
