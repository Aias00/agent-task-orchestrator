package provider

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestWorkerRepairRestoresActiveDirectory(t *testing.T) {
	m, bin := versionFixture(t)
	ctx := t.Context()
	kind := ports.ProviderCursor
	versionWrite(t, filepath.Join(bin, "cursor-agent"), []byte(versionScript("1.2.3", cursorHelpFixture, "", "exit 7")), 0700)
	archive := workerArchive(t, "bin/cursor-agent", versionScript("2.0.0", cursorHelpFixture, "", "exit 7"), nil)
	next := manifestFixture(t, m, kind, "2.0.0", archive, "")
	q := ports.WorkerVersionRequest{Key: "install", Provider: kind, Version: next.Version, Confirm: true}
	if got, err := m.Upgrade(ctx, ports.NodeBinding{}, q); err != nil || got.Result != "upgraded" {
		t.Fatalf("setup: %+v %v", got, err)
	}
	dir := workerReleasePath(m.root(), kind, next)
	marker := filepath.Join(dir, "original")
	versionWrite(t, marker, []byte("original"), 0600)
	sandbox := m.Adapter.Sandbox.(migrationSandbox)
	run := sandbox.runWithHooks
	sandbox.runWithHooks = func(req ports.SandboxRequest, cmd ports.ExecRequest, hooks ports.ExecHooks) (ports.ProcessResult, error) {
		if req.WorkerReleaseDir == dir {
			return ports.ProcessResult{Code: ports.ErrUnsupportedCapability}, nil
		}
		return run(req, cmd, hooks)
	}
	m.Adapter.Sandbox = sandbox
	q.Key = "repair"
	got, err := m.Upgrade(ctx, ports.NodeBinding{}, q)
	if err != nil || got.Stage != "post_switch_sandbox" || got.Rollback != "verified" {
		t.Fatalf("repair: %+v %v", got, err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("lost original during rollback: %v", err)
	}
	// Reopen after a crash between replacement and the post-switch check.
	q.Key = "interrupted-repair"
	state, err := readWorkerState(m.root())
	if err != nil {
		t.Fatal(err)
	}
	state.Pending = &workerChange{ID: workerChangeID(q), Old: next, Next: &next, Receipt: m.receipt(ports.NodeBinding{}, q),
		Witness: measureWorker(ctx, m.Adapter, kind, "").witness}
	if err := m.write(state); err != nil {
		t.Fatal(err)
	}
	candidate, err := os.MkdirTemp(m.root(), ".candidate-")
	if err != nil {
		t.Fatal(err)
	}
	if stage := m.installWorkerRelease(candidate, dir, m.releaseBackup(state.Pending.ID)); stage != "" {
		t.Fatal(stage)
	}
	if err := m.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("lost original during recovery: %v", err)
	}
}

func TestWorkerVersionUpgradeReplacesExistingReleaseDirectory(t *testing.T) {
	m, bin := versionFixture(t)
	ctx := t.Context()
	kind := ports.ProviderCursor
	old := filepath.Join(bin, "cursor-agent")
	versionWrite(t, old, []byte(versionScript("1.2.3", cursorHelpFixture, "", "exit 7")), 0700)
	archive := workerArchive(t, "bin/cursor-agent", versionScript("2.0.0", cursorHelpFixture, "", "exit 7"), nil)
	next := manifestFixture(t, m, kind, "2.0.0", archive, "")
	dir := workerReleasePath(m.root(), kind, next)
	marker := filepath.Join(filepath.Dir(m.Config.Manifest), "existing-package-executed")
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	existing := versionScript("2.0.0", cursorHelpFixture, "touch "+marker, "exit 7")
	versionWrite(t, filepath.Join(dir, "bin", "cursor-agent"), []byte(existing), 0700)
	got, err := m.Upgrade(ctx, ports.NodeBinding{}, ports.WorkerVersionRequest{Key: "existing", Provider: kind, Version: "2.0.0", Confirm: true})
	if err != nil || got.Result != "upgraded" {
		t.Fatalf("upgrade failed: %+v %v", got, err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pre-existing release directory was executed: %v", err)
	}
	installed, err := os.ReadFile(filepath.Join(dir, "bin", "cursor-agent"))
	if err != nil || strings.Contains(string(installed), marker) {
		t.Fatalf("installed package was not the validated candidate: %v", err)
	}
	if leftovers, err := filepath.Glob(filepath.Join(m.root(), ".previous-*")); err != nil || len(leftovers) != 0 {
		t.Fatalf("replacement backup was not cleaned: %v %v", leftovers, err)
	}
}

func TestWorkerVersionUpgradeReplacesSymlinkedReleaseDirectory(t *testing.T) {
	m, bin := versionFixture(t)
	ctx := t.Context()
	kind := ports.ProviderCursor
	old := filepath.Join(bin, "cursor-agent")
	versionWrite(t, old, []byte(versionScript("1.2.3", cursorHelpFixture, "", "exit 7")), 0700)
	archive := workerArchive(t, "bin/cursor-agent", versionScript("2.0.0", cursorHelpFixture, "", "exit 7"), nil)
	next := manifestFixture(t, m, kind, "2.0.0", archive, "")
	dir := workerReleasePath(m.root(), kind, next)
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.MkdirAll(filepath.Join(outside, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(outside, "bin", "cursor-agent")
	versionWrite(t, sentinel, []byte(versionScript("2.0.0", cursorHelpFixture, "", "exit 7")), 0700)
	if err := os.MkdirAll(m.root(), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, dir); err != nil {
		t.Fatal(err)
	}
	got, err := m.Upgrade(ctx, ports.NodeBinding{}, ports.WorkerVersionRequest{Key: "symlink", Provider: kind, Version: "2.0.0", Confirm: true})
	if err != nil || got.Result != "upgraded" {
		t.Fatalf("upgrade failed: %+v %v", got, err)
	}
	info, err := os.Lstat(dir)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		t.Fatalf("release directory is still linked: %+v %v", info, err)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("symlink target was modified: %v", err)
	}
	if leftovers, err := filepath.Glob(filepath.Join(m.root(), ".previous-*")); err != nil || len(leftovers) != 0 {
		t.Fatalf("replacement backup was not cleaned: %v %v", leftovers, err)
	}
}
