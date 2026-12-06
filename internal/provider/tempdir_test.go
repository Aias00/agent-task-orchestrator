package provider

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// The fixtures share paths with Node and native tools which return physical
// paths. Match the isolated Go runner even when go test is invoked directly.
func TestMain(m *testing.M) {
	dir, err := filepath.EvalSymlinks(os.TempDir())
	if err == nil {
		err = os.Setenv("TMPDIR", dir)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

func TestACPXHostChecksPhysicalWorktree(t *testing.T) {
	work := t.TempDir()
	executable := filepath.Join(work, "tool")
	if err := os.WriteFile(executable, nil, 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "work")
	if err := os.Symlink(work, alias); err != nil {
		t.Fatal(err)
	}
	a := Adapter{Config: Config{ACPX: &ACPXConfig{Node: executable, Runtime: executable, Launcher: executable}}}
	if _, ok := a.acpHost(alias); ok {
		t.Fatal("worktree executable accepted through directory alias")
	}
}
