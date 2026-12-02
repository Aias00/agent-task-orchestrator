package sqlite

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

type checkExitInspector struct {
	*r2Inspector
	inspect func(context.Context) error
}

func (p checkExitInspector) Inspect(ctx context.Context, id ports.ProcessIdentity) (ports.ProcessObservation, error) {
	return ports.ProcessObservation{Identity: id, Disposition: ports.ProcessExited}, p.inspect(ctx)
}

func TestReadCheckExecutionOnExecutorExit(t *testing.T) {
	for _, tc := range []struct {
		name       string
		finish     bool
		inspectErr error
	}{
		{name: "completed", finish: true},
		{name: "completed_with_inspection_error", finish: true, inspectErr: errors.New("fixture inspection failed")},
		{name: "orphaned"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newR2Fixture(t, false, nil)
			f.claim(t, r2Run)
			set, _ := f.openChecks(t)
			req := ports.CheckRequest{Binding: set.Run, Worktree: *f.task.Worktree, Snapshot: set.Binding.ProductID,
				Inputs: set.ExpectedInputs, Dispatch: set.Dispatch}
			if err := f.StartCheckExecution(f.ctx, req, contract.SHA256([]byte("fixture manifest"))); err != nil {
				t.Fatal(err)
			}

			inspections := 0
			f.Local.inspector = checkExitInspector{f.inspector, func(ctx context.Context) error {
				inspections++
				if tc.finish {
					if err := f.SaveChecks(ctx, set); err != nil {
						t.Fatal(err)
					}
				}
				return tc.inspectErr
			}}
			got, err := f.ReadCheckExecution(f.ctx, fixtureTask, &f.run.Binding.RunID, "")
			if err != nil {
				t.Fatal(err)
			}
			if inspections != 1 || got.ID == "" || got.Dispatch != set.Dispatch.ID {
				t.Fatalf("inspections=%d, receipt=%+v", inspections, got)
			}
			if !tc.finish {
				if got.State != "unknown" || got.Result != nil {
					t.Fatalf("orphaned receipt = %+v", got)
				}
				return
			}
			if got.State != "finished" || got.Result == nil || got.Result.Event <= set.Dispatch.ID ||
				got.Result.Passed != set.Passed || !slices.Equal(got.Result.ReceiptIDs, []string{set.Receipts[0].Proof.ReceiptID}) {
				t.Fatalf("receipt after completion = %+v, result = %+v", got, got.Result)
			}
		})
	}
}
