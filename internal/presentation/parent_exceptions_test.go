package presentation

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestBuildUnifiedParentReportFiltersVisibilityAndPreservesOccurrences(t *testing.T) {
	parentID := ports.TaskID("task-00000000000000000000000000000000")
	gen := ports.Generation(2)
	items := []ports.ParentDecisionItem{
		{
			TaskID: "task-1", ChildKey: "child-a", CauseCode: "NODE_UNAVAILABLE", Category: "node",
			Kind: "manual_acceptance", OccurrenceID: "occurrence-aaa", Summary: "child-a paused on node-1",
			EvidencePath: "/tasks/task-1", AllowedOperation: ports.OpAccept, ActionTaken: "paused_dispatch",
		},
		{
			TaskID: "task-2", ChildKey: "child-b", CauseCode: "NODE_UNAVAILABLE", Category: "node",
			Kind: "manual_acceptance", OccurrenceID: "occurrence-bbb", Summary: "child-b paused on node-1",
			EvidencePath: "/tasks/task-2", AllowedOperation: ports.OpAccept, ActionTaken: "paused_dispatch",
		},
		{
			// Hidden member for this recipient -> must not leak into count, summary, or evidence links.
			TaskID: "task-3", ChildKey: "child-secret", CauseCode: "NODE_UNAVAILABLE", Category: "node",
			Kind: "question", OccurrenceID: "occurrence-secret", Summary: "secret member",
			EvidencePath: "/tasks/task-3",
		},
		{
			TaskID: "task-4", ChildKey: "child-d", CauseCode: "EXECUTION_UNKNOWN", Category: "reconcile",
			Kind: "reconciliation", OccurrenceID: "occurrence-ddd", Summary: "child-d lost worker link",
			EvidencePath: "/tasks/task-4", ExecutionUnknown: true,
		},
	}

	report := BuildUnifiedParentReport(parentID, &gen, items, func(item ports.ParentDecisionItem) bool {
		return item.TaskID != "task-3"
	})

	if report.VisibleItems != 3 {
		t.Fatalf("visible_items = %d, want 3 (hidden member leaked)", report.VisibleItems)
	}
	if len(report.Groups) != 2 {
		t.Fatalf("len(groups) = %d, want 2", len(report.Groups))
	}
	g0 := report.Groups[0]
	if g0.CauseCode != "NODE_UNAVAILABLE" || g0.VisibleCount != 2 || len(g0.Decisions) != 2 {
		t.Fatalf("group 0 = %+v", g0)
	}
	if g0.Decisions[0].OccurrenceID != "occurrence-aaa" || g0.Decisions[1].OccurrenceID != "occurrence-bbb" {
		t.Fatalf("distinct occurrence_ids must be preserved: %+v", g0.Decisions)
	}
	if len(g0.EvidenceLinks) != 2 {
		t.Fatalf("expected 2 visible evidence links, got %v", g0.EvidenceLinks)
	}
	g1 := report.Groups[1]
	if !g1.ExecutionUnknown || g1.CauseCode != "EXECUTION_UNKNOWN" {
		t.Fatalf("expected EXECUTION_UNKNOWN reconciliation group, got %+v", g1)
	}
}

func TestDeduplicateRecipientReportsRequiresExactEventTaskGenerationDestination(t *testing.T) {
	gen1 := ports.Generation(1)
	gen2 := ports.Generation(2)
	in := []ports.RecipientReport{
		{EventKey: "ev-1", TaskID: "task-1", Generation: &gen1, Destination: "user-a", CauseCode: "NODE_UNAVAILABLE", Channel: "session"},
		// Exact duplicate via subscription channel -> safe to merge.
		{EventKey: "ev-1", TaskID: "task-1", Generation: &gen1, Destination: "user-a", CauseCode: "NODE_UNAVAILABLE", Channel: "feishu"},
		// Different destination -> MUST NOT merge.
		{EventKey: "ev-1", TaskID: "task-1", Generation: &gen1, Destination: "user-b", CauseCode: "NODE_UNAVAILABLE", Channel: "feishu"},
		// Newer generation with same cause_code -> MUST NOT merge.
		{EventKey: "ev-1", TaskID: "task-1", Generation: &gen2, Destination: "user-a", CauseCode: "NODE_UNAVAILABLE", Channel: "feishu"},
		// Different event with same cause_code -> MUST NOT merge.
		{EventKey: "ev-2", TaskID: "task-1", Generation: &gen1, Destination: "user-a", CauseCode: "NODE_UNAVAILABLE", Channel: "feishu"},
	}
	out := DeduplicateRecipientReports(in)
	if len(out) != 4 {
		t.Fatalf("len(out) = %d, want 4; out = %+v", len(out), out)
	}
}
