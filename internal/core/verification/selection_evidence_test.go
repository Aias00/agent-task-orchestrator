package verification

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
)

func TestPartialSelectionEvidence(t *testing.T) {
	run, wt, product := verifyFixture(t)
	// Exercise cmd/go's own top-level records, including a lookalike subtest.
	var source strings.Builder
	source.WriteString(`package fixture
import (
    "fmt"
    "testing"
)
func TestCase01(t *testing.T) {
    t.Attr("source", "fixture-only")
    t.Run("TestCase14", func(t *testing.T) {})
}
func TestOmitted(t *testing.T) {
    t.Attr("reason", "fixture-only")
    t.Skip("fixture")
}
func TestPassLog(t *testing.T) { fmt.Println("--- PASS: TestTwo (0.00s)") }
func TestSkipLog(t *testing.T) { fmt.Println("--- SKIP: TestTwo (0.00s)") }
var first = true
func TestMixed(t *testing.T) {
    if first {
        first = false
        t.Skip("first round")
    }
}
`)
	var names []string
	for n := 1; n <= 17; n++ {
		name := fmt.Sprintf("TestCase%02d", n)
		names = append(names, name)
		if n >= 2 && n <= 13 {
			fmt.Fprintf(&source, "func %s(t *testing.T) {}\n", name)
		}
	}
	for name, data := range map[string]string{
		"go.mod":        "module fixture\n\ngo 1.25\n",
		"cases_test.go": source.String(),
	} {
		if err := os.WriteFile(filepath.Join(wt.Path, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	env := []string{"GOPROXY=off", "GOTOOLCHAIN=local", "GOWORK=off", "GOMAXPROCS=2"}
	for _, key := range []string{"PATH", "HOME", "TMPDIR", "GOTMPDIR", "GOPATH", "GOCACHE", "GOMODCACHE"} {
		if value := os.Getenv(key); value != "" {
			env = append(env, key+"="+value)
		}
	}
	check := func(t *testing.T, exec ports.Exec, wantExit int, commands ...[]string) ports.CheckReceipt {
		t.Helper()
		criteria := []ports.Criterion{{ID: "selection", Kind: ports.CommandCriterion, Checks: commands}}
		tx := &checkTx{}
		c := Checks{
			Tasks:    rowFixture{row: ports.TaskRecord{Worktree: &wt, Spec: ports.FrozenSpec{Contract: ports.WorkerContract{Acceptance: criteria}}}},
			Products: &productFixture{ids: []ports.ProductID{product}},
			Tx:       tx, Exec: exec, Env: env,
			TransportCredentialValues: []string{"SyntheticKey"},
		}
		set, err := c.RunChecks(t.Context(), ports.CheckRequest{Binding: run, Worktree: wt, Criteria: criteria, Snapshot: &product,
			Inputs: ports.InputSnapshot{Digest: contract.SHA256([]byte("[]"))}})
		if err != nil || len(tx.saved) != 1 || len(set.Receipts) != 1 || set.Passed != (wantExit == 0) {
			t.Fatalf("RunChecks = %+v, %v", set, err)
		}
		r := tx.saved[0].Receipts[0]
		if wantExit == 0 && (r.State != "passed" || r.Diagnostic != nil) ||
			wantExit != 0 && (r.State != "failed" || r.Diagnostic == nil || r.Diagnostic.ExitCode != wantExit) {
			t.Fatalf("exit status changed: %+v", r)
		}
		return r
	}

	selector := "^(" + strings.Join(names, "|") + ")$"
	wrapped := []string{"/bin/sh", "-ec", `result=$(go test -count=1 -v -run '` + selector + `' .)
printf '%s\n' "$result"
printf '%s\n' "$result" | grep '^--- PASS: TestCase14 ' >/dev/null`}
	r := check(t, platform.Executor{}, 1, wrapped)
	if !strings.Contains(r.Excerpt, "13 of 17 expected top-level tests passed") ||
		!strings.Contains(r.Excerpt, "Missing: TestCase14, TestCase15, TestCase16, TestCase17.") ||
		r.Diagnostic.CommandIndex != 1 {
		t.Fatalf("partial evidence: %+v", r)
	}

	all := []string{"go", "test", "-v", "-run=^(" + strings.Join(names[:13], "|") + ")$", "."}
	r = check(t, platform.Executor{}, 0, all)
	if strings.Contains(r.Excerpt, "[ATO]") || !strings.Contains(r.Excerpt, "--- PASS: TestCase13 ") {
		t.Fatalf("fully covered selection: %s", r.Excerpt)
	}

	// A quoted command example followed by real output is still just printf.
	sample := []string{"sh", "-ec", `printf '%s\n' "example
go test -v -run '` + selector + `' .
$1"`, "fixture", r.Excerpt}
	t.Run("quoted example", func(t *testing.T) {
		got := check(t, platform.Executor{}, 0, sample)
		if !strings.Contains(got.Excerpt, "go test -v -run") || !strings.Contains(got.Excerpt, "--- PASS: TestCase13 ") {
			t.Fatalf("missing example or report: %s", got.Excerpt)
		}
		if strings.Contains(got.Excerpt, "[ATO]") {
			t.Fatalf("printf mistaken for a Go invocation: %s", got.Excerpt)
		}
	})

	const pair = `-run '^Test(Case02|Case03)$' .`
	t.Run("verbose tail", func(t *testing.T) {
		cmd := []string{"sh", "-ec", `r=$(go test -v ` + pair + `)
printf '%s\n' "$r" | tail -n 4`}
		got := check(t, platform.Executor{}, 0, cmd)
		report, hint, _ := strings.Cut(got.Excerpt, "[ATO]")
		if strings.Contains(report, "TestCase02") || !strings.Contains(report, "=== RUN   TestCase03") ||
			!strings.Contains(report, "ok  \tfixture") {
			t.Fatalf("expected only the second test and package summary: %s", got.Excerpt)
		}
		if hint != "" {
			t.Fatalf("tail mistaken for a full report: %s", hint)
		}
	})
	t.Run("filtered JSON", func(t *testing.T) {
		cmd := []string{"sh", "-ec", `r=$(go test -json ` + pair + `)
printf '%s\n' "$r" | grep -v TestCase02`}
		got := check(t, platform.Executor{}, 0, cmd)
		report, hint, _ := strings.Cut(got.Excerpt, "[ATO]")
		if strings.Contains(report, "TestCase02") || !strings.Contains(report, "TestCase03") ||
			!strings.Contains(report, `"Action":"start"`) || !strings.Contains(report, `"Action":"pass","Package":"fixture","Elapsed"`) {
			t.Fatalf("expected filtered package stream: %s", got.Excerpt)
		}
		if hint != "" {
			t.Fatalf("filtered JSON mistaken for a full report: %s", hint)
		}
	})
	t.Run("redirect before skip", func(t *testing.T) {
		cmd := []string{"sh", "-ec", `go test -v ` + pair + ` >&1 -skip '^TestCase03$'`}
		got := check(t, platform.Executor{}, 0, cmd)
		if !strings.Contains(got.Excerpt, "--- PASS: TestCase02 ") || strings.Contains(got.Excerpt, "=== RUN   TestCase03") {
			t.Fatalf("skip flag not applied: %s", got.Excerpt)
		}
		if strings.Contains(got.Excerpt, "[ATO]") {
			t.Fatalf("excluded test reported as missing: %s", got.Excerpt)
		}
	})
	for name, status := range map[string]string{"TestPassLog": "PASS", "TestSkipLog": "SKIP"} {
		t.Run("unpaired "+status, func(t *testing.T) {
			cmd := []string{"go", "test", "-v", "-run", "^(" + name + "|TestTwo|TestThree)$", "."}
			got := check(t, platform.Executor{}, 0, cmd)
			if !strings.Contains(got.Excerpt, "--- "+status+": TestTwo (0.00s)") || strings.Contains(got.Excerpt, "=== RUN   TestTwo") {
				t.Fatalf("expected an unpaired log line: %s", got.Excerpt)
			}
			if strings.Contains(got.Excerpt, "[ATO]") {
				t.Fatalf("unpaired log counted as a result: %s", got.Excerpt)
			}
		})
	}

	jsonCheck := []string{"go", "test", "-json", "-run", "^Test(Case01|Omitted|Case14|SyntheticKey)$", "."}
	r = check(t, platform.Executor{}, 0, jsonCheck)
	if strings.Count(r.Excerpt, `"Action":"attr"`) != 2 {
		t.Fatalf("expected attributes on the passing and skipped tests: %s", r.Excerpt)
	}
	_, hint, _ := strings.Cut(r.Excerpt, "[ATO]")
	if !strings.Contains(r.Excerpt, "1 of 4 expected top-level tests passed") ||
		!strings.Contains(r.Excerpt, "Missing: TestCase14, Test[redacted].") ||
		!strings.Contains(r.Excerpt, "Skipped: TestOmitted.") || strings.Contains(r.Excerpt, "SyntheticKey") || strings.Contains(hint, "fixture-only") {
		t.Fatalf("JSON selection: %s", r.Excerpt)
	}

	for _, flag := range []string{"-v", "-json"} {
		t.Run("consistent rounds "+flag, func(t *testing.T) {
			cmd := []string{"go", "test", flag, "-count=2", "-run", "^Test(Case02|Omitted|Case14)$", "."}
			got := check(t, platform.Executor{}, 0, cmd)
			if !strings.Contains(got.Excerpt, "1 of 3 expected top-level tests passed") ||
				!strings.Contains(got.Excerpt, "Missing: TestCase14. Skipped: TestOmitted.") {
				t.Fatalf("consistent repetitions: %s", got.Excerpt)
			}
		})
	}
	t.Run("mixed rounds", func(t *testing.T) {
		cmd := []string{"go", "test", "-v", "-count=2", "-run", "^Test(Mixed|Case14)$", "."}
		got := check(t, platform.Executor{}, 0, cmd)
		if !strings.Contains(got.Excerpt, "--- PASS: TestMixed ") || !strings.Contains(got.Excerpt, "--- SKIP: TestMixed ") ||
			strings.Contains(got.Excerpt, "[ATO]") {
			t.Fatalf("ambiguous repetitions: %s", got.Excerpt)
		}
	})

	// Exercise incomplete captures and ambiguous commands at the process boundary.
	const summary = "ok  \tfixture\t0.02s\n"
	const partial = "=== RUN   TestOne\n--- PASS: TestOne (0.01s)\n"
	const jsonStart = `{"Action":"start","Package":"a"}
{"Action":"run","Package":"a","Test":"TestCase01"}
`
	direct := []string{"go", "test", "-v", "-run", "^(TestOne|TestTwo)$", "."}
	captured := func(out string, truncated bool) ports.Exec {
		return checkExec{run: func(_ context.Context, req ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
			exit := 0
			if req.Argv[0] == "later" {
				out = strings.Repeat("x", 9000)
			}
			return ports.ProcessResult{Code: platform.OK, ExitCode: &exit, Cleanup: ports.ProcessExited, Stdout: []byte(out), Truncated: truncated}, nil
		}}
	}
	for _, tc := range []struct {
		name      string
		argv      []string
		output    string
		truncated bool
	}{
		{"prefix", []string{"go", "test", "-v", "-run", "^Test(One|Two)", "."}, partial + summary, false},
		{"mixed anchors", []string{"go", "test", "-v", "-run", "^TestOne|TestTwo$", "."}, partial + summary, false},
		{"partial anchors", []string{"go", "test", "-v", "-run", "^TestOne$|^TestTwo|TestThree$", "."}, partial + summary, false},
		{"complex", []string{"go", "test", "-v", "-run", "^Test(One|Two.*)$", "."}, partial + summary, false},
		{"subtests", []string{"go", "test", "-v", "-run", "^(TestOne|TestTwo)$/Child", "."}, partial + summary, false},
		{"pattern", []string{"go", "test", "-v", "-run", "^Test(One|Two)$", "./..."}, partial + summary, false},
		{"two packages", append(direct, "./other"), partial + summary, false},
		{"runner default", []string{"sh", "scripts/run_go_tests.sh", "-v", "-run", "^(TestOne|TestTwo)$"}, partial + summary, false},
		{"filter after args", []string{"go", "test", "-v", "-args", "-run", "^(TestOne|TestTwo)$"}, partial + summary, false},
		{"additional filter", append(direct, "-skip=TestTwo"), partial + summary, false},
		{"two summaries", direct, partial + summary + summary, false},
		{"summary only", direct, summary, false},
		{"incomplete", direct, partial, false},
		{"unfinished test", direct, partial + "=== RUN   TestTwo\n" + summary, false},
		{"absent second round", append(direct, "-count=2"), partial + summary, false},
		{"extra result", direct, partial + "--- PASS: TestOne (0.01s)\n" + summary, false},
		{"unexpected test", direct, partial + "--- PASS: TestOneExtra (0.01s)\n" + summary, false},
		{"truncated", direct, partial + summary, true},
		{"quiet", []string{"go", "test", "-run", "^Test(One|Two)$", "."}, partial + summary, false},
		{"shell expansion", []string{"sh", "-ec", `go test -v -run "$pattern" .`}, partial + summary, false},
		{"non Go", []string{"echo", "go", "test", "-v", "-run", "^Test(One|Two)$", "."}, partial + summary, false},
		{"JSON wrong package", jsonCheck, jsonStart + `{"Action":"pass","Package":"a","Test":"TestCase01"}
{"Action":"pass","Package":"b"}`, false},
		{"JSON unfinished", jsonCheck, jsonStart + `{"Action":"pass","Package":"a","Test":"TestCase01"}`, false},
		{"JSON unpaired result", jsonCheck, `{"Action":"start","Package":"a"}
{"Action":"pass","Package":"a","Test":"TestCase01"}
{"Action":"pass","Package":"a"}`, false},
		{"JSON log only", jsonCheck, `{"Action":"start","Package":"a"}
{"Action":"output","Package":"a","Output":"--- PASS: TestCase01 (0.00s)\n"}
{"Action":"pass","Package":"a"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := check(t, captured(tc.output, tc.truncated), 0, tc.argv)
			if strings.Contains(got.Excerpt, "[ATO]") {
				t.Errorf("unsupported inference: %s", got.Excerpt)
			}
		})
	}
	project := []string{"sh", "-ec", `report=$(sh scripts/run_go_tests.sh -race -v -run='^Test(One|Two|Three)$' -- ./fixture)
printf '%s\n' "$report"`}
	stream := partial + strings.Repeat("test log\n", 1100) + "=== RUN   TestTwo\n--- SKIP: TestTwo (0.00s)\n" + summary
	r = check(t, captured(stream, false), 0, project, []string{"later"})
	if !strings.Contains(r.Excerpt, "command 1: 1 of 3") || !strings.Contains(r.Excerpt, "Missing: TestThree. Skipped: TestTwo.") {
		t.Fatalf("wrapped selector hint lost: %s", r.Excerpt)
	}

	alternatives := []string{"go", "test", "-v", "-run=^TestOne$|^TestTwo$"}
	r = check(t, captured(partial+summary, false), 0, alternatives)
	if !strings.Contains(r.Excerpt, "Missing: TestTwo.") {
		t.Fatalf("individually anchored names: %s", r.Excerpt)
	}
}
