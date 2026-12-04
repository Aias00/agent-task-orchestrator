package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestOpenWorkbenchWithoutLocalService(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("ATO_WORKBENCH_URL", "")
	check := func(want string) {
		t.Helper()
		var out bytes.Buffer
		code, handled := RunStandalone(t.Context(), Options{Out: &out}, []string{"open", "--print-url"})
		if !handled || code != 0 || out.String() != want+"\n" {
			t.Fatalf("handled=%v code=%d output=%q", handled, code, out.String())
		}
	}
	check("http://127.0.0.1:8765/workbench/board/")
	if err := os.Mkdir(filepath.Join(dir, "ato"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ato", "workbench-url"), []byte("https://example.org/team/workbench/board/\n"), 0600); err != nil {
		t.Fatal(err)
	}
	check("https://example.org/team/workbench/board/")
	t.Setenv("ATO_WORKBENCH_URL", "http://localhost:8080/workbench/board/")
	check("http://localhost:8080/workbench/board/")
	t.Setenv("ATO_WORKBENCH_URL", "file:///etc/hosts")
	if _, err := workbenchURL(); err == nil {
		t.Fatal("unexpected non-HTTP browser target")
	}
}
