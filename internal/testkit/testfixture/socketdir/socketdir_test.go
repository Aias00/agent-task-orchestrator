package socketdir

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSharedAncestorCannotHostPrivateListener(t *testing.T) {
	system, err := filepath.EvalSymlinks("/tmp")
	if err != nil {
		t.Fatal(err)
	}
	base, err := os.MkdirTemp(system, "sock-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	private := filepath.Join(base, "private")
	if err := os.Mkdir(private, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", private)
	if got := New(t); filepath.Dir(got) != private {
		t.Fatalf("trusted fixture parent %s: got %s", private, got)
	}
	if err := os.Chmod(base, 0770); err != nil {
		t.Fatal(err)
	}
	if got := New(t); filepath.Dir(got) != system {
		t.Fatalf("used a group-writable ancestor for listener %s", got)
	}
}
