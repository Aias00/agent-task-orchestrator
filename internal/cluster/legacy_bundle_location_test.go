package cluster

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestWorkflowBundleSelectsRetainedPythonArchiveAndRejectsAlias(t *testing.T) {
	root := t.TempDir()
	t.Setenv("ATO_HOME", root)
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	historic := filepath.Join(root, "workflow-bundles")
	modern := filepath.Join(root, "bundles")
	for _, dir := range []string{historic, modern} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	id := ports.SHA256(strings.Repeat("a", 64))
	if err := os.WriteFile(filepath.Join(historic, string(id)+".partial"), []byte("staged"), 0600); err != nil {
		t.Fatal(err)
	}
	store := Bundles{Directory: modern, LegacyDirectory: historic}
	selected, suffix, err := store.storedBundle(id)
	if err != nil || selected.Directory != historic || suffix != ".partial" {
		t.Fatalf("historical archive %s %s %v", selected.Directory, suffix, err)
	}
	fresh := ports.SHA256(strings.Repeat("b", 64))
	selected, suffix, err = store.storedBundle(fresh)
	if err != nil || selected.Directory != modern || suffix != ".incoming" {
		t.Fatalf("new archive %s %s %v", selected.Directory, suffix, err)
	}
	if err := os.Symlink(filepath.Join(historic, string(id)+".partial"), filepath.Join(modern, string(id)+".incoming")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.storedBundle(id); err == nil {
		t.Fatal("alias to an incoming file was accepted")
	}
}
