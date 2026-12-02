package audit_test

import (
	"bytes"
	"cmp"
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const (
	fixtureModule  = "fixture.invalid/ato"
	fixturePackage = fixtureModule + "/internal/fixture"
	fixtureTime    = "2026-01-01T00:00:00Z"
)

// The bridge calls the production functions and serializes their return values.
const checkerBridge = `
import contextlib
import io
import json
import runpy
import sys
from types import SimpleNamespace

checker = runpy.run_path(sys.argv[1])
operation = sys.argv[2]
args = json.load(sys.stdin)
if operation == "passed_tests":
    try:
        result = {"passed": sorted(checker[operation](*args))}
    except ValueError as error:
        result = {"error": str(error)}
elif operation == "report":
    rows, evidence = args
    runs = {(platform, layer): set(tests) for platform, layer, tests in evidence}
    output = io.StringIO()
    with contextlib.redirect_stdout(output):
        errors = checker[operation](rows, [], runs)
    result = {"errors": errors, "summary": output.getvalue()}
elif operation == "read_results":
    spec, module = args
    runs, errors = checker[operation](SimpleNamespace(**spec), module)
    result = {
        "runs": {f"{platform}/{layer}": sorted(tests) if tests is not None else None
                 for (platform, layer), tests in runs.items()},
        "errors": errors,
    }
else:
    result = checker[operation](*args)
print(json.dumps(result))
`

func TestFrozenRegressionBaseline(t *testing.T) {
	data := readAuditFile(t, "../../testdata/compat/python-go-regressions.json")
	var rows []map[string]any
	if err := json.Unmarshal(data, &rows); err != nil {
		t.Fatal(err)
	}
	decisions := readAuditFile(t, "../../testdata/compat/python-go-decisions.json")
	var errors []string
	callChecker(t, "validate", &errors, rows, decisions)
	if len(errors) != 0 {
		t.Fatalf("original baseline rejected: %v", errors)
	}

	t.Run("deleted ID", func(t *testing.T) {
		assertFrozenBaselineError(t, rows[1:], decisions)
	})
	t.Run("replaced ID with the same row count", func(t *testing.T) {
		replacement := slices.Clone(rows)
		replacement[0] = maps.Clone(rows[0])
		replacement[0]["python_id"] = "test_new_behavior.NewBehaviorTests.test_case"
		slices.SortFunc(replacement, func(a, b map[string]any) int {
			return cmp.Compare(a["python_id"].(string), b["python_id"].(string))
		})
		assertFrozenBaselineError(t, replacement, decisions)
	})
}

func TestCompletedGoEvents(t *testing.T) {
	events := []string{
		event("start", ""),
		event("run", "TestCases"),
		event("run", "TestCases/passed"),
		event("pause", "TestCases/passed"),
		event("cont", "TestCases/passed"),
		event("pass", "TestCases/passed"),
		event("run", "TestCases/skipped"),
		event("skip", "TestCases/skipped"),
		event("pass", "TestCases"),
		event("pass", ""),
	}
	var result goEventsResult
	callChecker(t, "passed_tests", &result, events, fixtureModule)
	want := []string{"internal/fixture::TestCases/passed"}
	if result.Error != "" || !slices.Equal(result.Passed, want) {
		t.Fatalf("passed_tests = %+v, want passing tests %v", result, want)
	}
}

func TestInvalidGoEvents(t *testing.T) {
	start := event("start", "")
	run := event("run", "TestCases")
	pass := event("pass", "TestCases")
	lateRun := event("run", "TestCases/late")
	latePass := event("pass", "TestCases/late")
	packagePass := event("pass", "")
	for _, tc := range []struct {
		name   string
		events []string
		error  string
	}{
		{"pass without run", []string{start, pass, packagePass}, "unexpected 'pass' event"},
		{"subtest starts after parent pass", []string{start, run, pass, lateRun, latePass, packagePass}, "ran outside its parent test"},
		{"subtest finishes after parent pass", []string{start, run, lateRun, pass, latePass, packagePass}, "finished outside its parent test"},
		{"package failure", []string{start, run, pass, event("fail", "")}, "fail for " + fixturePackage},
		{"build failure", []string{start, run, pass, `{"Action":"build-fail","ImportPath":"` + fixturePackage + `"}`}, "build-fail for " + fixturePackage},
		{"another package is unfinished", []string{start, run, pass, event("start", "", map[string]string{"Package": fixtureModule + "/unfinished"}), packagePass}, "incomplete Go package results"},
		{"cached package", []string{start, run, pass, event("output", "", map[string]string{"Output": "ok  \t" + fixturePackage + "\t(cached)\n"}), packagePass}, "cached Go result"},
		{"truncated package", []string{start, run, pass}, "incomplete Go test result"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var result goEventsResult
			callChecker(t, "passed_tests", &result, tc.events, fixtureModule)
			if !strings.Contains(result.Error, tc.error) || len(result.Passed) != 0 {
				t.Fatalf("passed_tests = %+v, want ValueError containing %q", result, tc.error)
			}
		})
	}
}

func TestPlatformAndLayerEvidence(t *testing.T) {
	rows := []map[string]any{
		{"python_id": "shared", "status": "added-go", "targets": []string{"first", "second"}},
		{"python_id": "darwin", "status": "added-go", "targets": []string{"socket"}, "platforms": []string{"darwin"}},
		{"python_id": "db", "status": "added-go", "targets": []string{"sql"}, "layer": "postgres"},
	}
	evidence := [][]any{
		{"darwin", "native", []string{"first", "sql"}},
		{"linux", "native", []string{"second", "socket", "sql"}},
	}
	var result struct {
		Errors  []string
		Summary string
	}
	callChecker(t, "report", &result, rows, evidence)
	wantErrors := []string{
		"darwin native shared: missing passing events for second",
		"darwin native darwin: missing passing events for socket",
		"linux native shared: missing passing events for first",
	}
	if !slices.Equal(result.Errors, wantErrors) {
		t.Errorf("report errors = %q, want %q", result.Errors, wantErrors)
	}
	for _, want := range []string{
		"darwin postgres: run pending, verified=0, pending=1",
		"linux postgres: run pending, verified=0, pending=1",
		"Go evidence on at least one applicable platform: verified=0, pending=3",
	} {
		if !strings.Contains(result.Summary, want) {
			t.Errorf("report summary missing %q:\n%s", want, result.Summary)
		}
	}
}

func TestEvidenceFileReuse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "go.jsonl")
	events := []string{event("start", ""), event("run", "TestCases"), event("pass", "TestCases"), event("pass", "")}
	if err := os.WriteFile(path, []byte(strings.Join(events, "\n")), 0600); err != nil {
		t.Fatal(err)
	}
	args := map[string]any{
		"go_results":             []string{"darwin=" + path, "linux=" + path},
		"postgres_results":       []string{},
		"require_both_platforms": true,
	}
	var result struct {
		Runs   map[string][]string
		Errors []string
	}
	callChecker(t, "read_results", &result, args, fixtureModule)
	wantRuns := map[string][]string{"darwin/native": {"internal/fixture::TestCases"}, "linux/native": nil}
	if !reflect.DeepEqual(result.Runs, wantRuns) {
		t.Errorf("read_results runs = %#v, want %#v", result.Runs, wantRuns)
	}
	if len(result.Errors) != 1 || !strings.Contains(result.Errors[0], "same event file") {
		t.Errorf("read_results errors = %q, want one error for the same event file", result.Errors)
	}
}

type goEventsResult struct {
	Passed []string
	Error  string
}

func readAuditFile(t *testing.T, path string) json.RawMessage {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func assertFrozenBaselineError(t *testing.T, rows []map[string]any, decisions json.RawMessage) {
	t.Helper()
	var errors []string
	callChecker(t, "validate", &errors, rows, decisions)
	if !slices.ContainsFunc(errors, func(message string) bool {
		return strings.Contains(message, "differ from the frozen baseline")
	}) {
		t.Fatalf("validate errors = %q, want a frozen baseline mismatch", errors)
	}
}

func event(action, test string, fields ...map[string]string) string {
	values := map[string]string{"Time": fixtureTime, "Action": action, "Package": fixturePackage}
	if test != "" {
		values["Test"] = test
	}
	for _, extra := range fields {
		maps.Copy(values, extra)
	}
	line, _ := json.Marshal(values)
	return string(line)
}

func callChecker(t *testing.T, operation string, result any, args ...any) {
	t.Helper()
	checker, err := filepath.Abs("../../scripts/check_regression_map.py")
	if err != nil {
		t.Fatal(err)
	}
	input, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	env := []string{"HOME=" + root, "ATO_HOME=" + filepath.Join(root, "ato"),
		"CODEX_HOME=" + filepath.Join(root, "codex"), "TMPDIR=" + root}
	for _, name := range []string{"python3.12", "python3", "python3.13", "python3.14"} {
		python, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		version := exec.CommandContext(t.Context(), python, "-IBS", "-c", "import sys; raise SystemExit(sys.version_info < (3, 12))")
		version.Env = env
		if err := version.Run(); err != nil {
			continue
		}
		cmd := exec.CommandContext(t.Context(), python, "-IBS", "-c", checkerBridge, checker, operation)
		cmd.Dir = root
		cmd.Env = env
		cmd.Stdin = bytes.NewReader(input)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("checker %s: %v\n%s", operation, err, out)
		}
		if err := json.Unmarshal(out, result); err != nil {
			t.Fatalf("checker %s returned invalid JSON: %v\n%s", operation, err, out)
		}
		return
	}
	t.Fatal("Python 3.12 or newer is required for the regression audit tests")
}
