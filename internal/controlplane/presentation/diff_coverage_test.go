package presentation

import (
	"encoding/json"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestDiffReviewCoverage(t *testing.T) {
	count := 1
	binary := true
	text := false
	for _, test := range []struct {
		name       string
		view       ports.DiffView
		state      string
		total      int
		reviewable int
		truncated  bool
		gap        string
		summary    string
	}{
		{"empty attempt", ports.DiffView{Attempt: &ports.AttemptDiff{}},
			"complete_empty", 0, 0, false, "", "Snapshot complete: 0 changed files"},
		{"unavailable artifact", ports.DiffView{Attempt: &ports.AttemptDiff{Gap: "artifact_unavailable"}},
			"gap", 0, 0, false, "artifact_unavailable", "Capture gap: artifact_unavailable"},
		{"unverified artifact", ports.DiffView{Attempt: &ports.AttemptDiff{Gap: "artifact_unverified"}, Truncated: true},
			"gap", 0, 0, true, "artifact_unverified", "Capture gap: artifact_unverified"},
		{"complete attempt", ports.DiffView{Attempt: &ports.AttemptDiff{Files: []ports.AttemptDiffFile{{Path: "a.go", Added: &count, Deleted: &count}}}},
			"complete", 1, 1, false, "", "1 changed file: 1 line-reviewable, 0 without reviewable lines"},
		{"attempt with a line gap", ports.DiffView{Attempt: &ports.AttemptDiff{
			Files: []ports.AttemptDiffFile{{Path: "a.log", Added: &count, Deleted: &count, Gap: "file_exceeds_collection_limit"}},
		}}, "partial", 1, 0, false, "", "1 changed file: 0 line-reviewable, 1 without reviewable lines"},
		{"partial attempt", ports.DiffView{Attempt: &ports.AttemptDiff{Files: []ports.AttemptDiffFile{
			{Path: "a.go", Added: &count, Deleted: &count}, {Path: "b.png", Gap: "binary"}, {Path: "c.log", Gap: "file_exceeds_collection_limit"},
		}}, Truncated: true}, "partial", 3, 1, true, "", "3 changed files: 1 line-reviewable, 2 without reviewable lines (truncated)"},
		{"empty standard diff", ports.DiffView{}, "complete_empty", 0, 0, false, "", "Snapshot complete: 0 changed files"},
		{"complete standard diff", ports.DiffView{Files: []ports.DiffFile{{Added: &count, Deleted: &count}}},
			"complete", 1, 1, false, "", "1 changed file: 1 line-reviewable, 0 without reviewable lines"},
		{"binary standard diff", ports.DiffView{Files: []ports.DiffFile{{Added: &count, Deleted: &count, Binary: &binary}}},
			"partial", 1, 0, false, "", "1 changed file: 0 line-reviewable, 1 without reviewable lines"},
		{"path-only attempt", ports.DiffView{Attempt: &ports.AttemptDiff{Files: []ports.AttemptDiffFile{{Path: "a.go"}}}},
			"partial", 1, 0, false, "", "1 changed file: 0 line-reviewable, 1 without reviewable lines"},
		{"path-only standard diff", ports.DiffView{Files: []ports.DiffFile{{Path: "a.go"}}},
			"partial", 1, 0, false, "", "1 changed file: 0 line-reviewable, 1 without reviewable lines"},
		{"truncated standard diff", ports.DiffView{
			Files:   []ports.DiffFile{{Added: &count, Deleted: &count, Binary: &text}},
			Summary: json.RawMessage(`{"added_count":2,"modified_count":1,"truncated":true}`),
		}, "partial", 3, 1, true, "", "3 changed files: 1 line-reviewable, 2 without reviewable lines (truncated)"},
		{"truncated with no rows", ports.DiffView{Truncated: true},
			"partial", 0, 0, true, "", "0 changed files: 0 line-reviewable, 0 without reviewable lines (truncated)"},
	} {
		t.Run(test.name, func(t *testing.T) {
			projector := New()
			projected := projector.Diff(test.view, "task-fixture")
			want := ports.DiffReviewCoverage{
				SnapshotState: test.state, TotalFiles: test.total, ReviewableFiles: test.reviewable,
				UnreviewableFiles: test.total - test.reviewable, Truncated: test.truncated, Gap: test.gap, Summary: test.summary,
			}
			if got := projected["review_coverage"].(*ports.DiffReviewCoverage); *got != want {
				t.Fatalf("coverage = %+v, want %+v", *got, want)
			}
			if test.view.Attempt != nil {
				attempt := projected["attempt_diff"].(*ports.AttemptDiff)
				if attempt.ReviewCoverage == nil || *attempt.ReviewCoverage != want || test.view.Attempt.ReviewCoverage != nil {
					t.Fatalf("coverage changed input or differs on projected attempt: %+v", attempt.ReviewCoverage)
				}
			}
			raw, err := json.Marshal(projected)
			if err != nil {
				t.Fatal(err)
			}
			evidence := projector.Evidence(ports.EvidenceView{Section: ports.EvidenceDiff, Document: raw})
			var got ports.DiffReviewCoverage
			coverage, ok := evidence["review_coverage"].(json.RawMessage)
			if !ok || json.Unmarshal(coverage, &got) != nil || got != want {
				t.Fatalf("evidence coverage = %s, want %+v", coverage, want)
			}
		})
	}
}

func TestDiffReviewCoverageMetadataOnly(t *testing.T) {
	zero := 0
	for _, change := range []struct {
		name   string
		status string
		patch  string
	}{
		{"mode-only change", "M", "old mode 100644\nnew mode 100755\n"},
		{"empty added file", "A", "new file mode 100644\n"},
	} {
		t.Run(change.name, func(t *testing.T) {
			attempt := ports.AttemptDiff{Files: []ports.AttemptDiffFile{{Status: change.status, Added: &zero, Deleted: &zero, Patch: change.patch}}}
			assertCoverage := func(coverage ports.DiffReviewCoverage) {
				t.Helper()
				if coverage.SnapshotState != "partial" || coverage.TotalFiles != 1 || coverage.ReviewableFiles != 0 || coverage.UnreviewableFiles != 1 {
					t.Errorf("unexpected metadata-only coverage: %+v", coverage)
				}
			}
			assertCoverage(attempt.Coverage(false))
			attempt.Files[0].Patch = ""
			for _, view := range []ports.DiffView{
				{Attempt: &attempt},
				{Files: []ports.DiffFile{{Status: change.status, Added: &zero, Deleted: &zero}}},
			} {
				assertCoverage(*New().Diff(view, "task-fixture")["review_coverage"].(*ports.DiffReviewCoverage))
			}
		})
	}
}
