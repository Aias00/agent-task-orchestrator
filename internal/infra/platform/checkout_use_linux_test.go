package platform

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestCheckoutLinkInUseWithAliasedCWD(t *testing.T) {
	fixture := t.TempDir()
	checkout := filepath.Join(fixture, "checkout")
	if err := os.MkdirAll(filepath.Join(checkout, "subdir"), 0700); err != nil {
		t.Fatal(err)
	}
	inodes, err := checkoutInodes(t.Context(), checkout)
	if err != nil {
		t.Fatal(err)
	}
	// Model a procfs cwd link that reaches the same directory through an alias.
	alias := filepath.Join(fixture, "alias")
	if err := os.Symlink(checkout, alias); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(alias, "subdir")
	cwd := filepath.Join(fixture, "cwd")
	if err := os.Symlink(target, cwd); err != nil {
		t.Fatal(err)
	}
	if insideWorktree(checkout, target) || !checkoutLinkInUse(checkout, inodes, cwd) {
		t.Fatal("checkout user through a directory alias was missed")
	}
}

func TestCheckoutUseWithAliasedFileDescriptor(t *testing.T) {
	fixture := t.TempDir()
	checkout := filepath.Join(fixture, "checkout")
	if err := os.Mkdir(checkout, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(checkout, "tracked")
	if err := os.WriteFile(file, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	// A hard link gives procfs a distinct path to the same inode without
	// requiring mount privileges in the test runner.
	alias := filepath.Join(fixture, "alias")
	if err := os.Link(file, alias); err != nil {
		t.Fatal(err)
	}
	open, err := os.Open(alias)
	if err != nil {
		t.Fatal(err)
	}
	defer open.Close()
	fd := "/proc/self/fd/" + strconv.FormatUint(uint64(open.Fd()), 10)
	target, err := os.Readlink(fd)
	if err != nil || target != alias {
		t.Fatalf("expected a descriptor outside the checkout, got %q (%v)", target, err)
	}
	used, err := checkoutInUse(t.Context(), checkout)
	if err != nil || !used {
		t.Fatalf("aliased regular-file descriptor was missed: %v", err)
	}
	if err := open.Close(); err != nil {
		t.Fatal(err)
	}
	used, err = checkoutInUse(t.Context(), checkout)
	if err != nil || used {
		t.Fatalf("closed alias still blocked the checkout: used=%t, err=%v", used, err)
	}
}
