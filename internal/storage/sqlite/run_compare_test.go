package sqlite

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

func TestRunCompareSelectsLatestFailureAndLaterRepair(t *testing.T) {
	s, ctx, _ := fixtureLocal(t)
	runs := make([]ports.RunID, 6)
	for i := range runs {
		runs[i] = ports.RunID(fmt.Sprintf("run-%032x", i+1))
	}
	left, right := runs[2], runs[4]
	oldProduct := ports.ProductID("product-" + strings.Repeat("a", 64))
	newProduct := ports.ProductID("product-" + strings.Repeat("b", 64))
	oldCommit := ports.GitOID(strings.Repeat("a", 40))
	newCommit := ports.GitOID(strings.Repeat("b", 40))
	oldBase := ports.GitOID(strings.Repeat("c", 40))
	newBase := ports.GitOID(strings.Repeat("d", 40))
	inputSHA := record.Digest([]byte("frozen input"))
	oldSpec := record.Digest([]byte("prior generation spec"))
	const currentSpec = `{"worker_contract":{"acceptance":[{"id":"shared","kind":"command"},{"id":"added","kind":"command"}]}}`
	currentSHA := record.Digest([]byte(currentSpec))
	if err := s.write(ctx, func(tx *sql.Tx) error {
		states := []struct{ kind, phase, outcome string }{
			{"initial", "settled", "failed"}, {"resume", "settled", "completed"}, {"initial", "settled", "blocked"},
			{"resume", "running", ""}, {"recheck", "settled", "completed"}, {"initial", "running", ""},
		}
		for i, state := range states {
			if _, err := tx.ExecContext(ctx, `INSERT INTO runs(id,task_id,kind,phase,outcome,created_at,settled_at)
				VALUES(?,?,?,?,nullif(?,''),10,CASE WHEN ?='settled' THEN ? END)`, runs[i], fixtureTask, state.kind, state.phase, state.outcome, state.phase, i+10); err != nil {
				return err
			}
		}
		for _, row := range []struct {
			run     ports.RunID
			product ports.ProductID
			attempt int
			id      string
			state   string
		}{
			{left, oldProduct, 1, "superseded", "passed"},
			{left, oldProduct, 2, "shared", "failed"}, {left, oldProduct, 2, "removed", "passed"},
			{right, newProduct, 1, "shared", "passed"}, {right, newProduct, 1, "added", "passed"},
		} {
			base := newBase
			if row.run == left {
				base = oldBase
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO checks(task_id,run_id,criterion_id,state,receipt_id,output_excerpt,attempt,product_id,base_commit,created_at)
				VALUES(?,?,?,?,?,'Private check output',?,?,?,10)`, fixtureTask, row.run, row.id, row.state, "receipt-"+row.id, row.attempt, row.product, base); err != nil {
				return err
			}
		}
		facts, err := contract.Encode(map[string]any{
			"binding":            map[string]any{"task_id": fixtureTask, "run_id": left, "attempt": 2, "spec_sha256": oldSpec, "base_commit": oldBase},
			"criteria_to_verify": []string{"shared", "removed"},
		})
		if err != nil {
			return err
		}
		if _, err := s.event(ctx, tx, fixtureTask, &left, "run_prepared", nil); err != nil {
			return err
		}
		handoff, err := s.event(ctx, tx, fixtureTask, &left, "worker_handoff", map[string]any{
			"version": 1, "producer": "runtime", "subtype": "worker_attempt", "status": "prepared",
			"facts_sha256": contract.SHA256(facts), "facts": facts,
		})
		if err != nil {
			return err
		}
		events := []struct {
			run    *ports.RunID
			kind   string
			detail any
		}{
			{&left, "task_input_snapshot", map[string]any{"revision": 0, "sha256": inputSHA}},
			{&left, "worker_dispatch_open", map[string]any{"attempt": 2, "revision": 0, "input_sha256": inputSHA, "spec_sha256": oldSpec, "handoff": handoff}},
			{&left, "checks_finished", map[string]any{"attempt": 2, "passed": false, "product_id": oldProduct}},
			{&left, "host_git_finalization", hostReceipt{State: "completed", Run: left, Verified: left, Product: oldProduct, Published: &oldCommit}},
			{&left, "worker_usage", compareUsageFixture(2, 5, nil, 0.25, nil)},
			{&left, "worker_usage", compareUsageFixture(2, 8, nil, 0.50, nil)},
			{nil, "task_generation", map[string]any{"generation": 2}},
			{&right, "run_prepared", nil},
			{&right, "worker_dispatch_open", map[string]any{"attempt": 1, "revision": 1, "input_sha256": inputSHA, "spec_sha256": currentSHA}},
			{&right, "checks_finished", map[string]any{"attempt": 1, "passed": true, "product_id": newProduct}},
			{&right, "worker_usage", compareUsageFixture(1, 9, 0, nil, 0.25)},
		}
		for _, e := range events {
			if _, err := s.event(ctx, tx, fixtureTask, e.run, e.kind, e.detail); err != nil {
				return err
			}
		}
		retained, err := record.JSON(map[string]any{"run_id": right, "product_id": newProduct, "commit": newCommit})
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE tasks SET product_json=?,spec_json=?,spec_sha256=?,base_commit=?,
			active_run_id=?,status='running' WHERE id=?`, retained, currentSpec, currentSHA, newBase, runs[5], fixtureTask)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	want := ports.RunComparePair{LeftRunID: left, RightRunID: right}
	if pair, err := s.SelectDefaultRunComparePair(ctx, fixtureTask); err != nil || pair != want {
		t.Fatalf("default pair: %+v (%v)", pair, err)
	}
	view, err := s.RunCompare(ctx, fixtureTask, ports.RunComparePair{})
	if err != nil || view.TaskID != fixtureTask || view.Left.RunID != left || view.Right.RunID != right {
		t.Fatalf("comparison: %+v (%v)", view, err)
	}
	a, b := view.Left, view.Right
	if a.State != "blocked" || b.State != "completed" || len(a.Checks) != 2 || len(b.Checks) != 2 ||
		a.Checks[0].CriterionID != "shared" || b.Checks[0].CriterionID != "shared" ||
		a.Checks[0].Receipt.ReceiptID != "receipt-shared" || !record.Equal(a.ChecksPassed, new(false)) || !record.Equal(b.ChecksPassed, new(true)) {
		t.Fatalf("check outcomes: %+v / %+v", a, b)
	}
	if !a.CriteriaKnown || !b.CriteriaKnown || len(a.Criteria) != 2 || len(b.Criteria) != 2 ||
		a.Criteria[0].CriterionID != "removed" || a.Criteria[0].Receipt == nil ||
		b.Criteria[0].CriterionID != "added" || b.Criteria[0].Receipt == nil {
		t.Fatalf("frozen criteria: %+v / %+v", a.Criteria, b.Criteria)
	}
	if !record.Equal(a.InputRevision, new(ports.Revision(0))) || !record.Equal(b.InputRevision, new(ports.Revision(1))) ||
		!record.Equal(a.InputSHA256, &inputSHA) || !record.Equal(b.InputSHA256, &inputSHA) ||
		!record.Equal(a.ProductID, &oldProduct) || !record.Equal(b.ProductID, &newProduct) ||
		!record.Equal(a.Commit, &oldCommit) || !record.Equal(b.Commit, &newCommit) {
		t.Fatalf("input and product evidence: %+v / %+v", a, b)
	}
	if !record.Equal(a.DurationSeconds.Value, new(2.0)) || !record.Equal(b.DurationSeconds.Value, new(4.0)) ||
		!record.Equal(a.InputTokens.Value, new(int64(8))) || !record.Equal(b.InputTokens.Value, new(int64(9))) ||
		a.OutputTokens.Value != nil || !record.Equal(b.OutputTokens.Value, new(int64(0))) ||
		!record.Equal(a.CostUSD.Value, new(0.50)) || a.CostUSD.Basis != "actual" ||
		!record.Equal(b.CostUSD.Value, new(0.25)) || b.CostUSD.Basis != "estimated" || a.CostUSD.Scope != b.CostUSD.Scope {
		t.Fatalf("measurements: %+v / %+v", a, b)
	}
	explicit := ports.RunComparePair{LeftRunID: runs[1], RightRunID: runs[0]}
	view, err = s.RunCompare(ctx, fixtureTask, explicit)
	if err != nil || view.Left.RunID != runs[1] || view.Right.RunID != runs[0] || view.Right.ChecksPassed != nil || view.Right.InputTokens.Value != nil {
		t.Fatalf("explicit historical comparison: %+v (%v)", view, err)
	}
	if _, err := s.RunCompare(ctx, "task-00000000000000000000000000000002", want); !record.Is(err, ports.ErrNotFound) {
		t.Fatalf("cross-task comparison: %v", err)
	}
}

func TestRunCompareSelectsLegacyAdvisoryBaselineAfterSuccessfulRecheck(t *testing.T) {
	for _, tc := range []struct {
		name         string
		olderFailure bool
		runErrorOnly bool
	}{{"only failure", false, false}, {"newest failure", true, false}, {"run error only", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			s, ctx, _ := fixtureLocal(t)
			older := ports.RunID("run-00000000000000000000000000000001")
			advisory := ports.RunID("run-00000000000000000000000000000002")
			recheck := ports.RunID("run-00000000000000000000000000000003")
			if err := s.write(ctx, func(tx *sql.Tx) error {
				if tc.olderFailure {
					if _, err := tx.ExecContext(ctx, `INSERT INTO runs(id,task_id,kind,phase,outcome,created_at,settled_at)
						VALUES(?,?,'initial','settled','failed',1,2)`, older, fixtureTask); err != nil {
						return err
					}
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO runs(id,task_id,kind,phase,outcome,created_at,settled_at)
					VALUES(?1,?3,'resume','settled','completed',3,4), (?2,?3,'recheck','settled','completed',5,6)`, advisory, recheck, fixtureTask); err != nil {
					return err
				}
				for _, outcome := range []struct {
					run    ports.RunID
					passed bool
				}{{advisory, true}, {advisory, false}, {recheck, true}} {
					if tc.runErrorOnly && outcome.run == advisory {
						continue
					}
					if _, err := s.event(ctx, tx, fixtureTask, &outcome.run, "checks_finished", map[string]any{"passed": outcome.passed}); err != nil {
						return err
					}
				}
				if tc.runErrorOnly {
					if _, err := tx.ExecContext(ctx, `UPDATE runs SET error_code='CHECKS_FAILED' WHERE id=?`, advisory); err != nil {
						return err
					}
				}
				_, err := tx.ExecContext(ctx, `UPDATE tasks SET status='completed',reason=NULL,active_run_id=? WHERE id=?`, recheck, fixtureTask)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			want := ports.RunComparePair{LeftRunID: advisory, RightRunID: recheck}
			if got, err := s.SelectDefaultRunComparePair(ctx, fixtureTask); err != nil || got != want {
				t.Fatalf("default pair: %+v (%v)", got, err)
			}
			view, err := s.RunCompare(ctx, fixtureTask, ports.RunComparePair{})
			if err != nil {
				t.Fatal(err)
			}
			wantLeftChecks := new(false)
			if tc.runErrorOnly {
				wantLeftChecks = nil
			}
			got := presentation.ProjectRunCompare(view)
			if got.Left.RunID != advisory || got.Right.RunID != recheck || got.Left.State != "blocked" || got.Right.State != "completed" ||
				!record.Equal(got.Left.ChecksPassed, wantLeftChecks) || !record.Equal(got.Right.ChecksPassed, new(true)) {
				t.Fatalf("default comparison: %+v", got)
			}
		})
	}
}

func TestRunComparePreservesEvidenceWhenBlockedBeforeChecks(t *testing.T) {
	s, ctx, _ := fixtureLocal(t)
	left := ports.RunID("run-00000000000000000000000000000001")
	right := ports.RunID("run-00000000000000000000000000000002")
	running := ports.RunID("run-00000000000000000000000000000003")
	oldProduct := ports.ProductID("product-" + strings.Repeat("a", 64))
	newProduct := ports.ProductID("product-" + strings.Repeat("b", 64))
	base := ports.GitOID(strings.Repeat("a", 40))
	head := ports.GitOID(strings.Repeat("b", 40))
	tree := ports.GitOID(strings.Repeat("c", 40))
	const spec = `{"worker_contract":{"acceptance":[{"id":"check","kind":"command"},{"id":"manual","kind":"manual"}]}}`
	specSHA := record.Digest([]byte(spec))
	if err := s.write(ctx, func(tx *sql.Tx) error {
		retained, err := record.JSON(map[string]any{"run_id": right, "product_id": newProduct})
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET spec_json=?,spec_sha256=?,product_json=?,base_commit=? WHERE id=?`, spec, specSHA, retained, base, fixtureTask); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO runs(id,task_id,kind,phase,outcome,created_at,settled_at)
			VALUES(?1,?4,'initial','settled','blocked',1,NULL), (?2,?4,'resume','settled','completed',2,3),
				(?3,?4,'resume','running',NULL,4,NULL)`, left, right, running, fixtureTask); err != nil {
			return err
		}
		for _, run := range []ports.RunID{left, right, running} {
			dispatch, err := s.event(ctx, tx, fixtureTask, &run, "worker_dispatch_open", map[string]any{"attempt": 1, "spec_sha256": specSHA})
			if err != nil {
				return err
			}
			if run == left {
				after := ports.AttemptBoundary{
					AttemptIdentity: ports.AttemptIdentity{Task: fixtureTask, AttemptSelector: ports.AttemptSelector{Run: run, Attempt: 1}},
					Dispatch:        dispatch.ID,
					Snapshot:        &ports.AttemptSnapshot{Base: base, Head: head, Tree: tree, Product: oldProduct},
				}
				if _, err := s.event(ctx, tx, fixtureTask, &run, ports.AttemptAfterEvent, after); err != nil {
					return err
				}
				after.Dispatch = dispatch.ID + 100
				after.Snapshot.Product = newProduct
				if _, err := s.event(ctx, tx, fixtureTask, &run, ports.AttemptAfterEvent, after); err != nil {
					return err
				}
			}
			if _, err := s.event(ctx, tx, fixtureTask, &run, "worker_usage", compareUsageFixture(1, 8, 2, 0.50, nil)); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO checks(task_id,run_id,criterion_id,state,receipt_id,attempt,product_id,base_commit,created_at)
			VALUES(?,?,'check','passed','check-receipt',1,?,?,3)`, fixtureTask, right, newProduct, base); err != nil {
			return err
		}
		if _, err := s.event(ctx, tx, fixtureTask, &right, "checks_finished", map[string]any{"attempt": 1, "passed": true, "product_id": newProduct}); err != nil {
			return err
		}
		_, err = s.event(ctx, tx, fixtureTask, &right, "acceptance_recorded", map[string]any{
			"receipt_id": "human-receipt", "product_id": newProduct, "base_commit": base,
			"acceptance": map[string]any{"criteria": []string{"manual"}, "disposition": "accepted", "run_id": right, "receipt_id": "human-receipt", "product_id": newProduct},
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	view, err := s.RunCompare(ctx, fixtureTask, ports.RunComparePair{LeftRunID: left, RightRunID: right})
	if err != nil {
		t.Fatal(err)
	}
	a, b := view.Left, view.Right
	if !a.CriteriaKnown || !b.CriteriaKnown || len(a.Criteria) != 2 || len(b.Criteria) != 2 {
		t.Fatalf("criteria missing from run with no checks: %+v / %+v", a, b)
	}
	for i, id := range []string{"check", "manual"} {
		if a.Criteria[i].CriterionID != id || a.Criteria[i].State != "pending" || a.Criteria[i].Receipt != nil ||
			b.Criteria[i].CriterionID != id || b.Criteria[i].State != "passed" || b.Criteria[i].Receipt == nil {
			t.Fatalf("criterion %s: %+v / %+v", id, a.Criteria[i], b.Criteria[i])
		}
	}
	if proof := b.Criteria[1].Receipt; proof.Source != ports.ProofHuman || proof.ReceiptID != "human-receipt" ||
		proof.Event == nil || !record.Equal(proof.Event.RunID, &right) {
		t.Fatalf("human acceptance receipt: %+v", proof)
	}
	if !record.Equal(a.ProductID, &oldProduct) || a.Commit != nil || !record.Equal(b.ProductID, &newProduct) {
		t.Fatalf("historical product and publication: %+v / %+v", a, b)
	}
	if a.DurationSeconds.Value != nil || !record.Equal(a.InputTokens.Value, new(int64(8))) ||
		!record.Equal(a.CostUSD.Value, new(0.50)) || a.CostUSD.Scope == "" || a.CostUSD.Scope != b.CostUSD.Scope {
		t.Fatalf("settled usage without end timestamp: %+v / %+v", a, b)
	}
	view, err = s.RunCompare(ctx, fixtureTask, ports.RunComparePair{})
	if err != nil || view.Right.RunID != running || view.Right.DurationSeconds.Value != nil ||
		!record.Equal(view.Right.InputTokens.Value, new(int64(8))) || !record.Equal(view.Right.CostUSD.Value, new(0.50)) ||
		view.Right.CostUSD.Scope != a.CostUSD.Scope || !view.Right.CostUSD.Partial || a.CostUSD.Partial {
		t.Fatalf("running repair usage: %+v (%v)", view.Right, err)
	}
}

func TestRunCompareKeepsChangedSnapshotCheckSeparateFromCriterion(t *testing.T) {
	s, ctx, _ := fixtureLocal(t)
	left := ports.RunID("run-00000000000000000000000000000001")
	right := ports.RunID("run-00000000000000000000000000000002")
	leftProduct := ports.ProductID("product-" + strings.Repeat("a", 64))
	rightProduct := ports.ProductID("product-" + strings.Repeat("b", 64))
	base := ports.GitOID(strings.Repeat("c", 40))
	const spec = `{"worker_contract":{"acceptance":[{"id":"check","kind":"command"}]}}`
	var finished ports.EventRef
	if err := s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET spec_json=?,spec_sha256=?,base_commit=? WHERE id=?`, spec, record.Digest([]byte(spec)), base, fixtureTask); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO runs(id,task_id,kind,phase,outcome,created_at,settled_at)
			VALUES(?1,?3,'initial','settled','blocked',1,2), (?2,?3,'resume','settled','completed',3,4)`, left, right, fixtureTask); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO checks(task_id,run_id,criterion_id,state,receipt_id,attempt,product_id,base_commit,created_at)
			VALUES(?1,?2,'check','passed','changed-receipt',1,NULL,?4,2), (?1,?3,'check','passed','bound-receipt',1,?5,?4,4)`, fixtureTask, left, right, base, rightProduct); err != nil {
			return err
		}
		var err error
		finished, err = s.event(ctx, tx, fixtureTask, &left, "checks_finished", map[string]any{
			"attempt": 1, "passed": false, "product_id": leftProduct, "failure": ports.ErrProductChanged,
		})
		if err != nil {
			return err
		}
		_, err = s.event(ctx, tx, fixtureTask, &right, "checks_finished", map[string]any{"attempt": 1, "passed": true, "product_id": rightProduct})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	view, err := s.RunCompare(ctx, fixtureTask, ports.RunComparePair{LeftRunID: left, RightRunID: right})
	if err != nil {
		t.Fatal(err)
	}
	got := presentation.ProjectRunCompare(view)
	if !record.Equal(got.Left.ProductID, &leftProduct) || !record.Equal(got.Left.ChecksPassed, new(false)) ||
		!record.Equal(got.Left.ChecksFailure, new(ports.ErrProductChanged)) || !record.Equal(got.Left.ChecksEventID, &finished.ID) ||
		len(got.Left.Checks) != 1 || got.Left.Checks[0].State != "passed" || got.Left.Checks[0].Receipt["receipt_id"] != "changed-receipt" {
		t.Fatalf("observed outcome: %+v", got.Left)
	}
	if len(got.Criteria) != 1 || !record.Equal(got.Criteria[0].LeftState, new("pending")) || got.Criteria[0].LeftReceipt != nil ||
		!record.Equal(got.Criteria[0].RightState, new("passed")) || got.Criteria[0].Change != "improved" {
		t.Fatalf("criterion outcome: %+v", got.Criteria)
	}
	view, err = s.RunCompare(ctx, fixtureTask, ports.RunComparePair{LeftRunID: right, RightRunID: left})
	if err != nil {
		t.Fatal(err)
	}
	if got := presentation.ProjectRunCompare(view).Criteria; len(got) != 1 || got[0].Change != "regressed" {
		t.Fatalf("reversed comparison: %+v", got)
	}
}

func TestRunCompareRequiresRecordedCheckInputAndGenerationToMatch(t *testing.T) {
	input := record.Digest([]byte("frozen input"))
	for _, tc := range []struct {
		name         string
		revision     ports.Revision
		digest       ports.SHA256
		generation   ports.Generation
		withSnapshot bool
		wantState    string
	}{
		{"matching binding", 2, input, 4, true, "passed"},
		{"matching check dispatch without separate snapshot", 2, input, 4, false, "passed"},
		{"different revision", 1, input, 4, true, "pending"},
		{"different digest", 2, record.Digest([]byte("different input")), 4, true, "pending"},
		{"different generation", 2, input, 3, true, "pending"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, ctx, task := fixtureLocal(t)
			left := ports.RunID("run-00000000000000000000000000000001")
			right := ports.RunID("run-00000000000000000000000000000002")
			product := ports.ProductID("product-" + strings.Repeat("a", 64))
			const spec = `{"worker_contract":{"acceptance":[{"id":"check","kind":"command"}]}}`
			specSHA := record.Digest([]byte(spec))
			var dispatch ports.EventRef
			if err := s.write(ctx, func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, `UPDATE tasks SET spec_json=?,spec_sha256=? WHERE id=?`, spec, specSHA, fixtureTask); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO runs(id,task_id,kind,phase,outcome,created_at,settled_at)
					VALUES(?1,?3,'initial','settled','failed',1,2), (?2,?3,'recheck','settled','completed',3,4)`, left, right, fixtureTask); err != nil {
					return err
				}
				if _, err := s.event(ctx, tx, fixtureTask, &right, "run_prepared", map[string]any{"generation": 4}); err != nil {
					return err
				}
				if tc.withSnapshot {
					if _, err := s.event(ctx, tx, fixtureTask, &right, "task_input_snapshot", map[string]any{"revision": 2, "sha256": input}); err != nil {
						return err
					}
				}
				var err error
				dispatch, err = s.event(ctx, tx, fixtureTask, &right, "verification_dispatch_open", checkDispatch{
					Source: "checks", Attempt: 1, Product: &product, Base: task.Spec.Base, Input: tc.digest, Revision: &tc.revision,
					Binding: &checkBindingV1{Version: 1, Source: s.instance, Spec: specSHA, Generation: &tc.generation},
				})
				if err != nil {
					return err
				}
				var rowID int64
				if err := tx.QueryRowContext(ctx, `INSERT INTO checks(task_id,run_id,criterion_id,state,receipt_id,attempt,product_id,base_commit,created_at)
					VALUES(?,?,'check','passed','check-receipt',1,?,?,4) RETURNING id`, fixtureTask, right, product, task.Spec.Base).Scan(&rowID); err != nil {
					return err
				}
				if _, err := s.event(ctx, tx, fixtureTask, &right, "checks_finished", map[string]any{
					"attempt": 1, "passed": true, "product_id": product, "dispatch_id": dispatch.ID,
					"check_row_ids": []int64{rowID}, "input_revision": tc.revision, "input_sha256": tc.digest,
				}); err != nil {
					return err
				}
				_, err = s.event(ctx, tx, fixtureTask, &right, "verification_dispatch_open", map[string]any{
					"source": "reviewer", "attempt": 1, "product_id": product, "input_sha256": tc.digest,
				})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			view, err := s.RunCompare(ctx, fixtureTask, ports.RunComparePair{LeftRunID: left, RightRunID: right})
			if err != nil {
				t.Fatal(err)
			}
			side := view.Right
			if !record.Equal(side.InputRevision, new(ports.Revision(2))) || !record.Equal(side.InputSHA256, &input) ||
				len(side.Checks) != 1 || side.Checks[0].State != "passed" {
				t.Fatalf("frozen input or observed check missing: %+v", side)
			}
			proof := side.Checks[0].Receipt
			if proof.ReceiptID != "check-receipt" || proof.Event == nil || proof.Event.ID != dispatch.ID ||
				proof.Binding.Input == nil || proof.Binding.Input.Revision != tc.revision || proof.Binding.Input.Digest != tc.digest ||
				!record.Equal(proof.Binding.Generation, &tc.generation) {
				t.Fatalf("dispatch-linked check: %+v", proof)
			}
			if !side.CriteriaKnown || len(side.Criteria) != 1 || side.Criteria[0].State != tc.wantState ||
				(side.Criteria[0].Receipt != nil) != (tc.wantState == "passed") {
				t.Fatalf("criterion state for %s: %+v", tc.name, side.Criteria)
			}
		})
	}
}

func TestRunCompareLeavesChecksWithUnboundBasesPending(t *testing.T) {
	s, ctx, _ := fixtureLocal(t)
	left := ports.RunID("run-00000000000000000000000000000001")
	right := ports.RunID("run-00000000000000000000000000000002")
	product := ports.ProductID("product-" + strings.Repeat("a", 64))
	wrongBase := ports.GitOID(strings.Repeat("b", 40))
	const spec = `{"worker_contract":{"acceptance":[{"id":"mismatched","kind":"command"},{"id":"missing","kind":"command"}]}}`
	if err := s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET spec_json=?,spec_sha256=? WHERE id=?`, spec, record.Digest([]byte(spec)), fixtureTask); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO runs(id,task_id,kind,phase,outcome,created_at,settled_at)
			VALUES(?1,?3,'initial','settled','failed',1,2), (?2,?3,'resume','settled','completed',3,4)`, left, right, fixtureTask); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO checks(task_id,run_id,criterion_id,state,receipt_id,attempt,product_id,base_commit,created_at)
			VALUES(?1,?2,'mismatched','passed','wrong-base-receipt',1,?3,?4,4),
				(?1,?2,'missing','passed','no-base-receipt',1,?3,NULL,4)`, fixtureTask, right, product, wrongBase); err != nil {
			return err
		}
		_, err := s.event(ctx, tx, fixtureTask, &right, "checks_finished", map[string]any{"attempt": 1, "passed": true, "product_id": product})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	view, err := s.RunCompare(ctx, fixtureTask, ports.RunComparePair{LeftRunID: left, RightRunID: right})
	if err != nil {
		t.Fatal(err)
	}
	side := view.Right
	if len(side.Checks) != 2 || side.Checks[0].State != "passed" || side.Checks[0].Receipt.ReceiptID != "wrong-base-receipt" ||
		!record.Equal(side.Checks[0].Receipt.Binding.Base, &wrongBase) || side.Checks[1].State != "passed" ||
		side.Checks[1].Receipt.ReceiptID != "no-base-receipt" || side.Checks[1].Receipt.Binding.Base != nil {
		t.Fatalf("observed checks: %+v", side.Checks)
	}
	if len(side.Criteria) != 2 {
		t.Fatalf("criteria: %+v", side.Criteria)
	}
	for i, id := range []string{"mismatched", "missing"} {
		row := side.Criteria[i]
		if row.CriterionID != id || row.State != "pending" || row.Receipt != nil {
			t.Fatalf("criterion %s: %+v", id, row)
		}
	}
}

func TestRunComparePreservesLegacyChecksWithoutAttributingAnAttempt(t *testing.T) {
	s, ctx, task := fixtureLocal(t)
	left := ports.RunID("run-00000000000000000000000000000001")
	right := ports.RunID("run-00000000000000000000000000000002")
	product := ports.ProductID("product-" + strings.Repeat("a", 64))
	const spec = `{"worker_contract":{"acceptance":[{"id":"check","kind":"command"},{"id":"legacy","kind":"command"}]}}`
	if err := s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET spec_json=?,spec_sha256=? WHERE id=?`, spec, record.Digest([]byte(spec)), fixtureTask); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO runs(id,task_id,kind,phase,outcome,created_at,settled_at)
			VALUES(?1,?3,'initial','settled','failed',1,2), (?2,?3,'resume','settled','completed',3,4)`, left, right, fixtureTask); err != nil {
			return err
		}
		// Model check rows after a migration that added a nullable attempt column.
		if _, err := tx.ExecContext(ctx, `INSERT INTO checks(task_id,run_id,criterion_id,state,receipt_id,attempt,product_id,base_commit,created_at)
			VALUES(?1,?2,'check','passed','attempt-receipt',1,?3,?4,4),
				(?1,?2,'check','failed','legacy-duplicate',NULL,?3,?4,4),
				(?1,?2,'legacy','passed','legacy-receipt',NULL,?3,?4,4)`, fixtureTask, right, product, task.Spec.Base); err != nil {
			return err
		}
		if _, err := s.event(ctx, tx, fixtureTask, &right, "worker_dispatch_open", map[string]any{"attempt": 1}); err != nil {
			return err
		}
		_, err := s.event(ctx, tx, fixtureTask, &right, "checks_finished", map[string]any{"attempt": 1, "passed": true, "product_id": product})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	view, err := s.RunCompare(ctx, fixtureTask, ports.RunComparePair{LeftRunID: left, RightRunID: right})
	if err != nil {
		t.Fatal(err)
	}
	side := view.Right
	if len(side.Checks) != 3 || !record.Equal(side.Checks[0].Receipt.Binding.Attempt, new(ports.Attempt(1))) ||
		side.Checks[1].Receipt.ReceiptID != "legacy-duplicate" || side.Checks[1].Receipt.Binding.Attempt != nil ||
		side.Checks[2].Receipt.ReceiptID != "legacy-receipt" || side.Checks[2].Receipt.Binding.Attempt != nil {
		t.Fatalf("run and attempt observations: %+v", side.Checks)
	}
	projected := presentation.ProjectRunCompare(view).Right.Checks[2].Receipt
	if projected["receipt_id"] != "legacy-receipt" || projected["attempt"] != nil {
		t.Fatalf("legacy receipt projection: %+v", projected)
	}
	if len(side.Criteria) != 2 || side.Criteria[0].State != "passed" || side.Criteria[0].Receipt == nil ||
		side.Criteria[0].Receipt.ReceiptID != "attempt-receipt" || side.Criteria[1].State != "pending" || side.Criteria[1].Receipt != nil {
		t.Fatalf("criteria: %+v", side.Criteria)
	}
}

func TestRunCompareKeepsAttemptlessCompletionSeparateFromNewDispatch(t *testing.T) {
	s, ctx, _ := fixtureLocal(t)
	left := ports.RunID("run-00000000000000000000000000000001")
	right := ports.RunID("run-00000000000000000000000000000002")
	product := ports.ProductID("product-" + strings.Repeat("a", 64))
	input := record.Digest([]byte("legacy completion input"))
	var legacy ports.EventRef
	if err := s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO runs(id,task_id,kind,phase,outcome,created_at,settled_at)
			VALUES(?1,?3,'initial','settled','failed',1,2), (?2,?3,'resume','running',NULL,3,NULL)`, left, right, fixtureTask); err != nil {
			return err
		}
		detail := map[string]any{"passed": true, "product_id": product, "input_revision": 1, "input_sha256": input}
		var err error
		legacy, err = s.event(ctx, tx, fixtureTask, &left, "checks_finished", detail)
		if err != nil {
			return err
		}
		if _, err := s.event(ctx, tx, fixtureTask, &right, "checks_finished", detail); err != nil {
			return err
		}
		_, err = s.event(ctx, tx, fixtureTask, &right, "worker_dispatch_open", map[string]any{"attempt": 2})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	view, err := s.RunCompare(ctx, fixtureTask, ports.RunComparePair{LeftRunID: left, RightRunID: right})
	if err != nil {
		t.Fatal(err)
	}
	if !record.Equal(view.Left.ChecksEventID, &legacy.ID) || !record.Equal(view.Left.ChecksPassed, new(true)) ||
		!record.Equal(view.Left.ProductID, &product) || !record.Equal(view.Left.InputSHA256, &input) {
		t.Fatalf("legacy run completion: %+v", view.Left)
	}
	if view.Right.ChecksEventID != nil || view.Right.ChecksPassed != nil || view.Right.ProductID != nil ||
		view.Right.InputRevision != nil || view.Right.InputSHA256 != nil {
		t.Fatalf("new attempt inherited legacy completion evidence: %+v", view.Right)
	}
}

func TestRunCompareSelectsHistoricalWorkerStartOverPriorPass(t *testing.T) {
	s, ctx, task := fixtureLocal(t)
	left := ports.RunID("run-00000000000000000000000000000001")
	right := ports.RunID("run-00000000000000000000000000000002")
	product := ports.ProductID("product-" + strings.Repeat("a", 64))
	const spec = `{"worker_contract":{"acceptance":[{"id":"check","kind":"command"}]}}`
	if err := s.write(ctx, func(tx *sql.Tx) error {
		retained, err := record.JSON(map[string]any{"run_id": right, "product_id": product, "attempt": 1})
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET spec_json=?,spec_sha256=?,product_json=? WHERE id=?`,
			spec, record.Digest([]byte(spec)), retained, fixtureTask); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO runs(id,task_id,kind,phase,outcome,created_at,settled_at)
			VALUES(?1,?3,'initial','settled','failed',1,2), (?2,?3,'resume','running',NULL,3,NULL)`, left, right, fixtureTask); err != nil {
			return err
		}
		dispatch, err := s.event(ctx, tx, fixtureTask, &right, "worker_dispatch_open", map[string]any{"attempt": 1})
		if err != nil {
			return err
		}
		after := ports.AttemptBoundary{
			AttemptIdentity: ports.AttemptIdentity{Task: fixtureTask, AttemptSelector: ports.AttemptSelector{Run: right, Attempt: 1}},
			Dispatch:        dispatch.ID,
			Snapshot: &ports.AttemptSnapshot{Base: task.Spec.Base, Head: ports.GitOID(strings.Repeat("b", 40)),
				Tree: ports.GitOID(strings.Repeat("c", 40)), Product: product},
		}
		if _, err := s.event(ctx, tx, fixtureTask, &right, ports.AttemptAfterEvent, after); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO checks(task_id,run_id,criterion_id,state,receipt_id,attempt,product_id,base_commit,created_at)
			VALUES(?,?,'check','passed','attempt-one-receipt',1,?,?,4)`, fixtureTask, right, product, task.Spec.Base); err != nil {
			return err
		}
		if _, err := s.event(ctx, tx, fixtureTask, &right, "checks_finished", map[string]any{
			"attempt": 1, "passed": true, "product_id": product,
		}); err != nil {
			return err
		}
		_, err = s.event(ctx, tx, fixtureTask, &right, "worker_started", map[string]any{"attempt": "2"})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	pair := ports.RunComparePair{LeftRunID: left, RightRunID: right}
	view, err := s.RunCompare(ctx, fixtureTask, pair)
	if err != nil {
		t.Fatal(err)
	}
	if prior := view.Right; !record.Equal(prior.ProductID, &product) || !record.Equal(prior.ChecksPassed, new(true)) ||
		len(prior.Criteria) != 1 || prior.Criteria[0].State != "passed" || prior.Criteria[0].Receipt == nil {
		t.Fatalf("passing first attempt: %+v", prior)
	}
	if err := s.write(ctx, func(tx *sql.Tx) error {
		_, err := s.event(ctx, tx, fixtureTask, &right, "worker_started", map[string]any{"attempt": 2})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	view, err = s.RunCompare(ctx, fixtureTask, pair)
	if err != nil {
		t.Fatal(err)
	}
	if current := view.Right; current.ProductID != nil || current.ChecksPassed != nil || current.ChecksEventID != nil || len(current.Checks) != 0 ||
		len(current.Criteria) != 1 || current.Criteria[0].State != "pending" || current.Criteria[0].Receipt != nil {
		t.Fatalf("worker start carried evidence from the previous attempt: %+v", current)
	}
}

func TestRunCompareKeepsManualCriteriaPendingForAdvisoryCompletions(t *testing.T) {
	for _, historical := range []bool{false, true} {
		name := "active_task_reason"
		if historical {
			name = "historical_run_reason"
		}
		t.Run(name, func(t *testing.T) {
			s, ctx, task := fixtureLocal(t)
			left := ports.RunID("run-00000000000000000000000000000001")
			right := ports.RunID("run-00000000000000000000000000000002")
			product := ports.ProductID("product-" + strings.Repeat("a", 64))
			const spec = `{"worker_contract":{"acceptance":[{"id":"manual","kind":"manual"}]}}`
			if err := s.write(ctx, func(tx *sql.Tx) error {
				retained, err := record.JSON(map[string]any{"run_id": left, "product_id": product, "base": task.Spec.Base})
				if err != nil {
					return err
				}
				active := left
				var taskReason, runReason any = "CHECKS_FAILED", nil
				if historical {
					active, taskReason, runReason = right, nil, "CHECKS_FAILED"
				}
				if _, err := tx.ExecContext(ctx, `UPDATE tasks SET spec_json=?,spec_sha256=?,product_json=?,status='completed',
					reason=?,active_run_id=? WHERE id=?`, spec, record.Digest([]byte(spec)), retained, taskReason, active, fixtureTask); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO runs(id,task_id,kind,phase,outcome,error_code,created_at,settled_at)
					VALUES(?1,?3,'initial','settled','completed',?4,1,2), (?2,?3,'recheck','settled','completed',NULL,3,4)`, left, right, fixtureTask, runReason); err != nil {
					return err
				}
				if _, err := s.event(ctx, tx, fixtureTask, &right, "checks_finished", map[string]any{"attempt": 1, "passed": true, "product_id": product}); err != nil {
					return err
				}
				for _, run := range []ports.RunID{left, right} {
					if _, err := s.event(ctx, tx, fixtureTask, &run, "acceptance_recorded", map[string]any{
						"receipt_id": "receipt-" + string(run), "product_id": product, "base_commit": task.Spec.Base,
						"criteria": []string{"manual"}, "run_id": run, "disposition": "accepted",
					}); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			view, err := s.RunCompare(ctx, fixtureTask, ports.RunComparePair{LeftRunID: left, RightRunID: right})
			if err != nil {
				t.Fatal(err)
			}
			got := presentation.ProjectRunCompare(view)
			if !record.Equal(got.Left.ProductID, &product) || len(got.Criteria) != 1 ||
				!record.Equal(got.Criteria[0].LeftState, new("pending")) || got.Criteria[0].LeftReceipt != nil ||
				!record.Equal(got.Criteria[0].RightState, new("passed")) || got.Criteria[0].RightReceipt["receipt_id"] != "receipt-"+string(right) {
				t.Fatalf("manual evidence: %+v", got)
			}
		})
	}
}

func TestRunComparePreservesAdvisoryCompletionAfterRecheckBecomesActive(t *testing.T) {
	s, ctx, task := fixtureLocal(t)
	failed := ports.RunID("run-00000000000000000000000000000001")
	advisory := ports.RunID("run-00000000000000000000000000000002")
	recheck := ports.RunID("run-00000000000000000000000000000003")
	product := ports.ProductID("product-" + strings.Repeat("a", 64))
	const spec = `{"worker_contract":{"acceptance":[{"id":"manual","kind":"manual"}]}}`
	var finished ports.EventRef
	if err := s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO runs(id,task_id,kind,phase,outcome,created_at,settled_at)
			VALUES(?1,?3,'initial','settled','failed',1,2), (?2,?3,'resume','settled','completed',3,4)`, failed, advisory, fixtureTask); err != nil {
			return err
		}
		retained, err := record.JSON(map[string]any{"run_id": advisory, "product_id": product, "base": task.Spec.Base})
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET spec_json=?,spec_sha256=?,product_json=?,status='completed',
			reason='CHECKS_FAILED',active_run_id=? WHERE id=?`, spec, record.Digest([]byte(spec)), retained, advisory, fixtureTask); err != nil {
			return err
		}
		finished, err = s.event(ctx, tx, fixtureTask, &advisory, "checks_finished", map[string]any{"passed": false, "product_id": product})
		if err != nil {
			return err
		}
		_, err = s.event(ctx, tx, fixtureTask, &advisory, "acceptance_recorded", map[string]any{
			"receipt_id": "legacy-manual-receipt", "product_id": product, "base_commit": task.Spec.Base,
			"criteria": []string{"manual"}, "run_id": advisory, "disposition": "accepted",
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	assertAdvisory := func(stage string) {
		t.Helper()
		view, err := s.RunCompare(ctx, fixtureTask, ports.RunComparePair{LeftRunID: failed, RightRunID: advisory})
		if err != nil {
			t.Fatal(err)
		}
		side := view.Right
		if !record.Equal(side.ProductID, &product) || !record.Equal(side.ChecksEventID, &finished.ID) ||
			!record.Equal(side.ChecksPassed, new(false)) || len(side.Criteria) != 1 ||
			side.Criteria[0].CriterionID != "manual" || side.Criteria[0].State != "pending" || side.Criteria[0].Receipt != nil {
			t.Fatalf("%s: %+v", stage, side)
		}
	}
	assertAdvisory("before recheck")
	if err := s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO runs(id,task_id,kind,phase,created_at) VALUES(?,?,'recheck','running',5)`,
			recheck, fixtureTask); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE tasks SET status='running',reason=NULL,active_run_id=? WHERE id=?`, recheck, fixtureTask)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	assertAdvisory("after recheck")
}

func TestRunCompareShowsProductFromOpenVerificationOnlyDispatch(t *testing.T) {
	product := ports.ProductID("product-" + strings.Repeat("a", 64))
	priorProduct := ports.ProductID("product-" + strings.Repeat("b", 64))
	for _, tc := range []struct {
		name             string
		kind             ports.RunKind
		verificationOnly bool
		priorCompletion  bool
		wantProduct      *ports.ProductID
	}{
		{"recheck", ports.RunRecheck, false, false, &product},
		{"final initial", ports.RunInitial, true, true, &product},
		{"final resume", ports.RunResume, true, true, &product},
		{"worker resume", ports.RunResume, false, true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, ctx, task := fixtureLocal(t)
			left := ports.RunID("run-00000000000000000000000000000001")
			right := ports.RunID("run-00000000000000000000000000000002")
			if err := s.write(ctx, func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, `INSERT INTO runs(id,task_id,kind,phase,outcome,created_at,settled_at)
					VALUES(?1,?3,'initial','settled','failed',1,2), (?2,?3,?4,'running',NULL,3,NULL)`, left, right, fixtureTask, tc.kind); err != nil {
					return err
				}
				prep := ports.RunPreparation{Task: task.Summary.Task, RunID: right, Kind: tc.kind, VerificationOnly: tc.verificationOnly}
				if tc.verificationOnly {
					prep.Task.Kind = ports.FinalTask
				}
				if _, err := s.event(ctx, tx, fixtureTask, &right, "run_prepared", runLifecycleFacts(ctx, prep)); err != nil {
					return err
				}
				attempt := ports.Attempt(1)
				if tc.priorCompletion {
					if _, err := s.event(ctx, tx, fixtureTask, &right, "checks_finished", map[string]any{
						"attempt": 1, "product_id": priorProduct, "passed": true,
					}); err != nil {
						return err
					}
					attempt++
				}
				_, err := s.event(ctx, tx, fixtureTask, &right, "verification_dispatch_open", checkDispatch{
					Source: "checks", Attempt: attempt, Product: &product, Base: task.Spec.Base,
				})
				return err
			}); err != nil {
				t.Fatal(err)
			}

			view, err := s.RunCompare(ctx, fixtureTask, ports.RunComparePair{LeftRunID: left, RightRunID: right})
			if err != nil {
				t.Fatal(err)
			}
			projected := presentation.ProjectRunCompare(view)
			side := projected.Right
			if side.RunID != right || !record.Equal(side.ProductID, tc.wantProduct) || side.ChecksPassed != nil ||
				side.ChecksEventID != nil || side.ChecksFailure != nil || len(side.Checks) != 0 || projected.Changes.ChecksPassed != "unknown" {
				t.Fatalf("open verification comparison: %+v", projected)
			}
		})
	}
}

func TestRunCompareShowsProductFromVerificationOnlyGuardrail(t *testing.T) {
	s, ctx, _ := fixtureLocal(t)
	left := ports.RunID("run-00000000000000000000000000000001")
	right := ports.RunID("run-00000000000000000000000000000002")
	product := ports.ProductID("product-" + strings.Repeat("a", 64))
	otherProduct := ports.ProductID("product-" + strings.Repeat("b", 64))
	inputSHA := record.Digest([]byte("recheck input"))
	if err := s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO runs(id,task_id,kind,phase,outcome,created_at,settled_at)
			VALUES(?1,?3,'initial','settled','failed',1,2), (?2,?3,'recheck','settled','blocked',3,4)`, left, right, fixtureTask); err != nil {
			return err
		}
		if _, err := s.event(ctx, tx, fixtureTask, &right, "checks_finished", map[string]any{
			"attempt": 1, "product_id": otherProduct, "passed": true,
		}); err != nil {
			return err
		}
		for _, observation := range []struct {
			run     ports.RunID
			attempt ports.Attempt
			product ports.ProductID
		}{
			{right, 2, product},
			{right, 1, otherProduct},
			{left, 2, otherProduct},
			{right, 2, ""},
		} {
			detail := map[string]any{"attempt": observation.attempt, "violations": []map[string]string{{"rule": "blocked_path", "path": "protected.go"}}}
			if observation.product != "" {
				detail["product_id"], detail["input_revision"], detail["input_sha256"] = observation.product, 2, inputSHA
			}
			if _, err := s.event(ctx, tx, fixtureTask, &observation.run, "guardrail_violation", detail); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	view, err := s.RunCompare(ctx, fixtureTask, ports.RunComparePair{LeftRunID: left, RightRunID: right})
	if err != nil {
		t.Fatal(err)
	}
	projected := presentation.ProjectRunCompare(view)
	side := projected.Right
	if !record.Equal(side.ProductID, &product) || !record.Equal(side.InputRevision, new(ports.Revision(2))) ||
		!record.Equal(side.InputSHA256, &inputSHA) || side.ChecksPassed != nil || side.ChecksEventID != nil ||
		side.ChecksFailure != nil || len(side.Checks) != 0 || projected.Changes.ChecksPassed != "unknown" {
		t.Fatalf("guardrail comparison: %+v", projected)
	}
}

func TestRunCompareRecoversPublishedCommitAfterRecheck(t *testing.T) {
	publishingRun := ports.RunID("run-00000000000000000000000000000001")
	recheck := ports.RunID("run-00000000000000000000000000000002")
	product := ports.ProductID("product-" + strings.Repeat("a", 64))
	otherProduct := ports.ProductID("product-" + strings.Repeat("b", 64))
	commit := ports.GitOID(strings.Repeat("c", 40))
	for _, tc := range []struct {
		name                     string
		retainedProduct, receipt ports.ProductID
		state                    string
		wantCommit               *ports.GitOID
		wantChange               string
	}{
		{"matching receipt", product, product, "completed", &commit, "unchanged"},
		{"unrelated receipt", product, otherProduct, "completed", nil, "unknown"},
		{"unrelated retained product", otherProduct, otherProduct, "completed", nil, "unknown"},
		{"incomplete receipt", product, product, "pending", nil, "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, ctx, task := fixtureLocal(t)
			if err := s.write(ctx, func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, `INSERT INTO runs(id,task_id,kind,phase,outcome,created_at,settled_at)
					VALUES(?1,?3,'initial','settled','completed',1,2), (?2,?3,'recheck','settled','completed',3,4)`,
					publishingRun, recheck, fixtureTask); err != nil {
					return err
				}
				for _, check := range []struct {
					run     ports.RunID
					attempt ports.Attempt
				}{{publishingRun, 2}, {recheck, 1}} {
					if _, err := s.event(ctx, tx, fixtureTask, &check.run, "checks_finished", map[string]any{
						"attempt": check.attempt, "passed": true, "product_id": product,
					}); err != nil {
						return err
					}
				}
				receipt := hostReceipt{
					State: "completed", Run: publishingRun, Verified: publishingRun,
					Spec: task.Spec.Digest, Base: task.Spec.Base, Product: product, Commit: commit, Published: &commit,
				}
				if _, err := s.event(ctx, tx, fixtureTask, &publishingRun, "host_git_finalization", receipt); err != nil {
					return err
				}
				receipt.State, receipt.Product = tc.state, tc.receipt
				doc, err := record.JSON(map[string]any{
					"run_id": publishingRun, "product_id": tc.retainedProduct, "attempt": 2,
					"base": task.Spec.Base, "host_finalization": receipt,
				})
				if err != nil {
					return err
				}
				// Recheck settlement changes the document's run and preserves the publication.
				_, err = tx.ExecContext(ctx, `UPDATE tasks SET active_run_id=?1,status='completed',
					product_json=json_set(?2,'$.run_id',?1) WHERE id=?3`, recheck, doc, fixtureTask)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			view, err := s.RunCompare(ctx, fixtureTask, ports.RunComparePair{LeftRunID: publishingRun, RightRunID: recheck})
			if err != nil {
				t.Fatal(err)
			}
			got := presentation.ProjectRunCompare(view)
			if !record.Equal(got.Left.ProductID, &product) || !record.Equal(got.Right.ProductID, &product) ||
				!record.Equal(got.Left.Commit, &commit) || !record.Equal(got.Right.Commit, tc.wantCommit) ||
				got.Changes.Commit != tc.wantChange {
				t.Fatalf("published product comparison: %+v", got)
			}
		})
	}
}

func TestRunCompareKeepsFinalizationRetryProductBeforePublication(t *testing.T) {
	s, ctx, task := fixtureLocal(t)
	producing := ports.RunID("run-00000000000000000000000000000001")
	firstRetry := ports.RunID("run-00000000000000000000000000000002")
	secondRetry := ports.RunID("run-00000000000000000000000000000003")
	product := ports.ProductID("product-" + strings.Repeat("a", 64))
	commit := ports.GitOID(strings.Repeat("b", 40))
	first := hostReceipt{State: "pending", Run: firstRetry, Verified: producing,
		Product: product, Commit: commit, Base: task.Spec.Base, Spec: task.Spec.Digest}
	if err := s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO runs(id,task_id,kind,phase,outcome,created_at,settled_at)
			VALUES(?1,?3,'initial','settled','blocked',1,2), (?2,?3,'host_finalize','settled','blocked',3,4)`,
			producing, firstRetry, fixtureTask); err != nil {
			return err
		}
		doc, err := record.JSON(map[string]any{
			"run_id": producing, "product_id": product, "base": task.Spec.Base, "host_finalization": first,
		})
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET active_run_id=?,status='blocked',product_json=? WHERE id=?`,
			firstRetry, doc, fixtureTask); err != nil {
			return err
		}
		_, err = s.event(ctx, tx, fixtureTask, &firstRetry, "host_git_finalization", first)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	pending, err := s.RunCompare(ctx, fixtureTask, ports.RunComparePair{LeftRunID: producing, RightRunID: firstRetry})
	if err != nil {
		t.Fatal(err)
	}
	if !record.Equal(pending.Right.ProductID, &product) || pending.Right.Commit != nil {
		t.Fatalf("pending finalization retry: %+v", pending.Right)
	}
	if err := s.write(ctx, func(tx *sql.Tx) error {
		first.State = "blocked"
		if _, err := s.event(ctx, tx, fixtureTask, &firstRetry, "host_git_finalization", first); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO runs(id,task_id,kind,phase,outcome,created_at,settled_at)
			VALUES(?,?,'host_finalize','settled','completed',5,6)`, secondRetry, fixtureTask); err != nil {
			return err
		}
		second := first
		second.State, second.Run, second.Published = "completed", secondRetry, &commit
		doc, err := record.JSON(second)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET active_run_id=?,status='completed',
			product_json=json_set(product_json,'$.host_finalization',json(?)) WHERE id=?`, secondRetry, doc, fixtureTask); err != nil {
			return err
		}
		_, err = s.event(ctx, tx, fixtureTask, &secondRetry, "host_git_finalization", second)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	view, err := s.RunCompare(ctx, fixtureTask, ports.RunComparePair{LeftRunID: firstRetry, RightRunID: secondRetry})
	if err != nil {
		t.Fatal(err)
	}
	got := presentation.ProjectRunCompare(view)
	if got.Left.State != "blocked" || got.Right.State != "completed" ||
		!record.Equal(got.Left.ProductID, &product) || !record.Equal(got.Right.ProductID, &product) || got.Changes.ProductID != "unchanged" ||
		got.Left.Commit != nil || !record.Equal(got.Right.Commit, &commit) || got.Changes.Commit != "unknown" {
		t.Fatalf("finalization retry comparison: %+v", got)
	}
}

func TestRunCompareRecoversCleanupRetainedCommitForBoundRun(t *testing.T) {
	s, ctx, task := fixtureLocal(t)
	oldRun := ports.RunID("run-00000000000000000000000000000001")
	cleanedRun := ports.RunID("run-00000000000000000000000000000002")
	product := ports.ProductID("product-" + strings.Repeat("a", 64))
	commit := ports.GitOID(strings.Repeat("b", 40))
	if err := s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO runs(id,task_id,kind,phase,outcome,created_at,settled_at)
			VALUES(?1,?3,'initial','settled','failed',1,2), (?2,?3,'resume','settled','completed',3,4)`,
			oldRun, cleanedRun, fixtureTask); err != nil {
			return err
		}
		if _, err := s.event(ctx, tx, fixtureTask, &oldRun, "checks_finished", map[string]any{
			"attempt": 1, "passed": false, "product_id": product,
		}); err != nil {
			return err
		}
		doc, err := record.JSON(map[string]any{
			"run_id": cleanedRun, "product_id": product, "base": task.Spec.Base, "retained_commit": commit,
		})
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE tasks SET active_run_id=?,status='completed',
			worktree_state='removed',product_json=? WHERE id=?`, cleanedRun, doc, fixtureTask)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	view, err := s.RunCompare(ctx, fixtureTask, ports.RunComparePair{LeftRunID: oldRun, RightRunID: cleanedRun})
	if err != nil {
		t.Fatal(err)
	}
	if !record.Equal(view.Left.ProductID, &product) || view.Left.Commit != nil ||
		!record.Equal(view.Right.ProductID, &product) || !record.Equal(view.Right.Commit, &commit) {
		t.Fatalf("retained product comparison: %+v", view)
	}
}

func TestRunCompareBindsLegacyChildProductToActiveRunAndWorktree(t *testing.T) {
	oldRun := ports.RunID("run-00000000000000000000000000000001")
	activeRun := ports.RunID("run-00000000000000000000000000000002")
	product := ports.ProductID("product-" + strings.Repeat("a", 64))
	commit := ports.GitOID(strings.Repeat("b", 40))
	inputSHA := record.Digest([]byte("fixture input"))
	const worktree = "/fixture/child"
	for _, tc := range []struct {
		name, origin, productWorktree string
		inputRun                      ports.RunID
		want                          bool
	}{
		{"matching child", "child_task", worktree, activeRun, true},
		{"different worktree", "child_task", "/fixture/different", activeRun, false},
		{"different run", "child_task", worktree, oldRun, false},
		{"standalone task", "codex", worktree, activeRun, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, ctx, task := fixtureLocal(t)
			if err := s.write(ctx, func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, `INSERT INTO runs(id,task_id,kind,phase,outcome,created_at,settled_at)
					VALUES(?1,?3,'initial','settled','failed',1,2), (?2,?3,'resume','settled','completed',3,4)`, oldRun, activeRun, fixtureTask); err != nil {
					return err
				}
				retained, err := record.JSON(map[string]any{
					"product_id": product, "base": task.Spec.Base, "commit": commit, "worktree": tc.productWorktree,
					"task_input": map[string]any{"run_id": tc.inputRun, "revision": 1, "sha256": inputSHA},
				})
				if err != nil {
					return err
				}
				_, err = tx.ExecContext(ctx, `UPDATE tasks SET origin_kind=?,worktree_path=?,worktree_state='present',
					product_json=?,active_run_id=?,status='completed' WHERE id=?`, tc.origin, worktree, retained, activeRun, fixtureTask)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			view, err := s.RunCompare(ctx, fixtureTask, ports.RunComparePair{LeftRunID: oldRun, RightRunID: activeRun})
			if err != nil {
				t.Fatal(err)
			}
			if view.Left.ProductID != nil || view.Left.Commit != nil || view.Left.InputRevision != nil || view.Left.InputSHA256 != nil {
				t.Fatalf("historical run claimed the retained product or input: %+v", view.Left)
			}
			if tc.want {
				if !record.Equal(view.Right.ProductID, &product) || !record.Equal(view.Right.Commit, &commit) ||
					!record.Equal(view.Right.InputRevision, new(ports.Revision(1))) || !record.Equal(view.Right.InputSHA256, &inputSHA) {
					t.Fatalf("active run lost its retained product or input: %+v", view.Right)
				}
			} else if view.Right.ProductID != nil || view.Right.Commit != nil || view.Right.InputRevision != nil || view.Right.InputSHA256 != nil {
				t.Fatalf("active run claimed an unbound product or input: %+v", view.Right)
			}
		})
	}
}

func TestRunCompareRequiresManualAcceptanceBase(t *testing.T) {
	s, ctx, task := fixtureLocal(t)
	left := ports.RunID("run-00000000000000000000000000000001")
	right := ports.RunID("run-00000000000000000000000000000002")
	product := ports.ProductID("product-" + strings.Repeat("a", 64))
	wrongBase := ports.GitOID(strings.Repeat("b", 40))
	const spec = `{"worker_contract":{"acceptance":[{"id":"matching","kind":"manual"},{"id":"mismatched","kind":"manual"},{"id":"missing","kind":"manual"}]}}`
	if err := s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET spec_json=?,spec_sha256=? WHERE id=?`, spec, record.Digest([]byte(spec)), fixtureTask); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO runs(id,task_id,kind,phase,outcome,created_at,settled_at)
			VALUES(?1,?3,'initial','settled','failed',1,2), (?2,?3,'resume','settled','completed',3,4)`, left, right, fixtureTask); err != nil {
			return err
		}
		if _, err := s.event(ctx, tx, fixtureTask, &right, "checks_finished", map[string]any{"attempt": 1, "passed": true, "product_id": product}); err != nil {
			return err
		}
		for id, base := range map[string]any{"matching": task.Spec.Base, "mismatched": wrongBase, "missing": nil} {
			detail := map[string]any{
				"receipt_id": "receipt-" + id, "product_id": product, "criteria": []string{id}, "run_id": right, "disposition": "accepted",
			}
			if base != nil {
				detail["base_commit"] = base
			}
			if _, err := s.event(ctx, tx, fixtureTask, &right, "acceptance_recorded", detail); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view, err := s.RunCompare(ctx, fixtureTask, ports.RunComparePair{LeftRunID: left, RightRunID: right})
	if err != nil {
		t.Fatal(err)
	}
	got := view.Right.Criteria
	if len(got) != 3 || got[0].CriterionID != "matching" || got[0].State != "passed" || got[0].Receipt == nil ||
		got[0].Receipt.ReceiptID != "receipt-matching" || got[1].CriterionID != "mismatched" || got[2].CriterionID != "missing" {
		t.Fatalf("manual acceptance criteria: %+v", got)
	}
	for _, row := range got[1:] {
		if row.State != "pending" || row.Receipt != nil {
			t.Fatalf("unbound acceptance: %+v", row)
		}
	}
}

func TestRunCompareSuppressesDeltasForDifferentPartialCoverage(t *testing.T) {
	s, ctx, _ := fixtureLocal(t)
	left := ports.RunID("run-00000000000000000000000000000001")
	right := ports.RunID("run-00000000000000000000000000000002")
	if err := s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO runs(id,task_id,kind,phase,outcome,created_at,settled_at)
			VALUES(?1,?3,'initial','settled','failed',1,2), (?2,?3,'resume','running',NULL,3,NULL)`, left, right, fixtureTask); err != nil {
			return err
		}
		for _, dispatch := range []struct {
			run     ports.RunID
			attempt int
		}{{left, 1}, {left, 2}, {right, 1}} {
			if _, err := s.event(ctx, tx, fixtureTask, &dispatch.run, "worker_dispatch_open", map[string]any{"attempt": dispatch.attempt}); err != nil {
				return err
			}
		}
		if _, err := s.event(ctx, tx, fixtureTask, &left, "worker_usage", compareUsageFixture(2, 8, 2, 0.50, nil)); err != nil {
			return err
		}
		_, err := s.event(ctx, tx, fixtureTask, &right, "worker_usage", compareUsageFixture(1, 12, 4, 0.75, nil))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	view, err := s.RunCompare(ctx, fixtureTask, ports.RunComparePair{})
	if err != nil {
		t.Fatal(err)
	}
	metrics := presentation.ProjectRunCompare(view).Metrics
	input, cost := metrics.InputTokens, metrics.CostUSD
	if !record.Equal(input.Left.Value, new(int64(8))) || !record.Equal(input.Right.Value, new(int64(12))) ||
		!input.Left.Partial || !input.Right.Partial || input.Left.Scope == "" || input.Left.Scope != input.Right.Scope ||
		input.Delta != nil || input.Comparability != "unknown" {
		t.Fatalf("partial token usage: %+v", input)
	}
	if !record.Equal(cost.Left.Value, new(0.50)) || !record.Equal(cost.Right.Value, new(0.75)) ||
		!cost.Left.Partial || !cost.Right.Partial || cost.Delta != nil || cost.Comparability != "unknown" {
		t.Fatalf("partial cost: %+v", cost)
	}
}

func TestRunCompareUsageIncludesHistoricalWorkerStarts(t *testing.T) {
	s, ctx, _ := fixtureLocal(t)
	left := ports.RunID("run-00000000000000000000000000000001")
	right := ports.RunID("run-00000000000000000000000000000002")
	if err := s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO runs(id,task_id,kind,phase,outcome,created_at,settled_at)
			VALUES(?1,?3,'initial','settled','failed',1,2), (?2,?3,'resume','settled','completed',3,4)`, left, right, fixtureTask); err != nil {
			return err
		}
		if _, err := s.event(ctx, tx, fixtureTask, &left, "worker_started", map[string]int{"attempt": 1}); err != nil {
			return err
		}
		for _, row := range []struct {
			run     ports.RunID
			attempt int
			input   int
			cost    float64
		}{{left, 2, 8, 0.50}, {right, 1, 12, 0.75}} {
			detail := map[string]int{"attempt": row.attempt}
			for _, kind := range []string{"worker_dispatch_open", "worker_started"} {
				if _, err := s.event(ctx, tx, fixtureTask, &row.run, kind, detail); err != nil {
					return err
				}
			}
			if _, err := s.event(ctx, tx, fixtureTask, &row.run, "worker_usage", compareUsageFixture(row.attempt, row.input, 2, row.cost, nil)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view, err := s.RunCompare(ctx, fixtureTask, ports.RunComparePair{})
	if err != nil {
		t.Fatal(err)
	}
	metrics := presentation.ProjectRunCompare(view).Metrics
	input, cost := metrics.InputTokens, metrics.CostUSD
	if !record.Equal(input.Left.Value, new(int64(8))) || !record.Equal(input.Right.Value, new(int64(12))) ||
		!input.Left.Partial || input.Right.Partial || input.Delta != nil || input.Comparability != "unknown" {
		t.Fatalf("token usage with an unmeasured historical attempt: %+v", input)
	}
	if !record.Equal(cost.Left.Value, new(0.50)) || !record.Equal(cost.Right.Value, new(0.75)) ||
		!cost.Left.Partial || cost.Right.Partial || cost.Delta != nil || cost.Comparability != "unknown" {
		t.Fatalf("cost with an unmeasured historical attempt: %+v", cost)
	}

	if err := s.write(ctx, func(tx *sql.Tx) error {
		_, err := s.event(ctx, tx, fixtureTask, &left, "worker_usage", compareUsageFixture(1, 2, 1, 0.125, nil))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	view, err = s.RunCompare(ctx, fixtureTask, ports.RunComparePair{})
	if err != nil {
		t.Fatal(err)
	}
	metrics = presentation.ProjectRunCompare(view).Metrics
	if input, cost := metrics.InputTokens, metrics.CostUSD; input.Left.Partial || cost.Left.Partial ||
		input.Comparability != "comparable" || !record.Equal(input.Delta, new(int64(2))) ||
		cost.Comparability != "comparable" || !record.Equal(cost.Delta, new(0.125)) {
		t.Fatalf("complete token and cost coverage: %+v / %+v", input, cost)
	}
}

func compareUsageFixture(attempt, input int, output, actual, estimated any) map[string]any {
	return map[string]any{"attempt": attempt, "input_tokens": input, "output_tokens": output,
		"provider": "codex", "source": "codex_exec", "scope": "invocation", "mode": "cumulative",
		"native_cost": actual, "currency": "USD", "estimated_cost": estimated, "estimated_currency": "USD"}
}
