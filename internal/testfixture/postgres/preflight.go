// Package postgresfixture provides shared checks for disposable PostgreSQL tests.
package postgresfixture

import (
	_ "embed"
	"os/exec"
	"runtime"
	"testing"
)

//go:embed check_ipc.py
var ipcCheck string

// RequireIPC checks Darwin's current sandbox and slot capacity without allocating
// a segment. PostgreSQL can leave a segment behind even when shmget reports EPERM.
func RequireIPC(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "darwin" {
		return
	}
	cmd := exec.CommandContext(t.Context(), "/usr/bin/python3", "-I", "-S", "-c", ipcCheck)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("PostgreSQL fixture IPC preflight: %v: %s", err, output)
	}
}
