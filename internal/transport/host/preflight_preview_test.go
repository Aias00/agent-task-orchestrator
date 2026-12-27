package host

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestPreviewPreflightIsReadOnlyAndDetectsUnavailableStorage(t *testing.T) {
	home := t.TempDir()
	binDir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "cli-executed")

	// Place a fake codex executable on PATH that writes a marker if invoked.
	fakeCodex := filepath.Join(binDir, "codex")
	script := "#!/bin/sh\necho ran > " + marker + "\nexit 0\n"
	if err := os.WriteFile(fakeCodex, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("ATO_HOME", home)

	layout := LayoutFromEnv()
	if err := os.MkdirAll(layout.StateRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	// Configure an external worktree storage path that does not exist (simulating unmounted external disk).
	missingDisk := filepath.Join(t.TempDir(), "unmounted-volume", "worktrees")
	settingsJSON := `{"worktree_storage":{"root":"` + missingDisk + `","id":"external-disk-1"}}`
	if err := os.WriteFile(filepath.Join(layout.StateRoot, "settings.json"), []byte(settingsJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	spec := ports.FrozenSpec{
		Base: "0123456789abcdef0123456789abcdef01234567",
		Contract: ports.WorkerContract{
			Agent:   ports.AgentSelection{Kind: ports.ProviderCodex, Transport: ports.WorkerBatch},
			Sandbox: ports.SandboxPolicy{Mode: ports.SandboxWorkspaceWrite},
			Acceptance: []ports.Criterion{
				{ID: "c1", Checks: [][]string{{"sh", "-c", "true"}, {"./scripts/custom.sh"}}},
			},
		},
	}

	summary, err := PreviewPreflight(t.Context(), layout, nil, ports.PreflightPreviewRequest{
		Spec: &spec,
		Repo: ports.Repository{Alias: "demo"},
	})
	if err != nil {
		t.Fatalf("PreviewPreflight failed: %v", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("read-only PreviewPreflight executed candidate CLI (marker %s exists)", marker)
	}
	if summary.Target.Topology != "local" || summary.Target.Repository != "demo" {
		t.Fatalf("target = %+v", summary.Target)
	}
	if len(summary.Workers) != 1 || summary.Workers[0].Installation.State != ports.WorkerPassed ||
		summary.Workers[0].Preflight.State != ports.WorkerNotChecked ||
		summary.Workers[0].CLILogin.State != ports.WorkerUnknown {
		t.Fatalf("worker preflight = %+v", summary.Workers)
	}
	if summary.Repository.WorktreeStorage.State != ports.WorkerFailedState || summary.Repository.WorktreeStorage.NextStep != "check_storage" {
		t.Fatalf("worktree_storage = %+v, want failed/check_storage", summary.Repository.WorktreeStorage)
	}
	if len(summary.Repository.CheckTools) != 1 || summary.Repository.CheckTools[0].Tool != "sh" || summary.Repository.CheckTools[0].Fact.State != ports.WorkerPassed {
		t.Fatalf("check_tools = %+v, want [sh:passed]", summary.Repository.CheckTools)
	}
}
