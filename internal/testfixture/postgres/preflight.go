// Package postgresfixture provides shared checks for disposable PostgreSQL tests.
package postgresfixture

import (
	"bytes"
	"context"
	_ "embed"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

//go:embed check_ipc.py
var ipcCheck string

var unresolved atomic.Bool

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
	if runtime.GOOS != "darwin" {
		return data, func() {}
	}
	if unresolved.Load() {
		t.Fatal("a previous PostgreSQL fixture left an unresolved IPC segment")
	}
	var state []byte
	call := func(phase string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "/usr/bin/python3", "-I", "-S", "-c", ipcCheck, phase, data)
		cmd.Stdin = bytes.NewReader(state)
		var diagnostics bytes.Buffer
		cmd.Stderr = &diagnostics
		out, err := cmd.Output()
		if diagnostics.Len() > 0 {
			t.Log(diagnostics.String())
		}
		return out, err
	}
	state, err = call("begin")
	if err != nil {
		t.Fatalf("PostgreSQL fixture IPC preflight: %v", err)
	}
	t.Cleanup(func() {
		if _, err := call("finish"); err != nil {
			clean = false
			unresolved.Store(true)
			t.Errorf("PostgreSQL fixture IPC cleanup: %v", err)
		}
	})
	return data, func() {
		next, err := call("observe")
		if err != nil {
			t.Errorf("PostgreSQL fixture IPC identity: %v", err)
			return
		}
		state = next
	}
}
