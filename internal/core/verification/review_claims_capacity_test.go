package verification

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// Compare the sizing document with real, accepted evidence. A singleton
// may point into another file if its observation names the entire target.
func TestMinimumReviewClaimPaths(t *testing.T) {
	for _, tc := range []struct {
		name       string
		files      []string
		shared     string
		structured bool
	}{
		{"mixed", []string{"long.go", "app.go", "app.go"}, "app.go", false},
		{"singletons", []string{"a", "b", "other.go"}, "a", false},
		{"structured", []string{"app.go", "app.go", "other.go"}, "x", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var lines []string
			for i, path := range tc.files {
				lines = append(lines, fmt.Sprintf("item condition %d | %s#check%d | verified", i, path, i))
			}
			blockers := []ports.Finding{{ID: "R1", Severity: "blocker", RequiredFix: strings.Join(lines, "\n") + "\noriginal empty\nvariant absent"}}
			items := contract.RepairItems(blockers)
			pkg := ports.ReviewPackage{Previous: blockers, RepairItems: items, Structured: tc.structured}
			assignments := contract.RepairAssignments(items)
			for i, item := range items {
				c := ports.WorkerRepairCheck{ItemID: item.ID, Verified: true, Path: tc.shared, Lines: fmt.Sprintf("L%d", i+1), Observation: "x"}
				if i < len(tc.files) {
					target, _ := assignments[i]["target"].(*ports.RepairTarget)
					if target == nil || target.File != tc.files[i] {
						t.Fatal("invalid fixture target")
					}
					if tc.structured {
						c.Target = target
					} else {
						c.Observation = target.Operation + " | x"
						if c.Path != target.File {
							c.Observation = target.File + "#" + c.Observation
						}
					}
				}
				pkg.WorkerChecks = append(pkg.WorkerChecks, c)
			}
			if _, msg := contract.RepairCoverage(items, pkg.WorkerChecks, func(ports.WorkerRepairCheck) bool { return true }); msg != "" {
				t.Fatal(msg)
			}
			actual, ok := compactReviewClaims(pkg, blockers)
			if !ok {
				t.Fatal("expected reversible compact claims")
			}
			minimum := minimumReviewClaims(pkg, tc.structured)
			if got, want := len(wireJSON(minimum.compact)), len(wireJSON(actual)); got != want {
				t.Fatalf("compact minimum %d, accepted %d", got, want)
			}
			if !tc.structured {
				for i, path := range tc.files {
					if minimum.full[i]["path"] != path {
						t.Fatalf("full row %d excludes %q", i, path)
					}
				}
			}
		})
	}
}

// Eleven distinct targets cross the first index-width boundary. A short
// target can be cheaper to spell twice than to allocate a two-digit slot.
func TestMinimumLegacyIndexWidth(t *testing.T) {
	for _, last := range []string{"a11", "x"} {
		t.Run(last, func(t *testing.T) {
			var lines []string
			var checks []ports.WorkerRepairCheck
			for i := 1; i <= 11; i++ {
				file := fmt.Sprintf("a%02d", i)
				if i == 11 {
					file = last
				}
				for j := range 2 {
					op := fmt.Sprintf("op%d", j)
					lines = append(lines, fmt.Sprintf("item condition | %s#%s | ok", file, op))
					c := ports.WorkerRepairCheck{Verified: true, Path: file, Lines: fmt.Sprintf("L%d", j+1), Observation: op + " | x"}
					if file == "x" {
						c.Path, c.Observation = "a01", "x#"+op+" | y"
					}
					checks = append(checks, c)
				}
			}
			for range 2 {
				checks = append(checks, ports.WorkerRepairCheck{Verified: true, Path: "a01", Lines: "L1", Observation: "x"})
			}
			blockers := []ports.Finding{{ID: "R1", Severity: "blocker", RequiredFix: strings.Join(lines, "\n") + "\noriginal empty\nvariant absent"}}
			items := contract.RepairItems(blockers)
			for i := range checks {
				checks[i].ItemID = items[i].ID
			}
			if _, msg := contract.RepairCoverage(items, checks, func(ports.WorkerRepairCheck) bool { return true }); msg != "" {
				t.Fatal(msg)
			}
			pkg := ports.ReviewPackage{Previous: blockers, RepairItems: items, WorkerChecks: checks}
			actual, ok := compactReviewClaims(pkg, blockers)
			if !ok {
				t.Fatal("expected compact encoding")
			}
			if got, want := len(wireJSON(minimumReviewClaims(pkg, false).compact)), len(wireJSON(actual)); got != want {
				t.Fatalf("minimum %d, accepted %d", got, want)
			}
		})
	}
}
