package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func TestStandaloneVersionAndInitialization(t *testing.T) {
	root := t.TempDir()
	t.Setenv("ATO_HOME", filepath.Join(root, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	var stdout, stderr bytes.Buffer
	opts := Options{Out: &stdout, Err: &stderr}
	run := func(args ...string) string {
		t.Helper()
		stdout.Reset()
		stderr.Reset()
		code, handled := RunStandalone(context.Background(), opts, args)
		if !handled || code != 0 {
			t.Fatalf("%v: handled=%v code=%d stdout=%s stderr=%s", args, handled, code, &stdout, &stderr)
		}
		return stdout.String()
	}
	if got := strings.TrimSpace(run("--version")); got != "ato "+host.Version {
		t.Fatalf("incorrect reporting binary version: %q", got)
	}
	layout := host.LayoutFromEnv()
	if _, err := os.Stat(layout.TasksDB); !os.IsNotExist(err) {
		t.Fatalf("version must leave a fresh ledger absent: %v", err)
	}
	initialize := []string{"system", "initialize", "--target", "node", "--confirm"}
	run(initialize...)
	run(initialize...)
	for _, path := range []string{layout.TasksDB, layout.RequestsDB, layout.NodeJournalDB} {
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
}
