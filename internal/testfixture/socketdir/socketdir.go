// Package socketdir creates short, private fixture directories for Unix listeners.
package socketdir

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// New prefers the test runner's temporary volume. Service sockets also require
// trusted ancestors, including above the private directory created for a test.
func New(t *testing.T) string {
	t.Helper()
	base, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil || !usableBase(base) {
		base, err = filepath.EvalSymlinks("/tmp")
		if err != nil {
			t.Fatal(err)
		}
	}
	dir, err := os.MkdirTemp(base, "ato-uds-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func usableBase(dir string) bool {
	if len(filepath.Join(dir, "ato-uds-0123456789", "http.sock")) > 103 {
		return false
	}
	for {
		info, err := os.Stat(dir)
		if err != nil {
			return false
		}
		uid := int(info.Sys().(*syscall.Stat_t).Uid)
		if uid != 0 && uid != os.Geteuid() || info.Mode().Perm()&0022 != 0 && info.Mode()&os.ModeSticky == 0 {
			return false
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return true
		}
		dir = parent
	}
}
