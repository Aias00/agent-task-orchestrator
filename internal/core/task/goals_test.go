package task

import (
	"slices"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestBuildGoalAlignmentDistinguishesOriginalGapsFromUnmappedReviewItems(t *testing.T) {
	criteria := []ports.TaskGoalCriterion{
		{
			ID:          "csv_header",
			Kind:        ports.CommandCriterion,
			Description: "Keep CSV header on empty export",
			State:       "failed",
			Evidence: []ports.TaskGoalEvidence{
				{Task: "task-export", Criterion: "export_csv", State: "passed", Contribution: true},
				{Task: "task-final", Criterion: "csv_header", State: "failed", Receipt: "check-99"},
			},
		},
		{
			ID:          "integration_pass",
			Kind:        ports.CommandCriterion,
			Description: "Integration suite passes",
			State:       "final_pending",
			Evidence: []ports.TaskGoalEvidence{
				{Task: "task-export", Criterion: "export_csv", State: "passed", Contribution: true},
			},
		},
		{
			ID:          "docs_updated",
			Kind:        ports.ManualCriterion,
			Description: "Docs updated",
			State:       "covered",
			Evidence: []ports.TaskGoalEvidence{
				{Task: "task-docs", Criterion: "docs_updated", State: "passed"},
			},
		},
	}
	candidates := map[string][]string{
		"csv_header":       {"export", "export"},
		"integration_pass": {"export", "integration"},
	}
	unmapped := []ports.TaskGoalUnmappedItem{
		{
			Source:      "review_finding",
			TaskID:      "task-final",
			ID:          "finding-1",
			ReviewID:    "rev-1",
			Description: "Unify CSV column casing",
		},
	}

	alignment := BuildGoalAlignment(criteria, candidates, unmapped)
	if len(alignment.OriginalGaps) != 2 {
		t.Fatalf("original_gaps = %+v, want 2 unmet criteria", alignment.OriginalGaps)
	}
	g0 := alignment.OriginalGaps[0]
	if g0.CriterionID != "csv_header" || g0.Guidance != "targeted_rework" || g0.LatestReceiptID != "check-99" || !slices.Equal(g0.CandidateChildren, []string{"export"}) {
		t.Fatalf("gap[0] = %+v", g0)
	}
	g1 := alignment.OriginalGaps[1]
	if g1.CriterionID != "integration_pass" || g1.Guidance != "await_final_acceptance" {
		t.Fatalf("gap[1] = %+v", g1)
	}
	if len(alignment.UnmappedItems) != 1 || alignment.UnmappedItems[0].Guidance != "operator_scope_check" || alignment.UnmappedItems[0].ID != "finding-1" {
		t.Fatalf("unmapped_items = %+v", alignment.UnmappedItems)
	}
}
