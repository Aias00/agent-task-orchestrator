package contract

import (
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestReviewPathConvergence(t *testing.T) {
	const items = "item revoked before prepare | node.go#PrepareChild | no child workspace\nitem revoked before prepare | runtime.go#ApplyStandalone | no standalone workspace or record\noriginal authorized\nvariant revoked"
	const first = "criterion entry\nrule current grant\noriginal case pass | authorized | run | started\nvariant case fail | revoked before prepare | node.go#PrepareChild | tree created || case fail | revoked before prepare | runtime.go#ApplyStandalone | row created"
	const both = "1 pass | revoked before prepare | node.go#PrepareChild | no new tree || 2 fail | revoked before prepare | runtime.go#ApplyStandalone | recorded before check"
	const cases = "\noriginal authorized | ran\nvariant revoked | observed both paths"
	f := ports.Finding{ID: "F02", Severity: "blocker", File: "node.go", Category: "correctness", Title: "check execution grants", Evidence: "prepared after withdrawal", RequiredFix: items}
	check := func(t *testing.T, prior, next []ports.Finding, row string, want bool) {
		t.Helper()
		v := &ports.ReviewVerdict{Verdict: "request_changes", Findings: next, CheckedItems: []string{row}}
		if len(next) == 0 {
			v.Verdict = "approve"
		}
		err := ValidateReviewScope(v, []ports.Criterion{{ID: "entry"}}, prior, nil)
		if (err == nil) != want {
			t.Errorf("want valid=%t, got %v for %q", want, err, row)
		}
	}
	old := []ports.Finding{f}
	check(t, nil, old, first, true)
	v := &ports.ReviewVerdict{Verdict: "request_changes", Findings: old, CheckedItems: []string{first}}
	criteria := []ports.Criterion{{ID: "entry"}}
	if err := ValidateReviewScopeWithFiles(v, criteria, nil, nil, func(name string) bool { return name == "node.go" }); err == nil {
		t.Error("accepted nonexistent runtime.go")
	}
	for _, bad := range []string{
		"item revoke before any protected execution\noriginal authorized\nvariant revoked",
		strings.Split(items, "\n")[0] + "\noriginal authorized\nvariant revoked",
		strings.Replace(items, "runtime.go#ApplyStandalone", "node.go#PrepareChild", 1),
		strings.Replace(items, "runtime.go#ApplyStandalone", "../runtime.go#ApplyStandalone", 1),
	} {
		b := f
		b.RequiredFix = bad
		check(t, nil, []ports.Finding{b}, first, false)
	}
	remaining := f
	remaining.Evidence = "remaining 2\nstandalone still prepares"
	prev := []ports.Finding{remaining}
	check(t, old, prev, "recheck F02 unresolved\nrule "+both+cases, true)
	for _, rule := range []string{strings.Replace(both, "revoked before prepare", "after launch", 1), "withdraw all", strings.Split(both, " || ")[0], strings.Replace(both, "2 fail", "1 fail", 1), strings.Replace(both, "ApplyStandalone", "Launch", 1), strings.Replace(both, "2 fail", "2 pass", 1)} {
		check(t, old, prev, "recheck F02 unresolved\nrule "+rule+cases, false)
	}
	check(t, old, nil, "recheck F02 resolved\nrule "+both+cases, false)
	check(t, prev, nil, "recheck F02 resolved\nrule "+strings.Replace(both, "2 fail", "2 pass", 1)+cases, true)
	reopened := f
	reopened.Evidence = "remaining 1\nmoved failure"
	swapped := strings.NewReplacer("1 pass", "1 fail", "2 fail", "2 pass").Replace(both)
	check(t, prev, []ports.Finding{reopened}, "recheck F02 unresolved\nrule "+swapped+cases, false)
	check(t, prev, []ports.Finding{reopened}, "recheck F02 unresolved\nrule "+both+cases, false)

	// One missing trace must not hide the other path's confirmed failure.
	v = &ports.ReviewVerdict{Verdict: "blocked", Findings: prev, Assessments: &ports.ReviewAssessments{MissingEvidence: []string{"child trace unavailable"}},
		CheckedItems: []string{"recheck F02 unverified\nrule " + strings.NewReplacer("1 pass", "1 gap", "no new tree", "trace unavailable").Replace(both) + cases}}
	if err := ValidateReviewScope(v, criteria, old, nil); err != nil {
		t.Error(err)
	}
	v.Findings = nil
	if err := ValidateReviewScope(v, criteria, old, nil); err == nil {
		t.Error("gap hid confirmed failure")
	}
	// A new regression must have a separate, substantiated blocker.
	exception := f
	exception.ID, exception.Category = "F03", "security"
	exception.Evidence = "exception authorization entry\ncause new fallback bypassed check\nreproduction revoke then prepare child\nimpact created unauthorized workspace"
	exception.RequiredFix = strings.Split(items, "\n")[0] + "\noriginal normal\nvariant fallback"
	report := "recheck F02 resolved\nrule " + strings.NewReplacer("no new tree", "exception F03 | fallback created a tree", "recorded before check", "no row").Replace(swapped) + cases
	check(t, prev, nil, report, false)
	check(t, prev, []ports.Finding{exception}, report, true)
	exception.RequiredFix = strings.Replace(exception.RequiredFix, "PrepareChild", "Launch", 1)
	check(t, prev, []ports.Finding{exception}, report, false)
}

func TestRepairPathEvidence(t *testing.T) {
	items := []ports.RepairItem{{ID: "F:1", Requirement: "revoked | first.go#prepare | no tree"}, {ID: "F:2", Requirement: "revoked | second.go#prepare | no record"}}
	checks := []ports.WorkerRepairCheck{
		{ItemID: "F:1", Verified: true, Path: "first.go", Lines: "L1", Observation: "prepare | no tree"},
		{ItemID: "F:2", Verified: true, Path: "tests.go", Lines: "L9", Observation: "second.go#prepare | no record"},
	}
	ok := func(c ports.WorkerRepairCheck) bool { return true }
	if _, problem := RepairCoverage(items, checks, ok); problem != "" {
		t.Fatal(problem)
	}
	for _, bad := range []string{"no record", "prepare | no record", "first.go#prepare | no record", "second.go#prepare | "} {
		checks[1].Observation = bad
		if _, problem := RepairCoverage(items, checks, ok); !strings.Contains(problem, "F:2") {
			t.Errorf("accepted unrelated evidence %q", bad)
		}
	}
	checks[0].Path = "tests.go"
	checks[0].Lines = "L9"
	checks[0].Observation = "first.go#prepare | tested"
	checks[1].Observation = "second.go#prepare | tested"
	if _, problem := RepairCoverage(items, checks, ok); !strings.Contains(problem, "F:2") {
		t.Fatal("reused one claim for sibling paths")
	}
}
