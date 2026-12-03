package sqlite

import (
	"database/sql"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestAttemptDiffClosesMissingSnapshotInActiveRun(t *testing.T) {
	s, ctx, _ := fixtureLocal(t)
	run := ports.RunID("run-00000000000000000000000000000001")
	selector := ports.AttemptSelector{Run: run, Attempt: 1}
	if err := s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO runs(id,task_id,kind,phase,created_at) VALUES(?,?,'initial','running',1)`, run, fixtureTask)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	appendEvent := func(kind string, detail any) ports.EventID {
		t.Helper()
		var ref ports.EventRef
		if err := s.write(ctx, func(tx *sql.Tx) error {
			var err error
			ref, err = s.event(ctx, tx, fixtureTask, &run, kind, detail)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return ref.ID
	}
	requireGap := func(sel ports.AttemptSelector, want string) {
		t.Helper()
		got, err := s.AttemptDiff(ctx, fixtureTask, sel)
		if err != nil || got.Gap != want {
			t.Fatalf("attempt %d gap = %q, want %q (%v)", sel.Attempt, got.Gap, want, err)
		}
	}
	tree := ports.GitOID("0000000000000000000000000000000000000001")
	open := func(sel ports.AttemptSelector) ports.EventID {
		dispatch := appendEvent("worker_dispatch_open", map[string]any{"attempt": sel.Attempt})
		appendEvent(ports.AttemptBeforeEvent, ports.AttemptBoundary{
			AttemptIdentity: ports.AttemptIdentity{AttemptSelector: sel, Task: fixtureTask},
			Dispatch:        dispatch, Snapshot: &ports.AttemptSnapshot{Base: tree, Head: tree, Tree: tree},
		})
		return dispatch
	}
	open(selector)
	requireGap(selector, "snapshot_pending")
	second := ports.AttemptSelector{Run: run, Attempt: 2}
	dispatch := open(second)
	requireGap(selector, "attempt_interrupted")
	requireGap(second, "snapshot_pending")
	appendEvent("worker_dispatch_resolved", map[string]any{"dispatch_id": dispatch, "state": "applied"})
	requireGap(second, "attempt_interrupted")
}
