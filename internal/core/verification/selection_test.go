package verification

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
)

func TestGoSelectionMiss(t *testing.T) {
	for _, c := range []struct {
		argv []string
		out  string
		want bool
	}{
		{[]string{"go", "test", "-run=^X$", "./..."}, "ok\tfixture\t0.01s [no tests to run]", true},
		{[]string{"/bin/go", "test", "-json", "-run", "X"}, `{"Package":"p","Action":"output","Output":"testing: warning: no tests to run\n"}`, true},
		{[]string{"go", "test", "-run", "X"}, `{"Package":"p","Test":"TestY","Action":"output","Output":"testing: warning: no tests to run\n"}`, false},
		{[]string{"go", "test", "-run", "X"}, "?\tfoo\t[no test files]", false},
		{[]string{"go", "test", "-args", "-run", "X"}, "testing: warning: no tests to run", false},
		{[]string{"sh", "scripts/run_go_tests.sh", "-race", "-run", "X", "--", "./..."}, "testing: warning: no tests to run", true},
		{[]string{"sh", "-ec", "echo go test -run X"}, "testing: warning: no tests to run", false},
		{[]string{"bash", "-c", "sh scripts/run_go_tests.sh -- -run X"}, "testing: warning: no tests to run", false},
		{[]string{"sh", "-ec", "sh scripts/run_go_tests.sh -run X"}, "Missing passing TestFoo scenario", false},
		{[]string{"echo", "test", "-run=X"}, "testing: warning: no tests to run", false},
	} {
		if goSelectionMiss(c.argv, []byte(c.out)) != c.want {
			t.Errorf("%q %q", c.argv, c.out)
		}
	}
}

// Match the command substitution and failing coverage assertion used by a
// frozen integration check. Only the nested runner output is synthetic.
func TestWrappedGoSelectionFailureReceipt(t *testing.T) {
	run, wt, product := verifyFixture(t)
	dir := filepath.Join(wt.Path, "scripts")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "run_go_tests.sh"), []byte("printf 'ok  \\tfixture\\t0.01s [no tests to run]\\n'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	argv := []string{"/bin/sh", "-ec", `export ATO_INTEGRATION_GIT=1
result=$(sh scripts/run_go_tests.sh -race -v -run '^Test(Notice|FollowThrough)$' -- ./fixture)
printf '%s\n' "$result"
printf '%s\n' "$result" | grep '^--- PASS: TestNotice' >/dev/null || { echo 'Missing passing TestNotice scenario'; exit 1; }`}
	criteria := []ports.Criterion{{ID: "notification_integration", Kind: ports.CommandCriterion, Checks: [][]string{argv}}}
	tx := &checkTx{}
	c := Checks{Tasks: rowFixture{row: ports.TaskRecord{Worktree: &wt, Spec: ports.FrozenSpec{Contract: ports.WorkerContract{Acceptance: criteria}}}}, Products: &productFixture{ids: []ports.ProductID{product}}, Tx: tx, Exec: platform.Executor{}}
	set, err := c.RunChecks(t.Context(), ports.CheckRequest{Binding: run, Worktree: wt, Criteria: criteria, Snapshot: &product, Inputs: ports.InputSnapshot{Digest: contract.SHA256([]byte("[]"))}})
	if err != nil || set.Passed || len(tx.saved) != 1 || len(set.Receipts) != 1 {
		t.Fatalf("receipt: %+v %v", set, err)
	}
	r := set.Receipts[0]
	if r.State != "failed" || r.Diagnostic == nil || r.Diagnostic.ExitCode != 1 || !strings.Contains(r.Excerpt, "Missing passing TestNotice") || !strings.Contains(r.Excerpt, "[ATO] Go reported no tests") {
		t.Fatalf("unexpected diagnostics %+v", r)
	}
}
