package task

import (
	"slices"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func stallResult(t *testing.T, f StallFacts, category, action string) StallDiagnosis {
	t.Helper()
	d := DiagnoseStall(f)
	if d.Category != category || d.RecommendedAction != action || len(d.AlternativeActions) != 0 {
		t.Fatalf("got %s/%s, want %s/%s, gaps %+v", d.Category, d.RecommendedAction, category, action, d.Missing)
	}
	return d
}

func hasStallGap(d StallDiagnosis, reason string) bool {
	return slices.ContainsFunc(d.Missing, func(g StallGap) bool { return g.Reason == reason })
}

func TestStallSnapshotBinding(t *testing.T) {
	f := stallFixture(t, "first")
	stallResult(t, f, "not_stalled", "none")
	f.Binding.Run = ""
	stallResult(t, f, "reconcile_first", "reconcile_state")
	// Both graph readers normalize to the same revision-fenced snapshot.
	f.Binding = StallBinding{Task: "graph", Revision: pointer(ports.Revision(7)), ParentGraph: true}
	for _, source := range []string{"local", "cluster"} {
		f.Refs = []StallEvidenceRef{{StallBinding: f.Binding, Source: source}}
		d := stallResult(t, f, "not_stalled", "none")
		if d.Binding.Run != "" || d.Refs[0].Source != source {
			t.Fatal("lost graph provenance")
		}
	}
	f.State = "blocked"
	stallResult(t, f, "unknown", stallInspect)
	f.Binding.ParentGraph = false
	f.Binding.Child = "member"
	f.Binding.Generation = pointer(ports.Generation(2))
	f.Binding.Undispatched = true
	f.State = "failed"
	stallResult(t, f, "unknown", stallInspect)
}

func TestStallAdmission(t *testing.T) {
	f := stallFixture(t, "at-limit")
	f.Binding.Run = ""
	f.Binding.PlannedRun = "planned"
	f.Question.Ref.Run = "planned"
	f.Question.Ref.Event = 31
	f.Question.Kind = "clarification"
	f.Reason = ""
	f.Stage = "admission"
	d := stallResult(t, f, "unknown", stallInspect)
	if d.Binding.Run != "" || d.Question == nil || d.Question.Ref.Event != 31 || d.Question.Ref.Run != "planned" ||
		!slices.Equal(d.Question.Options, f.Question.Options) {
		t.Fatal("lost planned request")
	}
	f.Question.Closed = true
	if DiagnoseStall(f).Question != nil {
		t.Fatal("closed or replaced question retained")
	}
	f.Question.Closed = false
	f.Binding.Run = "actual"
	if DiagnoseStall(f).Question != nil {
		t.Fatal("carried admission into another run")
	}
}

func TestStallObservationLimit(t *testing.T) {
	f := stallFixture(t, "parent")
	r := f.Revalidation
	r.MaxAttempts = pointer(3)
	if r.Failures != 2 {
		t.Fatal("expected two read failures")
	}
	scheduled := stallResult(t, f, "environment", stallWait)
	if scheduled.Revalidation.First != ports.ErrBusy || scheduled.Revalidation.Last != ports.ErrNodeTimeout ||
		scheduled.Revalidation.Next == nil || !scheduled.Revalidation.Next.Equal(*r.Next) {
		t.Fatal("schedule detail lost")
	}
	r.MaxAttempts = pointer(2)
	d := stallResult(t, f, "reconcile_first", "reconcile_state")
	if !hasStallGap(d, "inconsistent_observation_schedule") || slices.Contains(d.SummaryReasons, "observation_scheduled") {
		t.Fatal("scheduled an exhausted read")
	}
	r.Next = nil
	d = stallResult(t, f, "environment", stallInspect)
	if d.RetainedProduct != "pin" || !slices.Contains(d.SummaryReasons, "observation_retries_exhausted") ||
		!slices.Contains(d.SummaryReasons, "confirm_before_resuming_product_observation") {
		t.Fatal("explicit recovery missing")
	}
	r.MaxAttempts = pointer(3)
	d = stallResult(t, f, "reconcile_first", "reconcile_state")
	if !hasStallGap(d, "inconsistent_observation_schedule") || slices.Contains(d.SummaryReasons, "observation_retries_exhausted") {
		t.Fatal("unproven exhaustion")
	}
	f.Binding.Product = "changed"
	f.AffectedDependents = []ports.TaskID{"downstream"}
	d = stallResult(t, f, "reconcile_first", "reconcile_state")
	checkConflict := func(d StallDiagnosis, active bool) {
		t.Helper()
		if d.RetainedProduct != "" || d.Revalidation != nil || len(d.AffectedDependents) != 0 ||
			!slices.ContainsFunc(d.Missing, func(g StallGap) bool {
				return g.Scope == "product" && g.Reason == "unconfirmed_retained_product" && g.Critical == active &&
					g.Ref != nil && g.Ref.Child == f.Binding.Child && g.Ref.Product == "changed"
			}) {
			t.Fatal("unbound observation leaked or gap lost")
		}
	}
	checkConflict(d, true)
	f.LastRevalidation, f.Revalidation = r, nil
	f.State = "completed"
	d = stallResult(t, f, "not_stalled", "none")
	checkConflict(d, false)
	if slices.Contains(d.Constraints, "product_revalidation") {
		t.Fatal("recovered observation still active")
	}
}
