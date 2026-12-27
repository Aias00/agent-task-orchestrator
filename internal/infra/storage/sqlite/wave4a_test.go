package sqlite

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/execution"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func TestBoardProductHandlesNilWorktreeMissingAndNullManifest(t *testing.T) {
	s, ctx, taskRec := fixtureLocal(t)
	run := ports.RunID("run-00000000000000000000000000000011")
	productID := ports.ProductID("product-" + strings.Repeat("a", 64))
	productJSON, err := json.Marshal(ports.Product{
		ID:   productID,
		Base: taskRec.Spec.Base,
		Run:  ports.RunBinding{RunID: run},
	})
	must(t, err)
	gen := ports.Generation(0)

	// (a) Child task with product_json and nil worktree must not panic or error.
	must(t, s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "INSERT INTO runs(id,task_id,kind,phase,outcome,settled_at,created_at) VALUES(?,?,'initial','settled','completed',?,?)",
			run, fixtureTask, record.Now(), record.Now()); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "UPDATE tasks SET origin_kind='child_task',active_run_id=?,product_json=?,worktree_path=NULL,worktree_state='removed' WHERE id=?",
			run, string(productJSON), fixtureTask)
		return err
	}))
	sample := ports.BoardObservation{ExecutionBinding: ports.ExecutionBinding{TaskID: fixtureTask, RunID: &run, Generation: &gen}}
	if err := s.read(ctx, func(tx *sql.Tx) error {
		return s.boardProduct(ctx, tx, &sample)
	}); err != nil || sample.Product != nil {
		t.Fatalf("nil worktree failed: err=%v product=%+v", err, sample.Product)
	}

	// (b) Worktree present without dependency_manifest row (sql.ErrNoRows) leaves Product nil without failing batch.
	wtPath := filepath.Join(t.TempDir(), "wt")
	s.execFixture(t, ctx, "UPDATE tasks SET worktree_path=?,worktree_state='present' WHERE id=?", wtPath, fixtureTask)
	if err := s.read(ctx, func(tx *sql.Tx) error {
		return s.boardProduct(ctx, tx, &sample)
	}); err != nil || sample.Product != nil {
		t.Fatalf("missing dependency_manifest failed: err=%v product=%+v", err, sample.Product)
	}

	// (c) dependency_manifest event with NULL input_digest succeeds cleanly via full BoardObservations batch.
	detail, err := json.Marshal(map[string]any{
		"version":      1,
		"producer":     "parent_admission",
		"generation":   0,
		"spec_sha256":  taskRec.Spec.Digest,
		"worktree":     wtPath,
		"repo_key":     taskRec.Summary.Task.Repository.Key,
		"repo_root":    taskRec.Summary.Task.Repository.Root,
		"input_digest": nil,
	})
	must(t, err)
	must(t, s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO events(task_id,run_id,kind,detail_json,created_at) VALUES(?,?,'dependency_manifest',?,?)",
			fixtureTask, run, string(detail), record.Now())
		return err
	}))
	samples, err := s.BoardObservations(ctx, "")
	if err != nil || len(samples) != 1 || samples[0].Product != nil {
		t.Fatalf("NULL input_digest broke BoardObservations batch: samples=%+v err=%v", samples, err)
	}
}

func TestApplyChecksKeepsManualPendingInputSHAInSync(t *testing.T) {
	run := ports.RunID("run-00000000000000000000000000000022")
	prodID := ports.ProductID("product-" + strings.Repeat("b", 64))
	inputSHA := ports.SHA256(strings.Repeat("c", 64))
	base := ports.GitOID(strings.Repeat("d", 40))
	rev := ports.Revision(1)
	specDoc := json.RawMessage(`{"acceptance":[{"id":"cmd","type":"command","command":"true"},{"id":"human","type":"manual","prompt":"approve"}]}`)

	for _, tc := range []struct {
		name    string
		state   ports.TaskState
		blocker string
	}{
		{"completed_manual", "completed", ""},
		{"blocked_manual_required", "blocked", "MANUAL_REQUIRED"},
		{"awaiting_acceptance", "awaiting_acceptance", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := ports.TaskRecord{
				Summary: ports.TaskSummary{
					Task:  ports.TaskBinding{ID: fixtureTask, Kind: ports.StandaloneTask},
					State: tc.state,
				},
				Spec: ports.FrozenSpec{
					Document: specDoc,
					Digest:   ports.SHA256(strings.Repeat("e", 64)),
					Base:     base,
					Contract: ports.WorkerContract{Acceptance: []ports.Criterion{
						{ID: "cmd", Kind: ports.CommandCriterion},
						{ID: "human", Kind: ports.ManualCriterion},
					}},
				},
				Product: &ports.Product{
					ID:          prodID,
					Base:        base,
					Run:         ports.RunBinding{RunID: run, Task: ports.TaskBinding{ID: fixtureTask}},
					InputSHA256: nil, // Legacy product record without input_sha256.
				},
			}
			if tc.blocker != "" {
				b := ports.ErrorCode(tc.blocker)
				rec.Summary.Blocker = &b
			}
			facts := execution.StandaloneExecutionPhaseFacts(rec, &run)
			if facts.ManualPending == nil {
				t.Fatalf("expected ManualPending to be populated for %s", tc.name)
			}
			facts.Technical = execution.ExecutionTechnicalContract(rec.Spec)

			var chk boardCheck
			chk.At = 100
			chk.Event = 10
			chk.LastDispatch = 5
			chk.Receipt.Passed = true
			chk.Receipt.Attempt = 1
			chk.Receipt.Product = prodID
			chk.Receipt.Input = inputSHA
			chk.Receipt.Revision = &rev
			chk.Receipt.Dispatch = 5
			chk.Input = snapshotDocument{Digest: inputSHA, Revision: rev}
			chk.Rows = []struct {
				Criterion string          `json:"criterion"`
				State     string          `json:"state"`
				Receipt   string          `json:"receipt"`
				Base      ports.GitOID    `json:"base"`
				Product   ports.ProductID `json:"product"`
			}{{Criterion: "cmd", State: "passed", Receipt: "rcpt-1", Base: base, Product: prodID}}

			row := boardLocalRow{taskRow: taskRow{TaskRecord: rec}, check: chk}
			row.applyChecks(&facts)

			if facts.InputSHA != inputSHA || facts.ManualPending.InputSHA != inputSHA {
				t.Fatalf("ManualPending.InputSHA drifted: f=%q pending=%q", facts.InputSHA, facts.ManualPending.InputSHA)
			}
			card := execution.ProjectExecutionPhase(fixtureTask, facts)
			if card.DisplayPhase != ports.PhaseAwaitingAcceptance {
				t.Fatalf("state %s projected as %s, want %s", tc.state, card.DisplayPhase, ports.PhaseAwaitingAcceptance)
			}
		})
	}
}
