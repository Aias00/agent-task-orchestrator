package host

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestWorkerDoctorReportsLocalAccessSeparately(t *testing.T) {
	state := t.TempDir()
	absent := filepath.Join(state, "unmounted")
	t.Setenv("HOME", state)
	t.Setenv("PATH", "")
	t.Setenv("ATO_REPO_ROOT", absent)
	if err := os.WriteFile(filepath.Join(state, "settings.json"), []byte(`{"worktree_storage":{"root":"`+absent+`","id":"fixture"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	layout := Layout{StateRoot: state, WorktreesDir: filepath.Join(state, "worktrees")}
	report, err := WorkerDoctor(t.Context(), layout, false)
	if err != nil || report.RepositoryAccess == nil || report.RepositoryAccess.State != ports.WorkerFailedState ||
		report.RepositoryAccess.Source != ports.WorkerRepositorySource || report.WorktreeStorage == nil ||
		report.WorktreeStorage.State != ports.WorkerFailedState || report.WorktreeStorage.Source != ports.WorkerStorageSource {
		t.Fatalf("storage=%+v repository=%+v err=%v", report.WorktreeStorage, report.RepositoryAccess, err)
	}
	if got := nodeWorktreeStorageFact(layout); got.State != ports.WorkerNotChecked {
		t.Fatalf("missing worktree directory = %+v", got)
	}
	if err := os.Mkdir(layout.WorktreesDir, 0700); err != nil {
		t.Fatal(err)
	}
	if got := nodeWorktreeStorageFact(layout); got.State != ports.WorkerPassed {
		t.Fatalf("readable worktree directory = %+v", got)
	}
	if got := worktreeStorageFact(layout, gitops.WorktreeStorage{}); got != nil {
		t.Fatalf("unconfigured external storage = %+v", got)
	}
}
