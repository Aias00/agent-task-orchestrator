package sqlite

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestCheckSourceTracksRowAndDispatch(t *testing.T) {
	f := newR2Fixture(t, false, nil)
	f.claim(t, r2Run)
	set, _ := f.openChecks(t)
	rows, err := f.CurrentChecks(f.ctx, fixtureTask, &f.run.Binding.RunID)
	if err != nil || len(rows) != 0 {
		t.Fatalf("open dispatch produced check rows: %v %v", rows, err)
	}
	if err := f.SaveChecks(f.ctx, set); err != nil {
		t.Fatal(err)
	}
	rows, err = f.CheckHistory(f.ctx, fixtureTask)
	if err != nil || len(rows) != 1 {
		t.Fatalf("missing check row: %v %v", rows, err)
	}
	p := rows[0].Proof
	if p.Source != ports.ProofHostCheck || p.RowID == nil || *p.RowID <= 0 ||
		!sameCheckEvent(p.Event, set.Dispatch) || !matchesCheckInput(p.Binding.Input, set.ExpectedInputs) {
		t.Fatalf("check source did not bind to the dispatch and input: %#v", p)
	}
	if err := f.SaveChecks(f.ctx, set); err != nil {
		t.Fatal(err)
	}
	rows, err = f.CheckHistory(f.ctx, fixtureTask)
	if err != nil || len(rows) != 1 || rows[0].Proof.RowID == nil || *rows[0].Proof.RowID != *p.RowID {
		t.Fatalf("replay replaced the original check source: %v %v", rows, err)
	}
}
