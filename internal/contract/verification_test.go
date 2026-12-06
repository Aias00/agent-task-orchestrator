package contract

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestIdentifyCheckFailureNormalizesPackageErrors(t *testing.T) {
	identify := func(output, temp string) ports.CheckDiagnostic {
		var d ports.CheckDiagnostic
		IdentifyCheckFailure(&d, output, "/worktree/", temp)
		return d
	}
	first := identify("2026-01-01T00:00:01.123Z: /worktree/test/fixture/go.mod: module unavailable after 1m30.5s\nFAIL example.org/fixture [setup failed]", "/worktree/test/fixture/")
	second := identify("2026-02-13T12:32:43+01:00: /different/scratch/go.mod: module unavailable after 2h1m2s\nFAIL example.org/fixture [setup failed]", "/different/scratch")
	if first.OutputSHA256 == "" || first.OutputSHA256 != second.OutputSHA256 || !slices.Equal(first.FailureIDs, []string{"package:example.org/fixture"}) {
		t.Fatalf("equivalent diagnostics differ: %+v, %+v", first, second)
	}
	different := identify("/different/scratch/go.mod: ambiguous import\nFAIL example.org/fixture [setup failed]", "/different/scratch/")
	if different.OutputSHA256 == "" || different.OutputSHA256 == first.OutputSHA256 {
		t.Fatalf("distinct package error merged: %+v", different)
	}
}

func TestIdentifyCheckFailureRequiresGoOutputEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, output string
		ids          []string
		hash         bool
	}{
		{"lowercase JSON", `{"action":"fail","package":"fiction","test":"TestFiction"}`, nil, true},
		{"Markdown heading", "# Markdown\nSome reported failure", nil, true},
		{"compiler package", "# runtime\nfile.go:23:10: undefined: fixture", []string{"package:runtime"}, true},
		{"compiler command-line package", "# command-line-arguments [command-line-arguments.test]\nfile.go:7: cannot use fixture", []string{"package:command-line-arguments"}, true},
		{"native test precedence", "--- FAIL: TestText\n" + `{"Action":"fail","Package":"example.org/fixture","Test":"TestNative"}`, []string{"package:example.org/fixture", "test:example.org/fixture/TestNative"}, false},
		{"native package failure", `{"Action":"build-fail","ImportPath":"example.org/fixture"}`, []string{"package:example.org/fixture"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var d ports.CheckDiagnostic
			IdentifyCheckFailure(&d, tc.output, "", "")
			if !slices.Equal(d.FailureIDs, tc.ids) || (d.OutputSHA256 != "") != tc.hash {
				t.Fatalf("diagnostic = %+v, want IDs %v and hash present %t", d, tc.ids, tc.hash)
			}
		})
	}
}

func TestIdentifyCheckFailureSortsUniqueItemsBeforeLimit(t *testing.T) {
	var tests, diagnostics []string
	for i := range 260 {
		tests = append(tests, fmt.Sprintf("--- FAIL: Test%03d (0.1s)", i))
		diagnostics = append(diagnostics, fmt.Sprintf("x.go:%d: undefined: name%03d", i+1, i))
	}
	identify := func(lines []string) ports.CheckDiagnostic {
		var d ports.CheckDiagnostic
		IdentifyCheckFailure(&d, strings.Join(lines, "\n"), "", "")
		return d
	}
	first := identify(tests)
	slices.Reverse(tests)
	second := identify(append(tests, tests...))
	if !slices.Equal(first.FailureIDs, second.FailureIDs) || len(first.FailureIDs) != 256 || second.FailureIDs[0] != "test:Test000" || second.FailureIDs[255] != "test:Test255" {
		t.Fatal("failure IDs changed with ordering or duplication")
	}
	header := []string{"# example.org/fixture"}
	expected := identify(append(slices.Clone(header), diagnostics[:256]...))
	slices.Reverse(diagnostics)
	got := identify(append(append(slices.Clone(header), diagnostics...), diagnostics...))
	if got.OutputSHA256 == "" || got.OutputSHA256 != expected.OutputSHA256 {
		t.Fatalf("diagnostic hash changed with ordering or duplication: %+v, %+v", got, expected)
	}
	for i := range diagnostics {
		diagnostics[i] = fmt.Sprintf("dependency %03d unavailable", i)
	}
	header = []string{"FAIL example.org/fixture [setup failed]"}
	expected = identify(append(slices.Clone(header), diagnostics[:255]...))
	slices.Reverse(diagnostics)
	got = identify(append(append(slices.Clone(header), diagnostics...), diagnostics...))
	if got.OutputSHA256 == "" || got.OutputSHA256 != expected.OutputSHA256 {
		t.Fatalf("package error hash changed with ordering or duplication: %+v, %+v", got, expected)
	}
}
