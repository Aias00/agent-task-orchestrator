//go:build darwin

package platform

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDarwinCheckoutInUse(t *testing.T) {
	checkout := t.TempDir()
	check := func(want bool) {
		t.Helper()
		if used, err := checkoutInUse(t.Context(), checkout); used != want || err != nil {
			t.Fatalf("checkoutInUse = (%t, %v), want (%t, nil)", used, err, want)
		}
	}
	check(false)

	path := filepath.Join(checkout, "tracked")
	if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing", filepath.Join(checkout, "broken-link")); err != nil {
		t.Fatal(err)
	}
	check(false)

	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	check(true)
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	check(false)
}

func TestDarwinCheckoutInUseUnreadableSubdirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can traverse directories with mode 0000")
	}
	checkout := t.TempDir()
	blocked := filepath.Join(checkout, "unreadable")
	if err := os.Mkdir(blocked, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(blocked, 0000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(blocked, 0700); err != nil {
			t.Error(err)
		}
	})
	if used, err := checkoutInUse(t.Context(), checkout); used || err == nil {
		t.Fatalf("checkoutInUse = (%t, %v), want (false, error) for the unreadable directory", used, err)
	}
}
