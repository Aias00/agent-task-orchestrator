package sqlite

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestAnnotateCriterionEvidenceReasonsKeepsBoundChecksEligible(t *testing.T) {
	digest := ports.SHA256("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	event := &ports.EventRef{SourceInstance: "local", TaskID: fixtureTask}
	inputs := &ports.InputSnapshot{Digest: digest}
	bound := ports.ProofRef{Source: ports.ProofHostCheck, Event: event,
		Binding: ports.ProofBinding{Input: inputs}}
	missingInput := bound
	missingInput.Binding.Input = nil
	missingEvent := bound
	missingEvent.Event = nil
	rows := []ports.CriterionEvidence{
		{Criterion: ports.Criterion{ID: "bound", Kind: ports.CommandCriterion}, State: "passed", Source: &bound},
		{Criterion: ports.Criterion{ID: "input", Kind: ports.CommandCriterion}, State: "passed", Source: &missingInput},
		{Criterion: ports.Criterion{ID: "dispatch", Kind: ports.CommandCriterion}, State: "passed", Source: &missingEvent},
		{Criterion: ports.Criterion{ID: "manual", Kind: ports.ManualCriterion}, State: "passed", Source: &bound},
	}

	annotateCriterionEvidenceReasons(rows, inputs)
	if rows[0].Reason != nil {
		t.Fatalf("bound check was downgraded: %v", *rows[0].Reason)
	}
	if rows[1].Reason == nil || *rows[1].Reason != "missing_closed_inputs" {
		t.Fatalf("missing input reason = %v", rows[1].Reason)
	}
	if rows[2].Reason == nil || *rows[2].Reason != "missing_dispatch_binding" {
		t.Fatalf("missing dispatch reason = %v", rows[2].Reason)
	}
	if rows[3].Reason == nil || *rows[3].Reason != "human_decision" {
		t.Fatalf("manual reason = %v", rows[3].Reason)
	}
}

func TestCheckSourceTracksRowAndDispatch(t *testing.T) {
	f := newR2Fixture(t, false, nil)
	f.claim(t, r2Run)
	set, _ := f.openChecks(t)
	rows, err := f.CurrentChecks(f.ctx, fixtureTask, &f.run.Binding.RunID)
	if err != nil || len(rows) != 0 {
		t.Fatalf("open dispatch produced check rows: %v %v", rows, err)
	}
	must(t, f.SaveChecks(f.ctx, set))
	rows, err = f.CheckHistory(f.ctx, fixtureTask)
	if err != nil || len(rows) != 1 {
		t.Fatalf("missing check row: %v %v", rows, err)
	}
	p := rows[0].Proof
	if p.Source != ports.ProofHostCheck || p.RowID == nil || *p.RowID <= 0 ||
		!sameCheckEvent(p.Event, set.Dispatch) || !matchesCheckInput(p.Binding.Input, set.ExpectedInputs) {
		t.Fatalf("check source did not bind to the dispatch and input: %#v", p)
	}
	must(t, f.SaveChecks(f.ctx, set))
	rows, err = f.CheckHistory(f.ctx, fixtureTask)
	if err != nil || len(rows) != 1 || rows[0].Proof.RowID == nil || *rows[0].Proof.RowID != *p.RowID {
		t.Fatalf("replay replaced the original check source: %v %v", rows, err)
	}
}
