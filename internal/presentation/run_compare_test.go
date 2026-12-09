package presentation

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestProjectRunCompareAlignsCriteriaAndReceipts(t *testing.T) {
	check := func(id, state, receipt string) ports.RunCompareCriterion {
		return ports.RunCompareCriterion{CriterionID: id, State: state, Receipt: &ports.ProofRef{Source: ports.ProofHostCheck, ReceiptID: receipt}}
	}
	view := ports.RunCompareView{
		Left: ports.RunCompareSide{
			InputRevision: new(ports.Revision(0)), ProductID: new(ports.ProductID("product-left")), ChecksPassed: new(false),
			CriteriaKnown: true,
			Criteria: []ports.RunCompareCriterion{check("removed", "passed", "left-1"), check("improved", "failed", "left-2"),
				check("regressed", "passed", "left-3"), check("unchanged", "passed", "left-4")},
		},
		Right: ports.RunCompareSide{
			InputRevision: new(ports.Revision(1)), ProductID: new(ports.ProductID("product-right")), ChecksPassed: new(true),
			CriteriaKnown: true,
			Criteria: []ports.RunCompareCriterion{check("added", "failed", "right-1"), check("improved", "passed", "right-2"),
				check("regressed", "failed", "right-3"), check("unchanged", "passed", "right-4")},
		},
	}
	got := ProjectRunCompare(view)
	want := []string{"added", "improved", "regressed", "removed", "unchanged"}
	if len(got.Criteria) != len(want) {
		t.Fatalf("criteria: %+v", got.Criteria)
	}
	for i, id := range want {
		row := got.Criteria[i]
		if row.CriterionID != id || row.Change != id {
			t.Fatalf("criterion %s: %+v", id, row)
		}
	}
	if added, improved, removed := got.Criteria[0], got.Criteria[1], got.Criteria[3]; added.LeftReceipt != nil || added.LeftState != nil || added.RightReceipt["receipt_id"] != "right-1" ||
		improved.LeftReceipt["receipt_id"] != "left-2" || improved.RightReceipt["receipt_id"] != "right-2" ||
		removed.RightReceipt != nil || removed.RightState != nil || removed.LeftReceipt["receipt_id"] != "left-1" {
		t.Fatalf("criterion receipts: %+v", got.Criteria)
	}
	if got.Changes.InputRevision != "changed" || got.Changes.InputSHA256 != "unknown" || got.Changes.ProductID != "changed" ||
		got.Changes.Commit != "unknown" || got.Changes.ChecksPassed != "changed" {
		t.Fatalf("summary changes: %+v", got.Changes)
	}
}

func TestProjectRunCompareDistinguishesPendingAndUnknownMembership(t *testing.T) {
	view := ports.RunCompareView{
		Left: ports.RunCompareSide{Criteria: []ports.RunCompareCriterion{{CriterionID: "manual", State: "pending"}}},
		Right: ports.RunCompareSide{CriteriaKnown: true, Criteria: []ports.RunCompareCriterion{
			{CriterionID: "manual", State: "passed", Receipt: &ports.ProofRef{Source: ports.ProofHuman, ReceiptID: "human-receipt"}},
			{CriterionID: "check", State: "passed"},
		}},
	}
	got := ProjectRunCompare(view).Criteria
	if len(got) != 2 || got[0].CriterionID != "check" || got[0].Change != "" ||
		got[0].LeftState == nil || *got[0].LeftState != "unknown" || got[0].LeftReceipt != nil ||
		got[1].CriterionID != "manual" || got[1].Change != "improved" || got[1].LeftState == nil ||
		*got[1].LeftState != "pending" || got[1].LeftReceipt != nil || got[1].RightReceipt["source"] != "human_acceptance" {
		t.Fatalf("criterion membership and outcomes: %+v", got)
	}
	raw, err := json.Marshal(got[0])
	if err != nil || strings.Contains(string(raw), `"change"`) {
		t.Fatalf("unknown criterion change: %s (%v)", raw, err)
	}
}

func TestProjectRunCompareOrdersPendingAndFailed(t *testing.T) {
	view := ports.RunCompareView{
		Left:  ports.RunCompareSide{CriteriaKnown: true, Criteria: []ports.RunCompareCriterion{{CriterionID: "check", State: "pending"}}},
		Right: ports.RunCompareSide{CriteriaKnown: true, Criteria: []ports.RunCompareCriterion{{CriterionID: "check", State: "failed"}}},
	}
	for _, want := range []string{"regressed", "improved"} {
		if got := ProjectRunCompare(view).Criteria; len(got) != 1 || got[0].Change != want {
			t.Fatalf("expected %s: %+v", want, got)
		}
		view.Left, view.Right = view.Right, view.Left
	}
}

func TestProjectRunCompareRequiresKnownMatchingMetricScopeAndBasis(t *testing.T) {
	view := ports.RunCompareView{
		Left: ports.RunCompareSide{
			DurationSeconds: ports.RunMeasurement[float64]{Value: new(0.0), Scope: "lifecycle", Basis: "actual"},
			InputTokens:     ports.RunMeasurement[int64]{Scope: "invocation", Basis: "actual"},
			OutputTokens:    ports.RunMeasurement[int64]{Value: new(int64(50)), Scope: "invocation", Basis: "actual"},
			TotalTokens:     ports.RunMeasurement[int64]{Value: new(int64(9)), Basis: "actual"},
			CostUSD:         ports.RunMeasurement[float64]{Value: new(0.2), Scope: "invocation", Basis: "estimated"},
		},
		Right: ports.RunCompareSide{
			DurationSeconds: ports.RunMeasurement[float64]{Value: new(2.0), Scope: "lifecycle", Basis: "actual"},
			InputTokens:     ports.RunMeasurement[int64]{Value: new(int64(0)), Scope: "invocation", Basis: "actual"},
			OutputTokens:    ports.RunMeasurement[int64]{Value: new(int64(30)), Scope: "thread", Basis: "actual"},
			TotalTokens:     ports.RunMeasurement[int64]{Value: new(int64(9)), Basis: "actual"},
			CostUSD:         ports.RunMeasurement[float64]{Value: new(0.3), Scope: "invocation", Basis: "actual"},
		},
	}
	got := ProjectRunCompare(view).Metrics
	if got.DurationSeconds.Delta == nil || *got.DurationSeconds.Delta != 2 || got.DurationSeconds.Comparability != "comparable" ||
		got.InputTokens.Delta != nil || got.InputTokens.Comparability != "unknown" ||
		got.OutputTokens.Delta != nil || got.OutputTokens.Comparability != "mismatched_scope" ||
		got.TotalTokens.Delta != nil || got.TotalTokens.Comparability != "unknown" ||
		got.CostUSD.Delta != nil || got.CostUSD.Comparability != "mismatched_scope" {
		t.Fatalf("metric comparisons: %+v", got)
	}
	raw, err := json.Marshal(got)
	if err != nil || strings.Count(string(raw), `"delta":null`) != 4 {
		t.Fatalf("unknown or mismatched deltas must serialize as null: %s (%v)", raw, err)
	}
	view.Left.CostUSD.Basis = view.Right.CostUSD.Basis
	view.Left.CostUSD.Partial = true
	if cost := ProjectRunCompare(view).Metrics.CostUSD; cost.Delta != nil || cost.Comparability != "unknown" {
		t.Fatalf("partial and final costs: %+v", cost)
	}
}
