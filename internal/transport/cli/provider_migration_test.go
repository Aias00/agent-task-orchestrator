package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func TestProviderMigrationGuestCLIPreflight(t *testing.T) {
	root := t.TempDir()
	worktree := filepath.Join(root, "source")
	if err := os.Mkdir(worktree, 0700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(worktree)
	home := filepath.Join(root, "ato")
	t.Setenv("ATO_HOME", home)
	layout := host.LayoutFromEnv()
	if err := os.MkdirAll(layout.StateRoot, 0700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"identity": "synthetic identity",
		"pin":      "* ssh-ed25519 synthetic\n",
	} {
		if err := os.WriteFile(filepath.Join(home, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(home, 0700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(root, "argv-executed")
	check := func(want string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		code, handled := RunStandalone(t.Context(), Options{Out: &stdout, Err: &stderr}, []string{
			"guest-test", "--", "/usr/bin/touch", marker,
		})
		if !handled || code != 2 || stdout.Len() != 0 || !strings.Contains(stderr.String(), want) {
			t.Fatalf("guest-test = %v/%d, stdout=%q stderr=%q", handled, code, stdout.String(), stderr.String())
		}
		for _, path := range []string{marker, layout.TasksDB} {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("failed guest preflight created %s: %v", path, err)
			}
		}
	}
	check("macos_test_guest")
	settings := `{"macos_test_guest":{"port":60222,"user":"ato-test","identity_file":"identity","known_hosts_file":"pin"}}`
	if err := os.WriteFile(filepath.Join(layout.StateRoot, "settings.json"), []byte(settings), 0600); err != nil {
		t.Fatal(err)
	}
	check("must pin one Ed25519 key")
}
