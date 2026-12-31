package contract

import (
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestReviewScope(t *testing.T) {
	const cases = "\noriginal denial | clear\nvariant open form | hidden"
	const first = "criterion access\nrule clear controls\noriginal case pass | ok | details | shown\nvariant case fail | denied | board.go#hide | visible"
	const fixed = "recheck R1 resolved\nrule 1 pass | denied | board.go#hide | cleared" + cases
	const pending = "recheck R1 variant\nrule 1 fail | denied | board.go#hide | visible" + cases
	criteria := []ports.Criterion{{ID: "access"}}
	f := ports.Finding{ID: "R1", File: "board.go", Category: "correctness", Severity: "blocker", Title: "old data", RequiredFix: "item denied | board.go#hide | clear controls\noriginal denial\nvariant open form"}
	old := []ports.Finding{f}
	check := func(t *testing.T, decision string, findings []ports.Finding, items []string, previous []ports.Finding, want bool) {
		t.Helper()
		v := &ports.ReviewVerdict{Verdict: decision, Findings: findings, CheckedItems: items}
		err := ValidateReviewScope(v, criteria, previous, []string{"board.go"})
		if (err == nil) != want {
			t.Fatalf("decision %s, findings %+v, checks %q: %v", decision, findings, items, err)
		}
	}
	check(t, "request_changes", old, []string{first}, nil, true)
	check(t, "approve", nil, nil, nil, false)
	check(t, "approve", nil, []string{first, first}, nil, false)
	check(t, "approve", nil, []string{strings.Replace(first, "case fail", "case pass", 1)}, nil, true)
	check(t, "approve", nil, []string{fixed}, old, true)
	remaining := f
	remaining.Evidence = "remaining 1\nvisible"
	check(t, "request_changes", []ports.Finding{remaining}, []string{pending}, old, true)
	check(t, "request_changes", old, []string{fixed}, old, false)
	check(t, "approve", nil, []string{pending}, old, false)
	for _, items := range [][]string{nil, {fixed, fixed}, {first}, {fixed, first}, {strings.Replace(fixed, "R1", "R2", 1)}, {strings.Replace(fixed, "open form", "another tab", 1)}, {strings.Replace(fixed, "resolved", "unverified", 1)}} {
		check(t, "approve", nil, items, old, false)
	}
	check(t, "blocked", nil, []string{fixed}, old, false)
	gap := strings.Replace(fixed, "resolved", "unverified", 1)
	check(t, "blocked", nil, []string{gap}, old, false)
	if err := ValidateReviewScope(&ports.ReviewVerdict{Verdict: "blocked", CheckedItems: []string{gap}, Assessments: &ports.ReviewAssessments{MissingEvidence: []string{"access: browser unavailable"}}}, criteria, old, nil); err != nil {
		t.Fatal(err)
	}
	renamed := remaining
	renamed.Title = "another issue"
	check(t, "request_changes", []ports.Finding{renamed}, []string{pending}, old, false)
	legacy := f
	legacy.RequiredFix = "clear controls"
	check(t, "approve", nil, []string{strings.Replace(fixed, "denied | board.go#hide", "legacy", 1)}, []ports.Finding{legacy}, true)
	check(t, "request_changes", []ports.Finding{legacy}, []string{first}, nil, false)
	check(t, "request_changes", []ports.Finding{legacy}, []string{pending}, []ports.Finding{legacy}, false)
	extra := f
	extra.ID = "R2"
	extra.Severity = "major"
	check(t, "approve", []ports.Finding{extra}, []string{fixed}, old, true)
	extra.Severity = "blocker"
	check(t, "request_changes", []ports.Finding{extra}, []string{fixed}, old, false)
	for _, tc := range []struct {
		kind, category, file, criterion string
		ok                              bool
	}{
		{"regression", "correctness", "board.go", "access", true},
		{"regression", "correctness", "untouched.go", "access", false},
		{"omission", "correctness", "board.go", "access", false},
		{"authorization", "security", "untouched.go", "access", true},
		{"security", "security", "untouched.go", "unknown", false},
		{"security", "docs", "untouched.go", "access", false},
		{"data_integrity", "correctness", "untouched.go", "access", true},
	} {
		extra.Category, extra.File = tc.category, tc.file
		extra.Evidence = "exception " + tc.kind + " " + tc.criterion + "\ncause incorrect scope\nreproduction read after denial\nimpact private details returned"
		check(t, "request_changes", []ports.Finding{extra}, []string{fixed}, old, tc.ok)
		extra.Evidence = strings.Split(extra.Evidence, "\nimpact")[0]
		check(t, "request_changes", []ports.Finding{extra}, []string{fixed}, old, false)
	}
}
