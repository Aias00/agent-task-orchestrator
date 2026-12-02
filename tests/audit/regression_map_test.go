package audit_test

import (
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/regressionaudit"
)

const (
	fixtureModule  = "fixture.invalid/ato"
	fixturePackage = fixtureModule + "/internal/fixture"
	fixtureTime    = "2026-01-01T00:00:00Z"
)

func TestFrozenRegressionBaseline(t *testing.T) {
	var rows []regressionaudit.Row
	var decisions []regressionaudit.Decision
	if err := json.Unmarshal(readAuditFile(t, "../../testdata/compat/python-go-regressions.json"), &rows); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(readAuditFile(t, "../../testdata/compat/python-go-decisions.json"), &decisions); err != nil {
		t.Fatal(err)
	}
	if err := regressionaudit.Validate(rows, decisions); err != nil {
		t.Fatal(err)
	}
	replacement := slices.Clone(rows)
	replacement[0].ID = "test_new_behavior.NewBehaviorTests.test_case"
	slices.SortFunc(replacement, func(a, b regressionaudit.Row) int { return strings.Compare(a.ID, b.ID) })
	for _, invalid := range [][]regressionaudit.Row{rows[1:], replacement} {
		if err := regressionaudit.Validate(invalid, decisions); err == nil || !strings.Contains(err.Error(), "differ from the frozen baseline") {
			t.Fatalf("baseline mismatch: %v", err)
		}
	}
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
	got, err := regressionaudit.PassedTests(strings.NewReader(strings.Join(events, "\n")), fixtureModule)
	if err != nil || !reflect.DeepEqual(got, regressionaudit.TestSet{"internal/fixture::TestCases/passed": true}) {
		t.Fatalf("%v: %v", got, err)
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
			got, err := regressionaudit.PassedTests(strings.NewReader(strings.Join(tc.events, "\n")), fixtureModule)
			if err == nil || !strings.Contains(err.Error(), tc.error) || len(got) != 0 {
				t.Fatalf("got %v, %v; want %s", got, err, tc.error)
			}
		})
	}
}

func TestPlatformAndLayerEvidence(t *testing.T) {
	rows := []regressionaudit.Row{
		{ID: "shared", Status: "added-go", Targets: []string{"first", "second"}},
		{ID: "darwin", Status: "added-go", Targets: []string{"socket"}, Platforms: []string{"darwin"}},
		{ID: "db", Status: "added-go", Targets: []string{"sql"}, Layer: "postgres"}}
	runs := regressionaudit.Runs{"darwin/native": {"first": true, "sql": true}, "linux/native": {"second": true, "socket": true, "sql": true}}
	var summary bytes.Buffer
	problems := regressionaudit.Report(&summary, rows, 0, runs)
	wantErrors := []string{
		"darwin native shared: missing passing events for second",
		"darwin native darwin: missing passing events for socket",
		"linux native shared: missing passing events for first",
	}
	if !slices.Equal(problems, wantErrors) {
		t.Errorf("report errors = %q, want %q", problems, wantErrors)
	}
	for _, want := range []string{
		"darwin postgres: run pending, verified=0, pending=1",
		"linux postgres: run pending, verified=0, pending=1",
		"Go evidence on at least one applicable platform: verified=0, pending=3",
	} {
		if !strings.Contains(summary.String(), want) {
			t.Errorf("report summary missing %q:\n%s", want, summary.String())
		}
	}
}

func TestEvidenceFileReuse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "go.jsonl")
	events := []string{event("start", ""), event("run", "TestCases"), event("pass", "TestCases"), event("pass", "")}
	if err := os.WriteFile(path, []byte(strings.Join(events, "\n")), 0600); err != nil {
		t.Fatal(err)
	}
	runs, problems := regressionaudit.ReadResults([]string{"darwin=" + path, "linux=" + path}, nil, true, fixtureModule)
	want := regressionaudit.Runs{"darwin/native": {"internal/fixture::TestCases": true}, "linux/native": nil}
	if !reflect.DeepEqual(runs, want) {
		t.Fatalf("got %v; want %v", runs, want)
	}
	if len(problems) != 1 || !strings.Contains(problems[0], "same event file") {
		t.Errorf("read_results errors = %q, want one error for the same event file", problems)
	}
}

func readAuditFile(t *testing.T, path string) json.RawMessage {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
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
