package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOpenWorkbenchWithoutLocalService(t *testing.T) {
	const root = "task-11111111111111111111111111111111"
	const child = "task-22222222222222222222222222222222"
	const run = "run-33333333333333333333333333333333"
	const mounted = "https://example.org/teams/alpha/workbench/board"
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("ATO_WORKBENCH_URL", "")
	check := func(want string, flags ...string) {
		t.Helper()
		var out, stderr bytes.Buffer
		args := append([]string{"web", "--print-url"}, flags...)
		code, handled := RunStandalone(t.Context(), Options{Out: &out, Err: &stderr}, args)
		if !handled || code != 0 || out.String() != want+"\n" || stderr.Len() != 0 {
			t.Fatalf("%v: handled=%v code=%d stdout=%q stderr=%q", args, handled, code, out.String(), stderr.String())
		}
	}
	const local = "http://127.0.0.1:8765/workbench/board/"
	check(local)
	check(local+"tasks/"+root, "--task-id", root)
	if err := os.Mkdir(filepath.Join(dir, "ato"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ato", "workbench-url"), []byte(mounted+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	check(mounted)
	check(mounted+"/tasks/"+root+"/"+child, "--task-id", root, "--child-task-id", child)
	const remote = "https://example.org/cluster/workbench/board/"
	const configured = remote + "?search=old&run=previous#board"
	t.Setenv("ATO_WORKBENCH_URL", configured)
	check(configured)
	check(remote+"tasks/"+root, "--task-id", root)
	check(remote+"tasks/"+root+"?run="+run, "--run-id", run, "--task-id", root)
	check(remote+"tasks/"+root+"/"+child+"?run="+run, "--task-id", root, "--child-task-id", child, "--run-id", run)
	t.Setenv("ATO_WORKBENCH_URL", "file:///etc/hosts")
	if _, err := workbenchURL(); err == nil {
		t.Fatal("unexpected non-HTTP browser target")
	}
}

func TestOpenWorkbenchRejectsInvalidTargets(t *testing.T) {
	const task = "task-11111111111111111111111111111111"
	const run = "run-33333333333333333333333333333333"
	t.Setenv("ATO_WORKBENCH_URL", "https://example.org/workbench/board/")
	for _, flags := range [][]string{
		{"--child-task-id", task}, {"--run-id", run}, {"--task-id", run}, {"--task-id="},
		{"--task-id", task, "--child-task-id", task}, {"--task-id", task, "--child-task-id", "../other"},
		{"--task-id", task, "--run-id", task}, {"--task-id", task, "--run-id", run + "&search=other"},
		{"--task-id", task, "--task-id", task}, {"--task-id", task, "--child-task-id="},
	} {
		var out, stderr bytes.Buffer
		args := append([]string{"web", "--print-url"}, flags...)
		code, handled := RunStandalone(t.Context(), Options{Out: &out, Err: &stderr}, args)
		if !handled || code == 0 || !strings.Contains(out.String(), `"code":"USAGE"`) || strings.Contains(out.String(), "example.org") {
			t.Fatalf("%v: handled=%v code=%d output=%q", args, handled, code, out.String())
		}
	}
}
