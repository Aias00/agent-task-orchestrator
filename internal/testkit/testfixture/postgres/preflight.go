// Package postgresfixture provides shared checks for disposable PostgreSQL tests.
package postgresfixture

import (
	"os"
	"path/filepath"
	"testing"
)

// RequireIPC checks whether the host permits a disposable PostgreSQL fixture
// without allocating shared memory.
func RequireIPC(t *testing.T) {
	t.Helper()
	if err := preflightIPC(t.Context()); err != nil {
		t.Fatalf("PostgreSQL fixture IPC preflight: %v", err)
	}
}

// TempData allocates a private directory and verifies cleanup after shutdown.
// Observe once after startup and again before shutdown to capture partial starts.
func TempData(t *testing.T, prefix string) (string, func()) {
	t.Helper()
	root, err := os.MkdirTemp("/tmp", prefix)
	if err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(root, "db")
	clean := true
	t.Cleanup(func() {
		_, err := os.Stat(filepath.Join(data, "postmaster.pid"))
		if !clean || !os.IsNotExist(err) {
			t.Errorf("preserved PostgreSQL fixture for inspection: %s", root)
			return
		}
		if err := os.RemoveAll(root); err != nil {
			t.Error(err)
		}
	})
	return data, trackIPC(t, data, func() {
		clean = false
	})
}
