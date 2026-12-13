package sqlite

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/parentactivity"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestSettleRunBindsFinalStage(t *testing.T) {
	f := newR2Fixture(t, false, nil)
	f.claim(t, r2Run)
	checks, _ := f.openChecks(t)
	if err := f.SaveChecks(f.ctx, checks); err != nil {
		t.Fatal(err)
	}
	row, err := f.Task(f.ctx, fixtureTask)
	if err != nil {
		t.Fatal(err)
	}
	next := "Provide the missing interface."
	reason := ports.ErrorCode("WORKER_BLOCKED")
	settled, err := f.SettleRun(f.ctx, ports.RunOutcome{Run: f.run.Binding, State: "blocked", ExpectedRevision: row.Revision,
		Reason: &reason, NextStep: &next, Stage: []byte(`{"stage_id":"implement","turn":3,"run_id":"old"}`)})
	if err != nil {
		t.Fatal(err)
	}
	saved, err := f.Run(f.ctx, r2Run)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []ports.RunRecord{settled, saved} {
		stage := parentactivity.ReadStage(parentactivity.PublicStage(r.Stage, r2Run), r2Run)
		_, passed, err := f.ActivityReceipts(f.ctx, fixtureTask, r2Run, stage.Attempt)
		if err != nil || passed != 0 {
			t.Fatalf("settled activity included a check from attempt one: %d, %v", passed, err)
		}
		if stage.ID != "implement" || stage.Attempt != 3 {
			t.Fatalf("lost settled stage: %s", r.Stage)
		}
	}
	if got, err := f.WorkerNextStep(f.ctx, fixtureTask, r2Run); err != nil || got != next {
		t.Fatalf("lost worker guidance %q: %v", got, err)
	}
	if got, err := f.WorkerNextStep(f.ctx, fixtureTask, r2Next); err != nil || got != "" {
		t.Fatalf("stale worker guidance %q: %v", got, err)
	}
}

func TestLandChecksForProductRetainedAcrossResume(t *testing.T) {
	f := newR2Fixture(t, false, nil)
	f.claim(t, r2Run)
	set, product := f.openChecks(t)
	if err := f.SaveChecks(f.ctx, set); err != nil {
		t.Fatal(err)
	}
	block := func() {
		t.Helper()
		// The runtime retains the original product document across a later run.
		product.Run = ports.RunBinding{}
		_, err := f.SettleRun(f.ctx, ports.RunOutcome{Run: f.run.Binding, ExpectedRevision: f.current(t).Revision,
			State: "blocked", Product: &product})
		if err != nil {
			t.Fatal(err)
		}
	}
	block()
	resume := func(id ports.RunID) {
		t.Helper()
		row := f.current(t)
		_, err := f.PrepareRun(f.ctx, ports.RunPreparation{Task: row.Summary.Task, RunID: id, Kind: ports.RunResume,
			Frozen: row.Spec, ExpectedRowRevision: row.Revision})
		if err != nil {
			t.Fatal(err)
		}
		f.claim(t, id)
	}
	resume(r2Next)
	block()
	if err := f.RequireLandingChecks(f.ctx, f.current(t)); err != nil {
		t.Fatalf("lost passing checks on the retained product: %v", err)
	}
	resume("run-00000000000000000000000000000003")
	set, _ = f.openChecks(t)
	reason := ports.ErrProductChanged
	set.Passed, set.Failure, set.Receipts[0].Proof.Binding.ProductID = false, &reason, nil
	if err := f.SaveChecks(f.ctx, set); err != nil {
		t.Fatal(err)
	}
	block()
	if err := f.RequireLandingChecks(f.ctx, f.current(t)); err == nil {
		t.Fatal("a newer failed check batch was ignored")
	}
}
