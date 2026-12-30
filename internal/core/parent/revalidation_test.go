package parent

import (
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func TestInvalidationWaitsForBoundStopRecovery(t *testing.T) {
	e, a, b := newStopLoopFixture(t, "invalidating")
	a.current.Stop = false
	for i := 0; i < 3; i++ {
		if err := e.TickLocal(t.Context(), a.current.Task.ID); err != nil {
			t.Fatal(err)
		}
		if b.stopCalls != 0 || a.current.Status != "reconciling" || a.current.Children[0].State != "invalidating" {
			t.Fatalf("tick %d stops=%d status=%s", i, b.stopCalls, a.current.Status)
		}
	}
	writes := a.writes
	if err := e.TickLocal(t.Context(), a.current.Task.ID); err != nil {
		t.Fatal(err)
	}
	if a.writes != writes {
		t.Fatal("waiting rewrote checkpoint")
	}
	b.report.State = "stopped"
	b.stopErr = nil
	if err := e.TickLocal(t.Context(), a.current.Task.ID); err != nil {
		t.Fatal(err)
	}
	if b.stopCalls != 1 || a.current.Children[0].State != "invalidated" {
		t.Fatal("did not finish cleanup after recovery")
	}
}

func TestRevalidationKeepsFirstCauseAndStopsRetrying(t *testing.T) {
	e, a, _ := newStopLoopFixture(t, "passed")
	a.current.Stop = false
	a.current.Definition.Children[0].Spec.Contract.MaxAttempts = 2
	c, err := load(a.current, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.unconfirmed(t.Context(), c, "member", "query", ports.ErrBusy); err != nil {
		t.Fatal(err)
	}
	f := record.Get[revalidation](c.nodes["member"], "revalidation")
	if f.Next == nil || !f.Next.After(f.Since) {
		t.Fatal("no delayed observation")
	}
	// Simulate a new driver reading the persisted record.
	c, err = load(a.current, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.unconfirmed(t.Context(), c, "member", "export", ports.ErrNodeTimeout); err != nil {
		t.Fatal(err)
	}
	f = record.Get[revalidation](c.nodes["member"], "revalidation")
	if f.First != ports.ErrBusy || f.Last != ports.ErrNodeTimeout || f.Step != "query" || f.LastStep != "export" || f.Next != nil || f.Failures != 2 {
		t.Fatalf("bad record: %+v", f)
	}
	writes := a.writes
	if ok, err := e.observe(t.Context(), c, "member"); err != nil || ok || a.writes != writes {
		t.Fatal("retried after exhaustion")
	}
}

func TestSnapshotDifferenceRequiresCurrentBinding(t *testing.T) {
	_, a, b := newStopLoopFixture(t, "passed")
	ch := a.current.Children[0]
	now := time.Now()
	b.report.Run.Stop = false
	b.report.Run.FinishedAt = &now
	b.report.State = "blocked"
	ch.Artifact = &ports.DependencyProduct{ChildName: "member", TaskID: ch.Task.ID, Generation: ch.Generation, RunID: *ch.RunID, ProductID: "product-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Commit: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Tree: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}
	ex := ports.ChildExecution{Parent: a.current.Task.ID, Child: ch}
	ex.Frozen.Base = ch.Artifact.Commit
	d := snapshotDifference{Expected: ch.Artifact.ProductID, Actual: "product-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", Base: ex.Frozen.Base}
	if !d.confirms(ex, b.report) {
		t.Fatal("valid difference rejected")
	}
	b.report.Run.Binding.Attempt++
	if d.confirms(ex, b.report) {
		t.Fatal("stale attempt")
	}
	b.report.Run.Binding.Attempt--
	d.Actual = d.Expected
	if d.confirms(ex, b.report) {
		t.Fatal("identical product")
	}
}
