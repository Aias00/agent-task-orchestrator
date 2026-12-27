package platform

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestCleanupSandboxLinuxPreviewAndWorker(t *testing.T) {
	runDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("eval temp dir: %v", err)
	}
	marker := filepath.Join(runDir, "output.txt")
	if err := os.WriteFile(marker, []byte("keep"), 0600); err != nil {
		t.Fatalf("write marker: %v", err)
	}

	previewReq := ports.SandboxRequest{Role: ports.ProcessPreview, RuntimeDir: runDir}
	previewPrepared := ports.SandboxedExec{
		Exec: ports.ExecRequest{Argv: []string{bubblewrap, "--bind", runDir, mountRuntime, "--", "/bin/true"}},
	}
	if err := cleanupSandbox(previewReq, previewPrepared); err != nil {
		t.Fatalf("expected Linux ProcessPreview cleanup to succeed, got %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("ProcessPreview cleanup must preserve preview output under RuntimeDir: %v", err)
	}

	outsidePrepared := ports.SandboxedExec{
		Exec: ports.ExecRequest{Argv: []string{bubblewrap, "--bind", filepath.Dir(runDir), mountRuntime, "--", "/bin/true"}},
	}
	if err := cleanupSandbox(previewReq, outsidePrepared); err == nil {
		t.Fatal("expected ProcessPreview cleanup to reject bind outside RuntimeDir")
	}

	scratch, err := os.MkdirTemp(runDir, "sandbox-data-")
	if err != nil {
		t.Fatalf("mkdir scratch: %v", err)
	}
	workerReq := ports.SandboxRequest{Role: ports.ProcessWorker, RuntimeDir: runDir}
	workerPrepared := ports.SandboxedExec{
		Exec: ports.ExecRequest{Argv: []string{bubblewrap, "--bind", scratch, mountRuntime, "--", "/bin/true"}},
	}
	if err := cleanupSandbox(workerReq, workerPrepared); err != nil {
		t.Fatalf("expected worker scratch cleanup to succeed, got %v", err)
	}
	if _, err := os.Stat(scratch); !os.IsNotExist(err) {
		t.Fatalf("expected worker scratch directory to be removed, stat err=%v", err)
	}
}
