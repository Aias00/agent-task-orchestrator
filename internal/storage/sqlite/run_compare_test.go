package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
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
			{&left, "host_git_finalization", hostReceipt{State: "blocked", Run: left, Verified: left, Product: oldProduct}},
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
		a.Commit != nil || !record.Equal(b.Commit, &newCommit) {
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
	laterRun := ports.RunID("run-00000000000000000000000000000003")
	product := ports.ProductID("product-" + strings.Repeat("a", 64))
	otherProduct := ports.ProductID("product-" + strings.Repeat("b", 64))
	commit := ports.GitOID(strings.Repeat("c", 40))
	for _, tc := range []struct {
		name, boundaryKind, fallbackField           string
		retainedProduct, receipt, completion        ports.ProductID
		receiptState, boundaryOutcome               string
		tied, late, retainedByLaterRun, want        bool
		ownedReceipt, pendingBeforeSettlement       bool
		productFromCheckRows, productFromCompletion bool
		staleCompletion, lateCompletion             bool
		lateOwnedState                              string
		lateOwnedNested                             bool
	}{
		{name: "publication before legacy settled_at", want: true},
		{name: "publication after legacy settled_at", late: true},
		{name: "owned publication before legacy settled_at", ownedReceipt: true, want: true},
		{name: "late owned completion cannot replace timely publication", ownedReceipt: true, lateOwnedState: "completed", want: true},
		{name: "late owned block cannot hide timely publication at settlement", ownedReceipt: true,
			boundaryKind: "run_settled", lateOwnedState: "blocked", want: true},
		{name: "late owned completion cannot replace inherited publication", boundaryKind: "recheck_completed", lateOwnedState: "completed", want: true},
		{name: "late owned completion in both sources cannot replace inherited publication", boundaryKind: "recheck_completed",
			lateOwnedState: "completed", lateOwnedNested: true, want: true},
		{name: "late owned pending cannot hide inherited publication", boundaryKind: "run_settled", lateOwnedState: "pending", want: true},
		{name: "late owned block cannot hide inherited publication", lateOwnedState: "blocked", want: true},
		{name: "owned publication after legacy settled_at", ownedReceipt: true, late: true, fallbackField: "retained_commit"},
		{name: "owned publication completes preliminary blocked settlement", ownedReceipt: true,
			pendingBeforeSettlement: true, boundaryKind: "run_settled", boundaryOutcome: "blocked", late: true, want: true},
		{name: "publication tied with legacy settlement precedes passing checks", tied: true, want: true},
		{name: "publication tied with legacy settlement follows passing checks", tied: true, late: true, fallbackField: "retained_commit"},
		{name: "historical legacy recheck after retained document moves", retainedByLaterRun: true, want: true},
		{name: "historical legacy recheck identifies product from its selected check rows", productFromCheckRows: true, retainedByLaterRun: true, want: true},
		{name: "late publication after retained document moves", late: true, retainedByLaterRun: true},
		{name: "unrelated retained receipt", receipt: otherProduct, late: true},
		{name: "unrelated retained product", retainedProduct: otherProduct, receipt: otherProduct, late: true},
		{name: "incomplete retained receipt", receiptState: "pending", late: true},
		{name: "publication before recheck completion", boundaryKind: "recheck_completed", want: true},
		{name: "publication after recheck completion", boundaryKind: "recheck_completed", late: true},
		{name: "historical recheck identifies product from its completion", boundaryKind: "recheck_completed", productFromCompletion: true, retainedByLaterRun: true, want: true},
		{name: "completion supplies identity but publication is late", boundaryKind: "recheck_completed", productFromCompletion: true, retainedByLaterRun: true, late: true},
		{name: "completion disagrees with checked product", boundaryKind: "recheck_completed", completion: otherProduct, retainedByLaterRun: true},
		{name: "publication before legacy settlement", boundaryKind: "run_settled", want: true},
		{name: "publication after legacy settlement", boundaryKind: "run_settled", late: true},
		{name: "legacy settlement ignores modern completion from before the selected checks", boundaryKind: "run_settled", staleCompletion: true, want: true},
		{name: "modern completion after legacy settlement cannot move the cutoff", boundaryKind: "run_settled", lateCompletion: true, late: true},
		{name: "unsuccessful legacy settlement cannot authorize publication", boundaryKind: "run_settled", boundaryOutcome: "blocked"},
		{name: "document commit cannot recover late publication", late: true, fallbackField: "commit"},
		{name: "cleanup cannot recover late publication", late: true, fallbackField: "retained_commit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, ctx, task := fixtureLocal(t)
			if err := s.write(ctx, func(tx *sql.Tx) error {
				publicationAt, checkedAt := 3, 5
				if tc.ownedReceipt {
					publicationAt, checkedAt = 5, 4
				}
				if tc.late {
					publicationAt = 7
				}
				if tc.tied {
					publicationAt, checkedAt = 6, 6
				}
				if tc.boundaryKind != "" {
					// The event sequence distinguishes receipts at the same timestamp.
					publicationAt = 6
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO runs(id,task_id,kind,phase,outcome,created_at,settled_at)
					VALUES(?1,?3,'initial','settled','completed',1,?4), (?2,?3,'recheck','settled','passed',4,6),
						(?5,?3,'recheck','settled','completed',8,9)`,
					publishingRun, recheck, fixtureTask, publicationAt, laterRun); err != nil {
					return err
				}
				recordEvent := func(run ports.RunID, kind string, at int, detail any) error {
					doc, err := record.JSON(detail)
					if err != nil {
						return err
					}
					_, err = tx.ExecContext(ctx, `INSERT INTO events(task_id,run_id,kind,detail_json,created_at) VALUES(?,?,?,?,?)`,
						fixtureTask, run, kind, doc, at)
					return err
				}
				if err := recordEvent(publishingRun, "checks_finished", 2, map[string]any{
					"attempt": 2, "passed": true, "product_id": product,
				}); err != nil {
					return err
				}
				receipt := hostReceipt{
					State: "completed", Run: publishingRun, Verified: publishingRun,
					Spec: task.Spec.Digest, Base: task.Spec.Base, Product: product, Commit: commit, Published: &commit,
				}
				if tc.ownedReceipt {
					receipt.Run, receipt.Verified = recheck, recheck
				}
				if !tc.late {
					if err := recordEvent(receipt.Run, "host_git_finalization", publicationAt, receipt); err != nil {
						return err
					}
				}
				completed := map[string]any{"passed": true, "checks_passed": true, "product_id": product}
				if tc.staleCompletion {
					if err := recordEvent(recheck, "recheck_completed", 4, completed); err != nil {
						return err
					}
				}
				finished := map[string]any{"attempt": 1, "passed": true, "product_id": product}
				if tc.productFromCompletion {
					delete(finished, "product_id")
				}
				if tc.productFromCheckRows {
					delete(finished, "product_id")
					finished["attempt"] = 2
					if _, err := tx.ExecContext(ctx, `INSERT INTO checks(task_id,run_id,criterion_id,state,receipt_id,attempt,product_id,base_commit,created_at)
						VALUES(?1,?2,'check','failed','previous-attempt',1,?3,?5,4),
							(?1,?2,'check','passed','selected-attempt',2,?4,?5,5)`,
						fixtureTask, recheck, otherProduct, product, task.Spec.Base); err != nil {
						return err
					}
				}
				if err := recordEvent(recheck, "checks_finished", checkedAt, finished); err != nil {
					return err
				}
				if tc.pendingBeforeSettlement {
					pending := receipt
					pending.State, pending.Published = "pending", nil
					if err := recordEvent(recheck, "host_git_finalization", 5, pending); err != nil {
						return err
					}
				}
				if tc.boundaryKind != "" {
					detail := map[string]any{"outcome": "completed"}
					if tc.boundaryOutcome != "" {
						detail["outcome"] = tc.boundaryOutcome
					}
					if tc.boundaryKind == "recheck_completed" {
						detail = completed
						if tc.completion != "" {
							detail["product_id"] = tc.completion
						}
					}
					if err := recordEvent(recheck, tc.boundaryKind, 6, detail); err != nil {
						return err
					}
				}
				if tc.late {
					if err := recordEvent(receipt.Run, "host_git_finalization", publicationAt, receipt); err != nil {
						return err
					}
				}
				if tc.lateCompletion {
					if err := recordEvent(recheck, "recheck_completed", 7, completed); err != nil {
						return err
					}
				}
				if tc.receipt != "" {
					receipt.Product = tc.receipt
				}
				if tc.receiptState != "" {
					receipt.State, receipt.Published = tc.receiptState, nil
				}
				retainedRun, retainedProduct := recheck, product
				if tc.retainedByLaterRun {
					retainedRun = laterRun
				}
				if tc.retainedProduct != "" {
					retainedProduct = tc.retainedProduct
				}
				fields := map[string]any{
					"run_id": retainedRun, "product_id": retainedProduct, "attempt": 2, "base": task.Spec.Base,
				}
				if tc.fallbackField == "" {
					fields["host_finalization"] = receipt
				} else {
					fields[tc.fallbackField] = commit
				}
				doc, err := record.JSON(fields)
				if err != nil {
					return err
				}
				_, err = tx.ExecContext(ctx, `UPDATE tasks SET active_run_id=?,status='completed',
					product_json=? WHERE id=?`, retainedRun, doc, fixtureTask)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			var wantCommit *ports.GitOID
			wantProducerCommit := &commit
			wantChange := "unknown"
			if tc.want {
				wantCommit, wantChange = &commit, "unchanged"
			}
			if tc.ownedReceipt || tc.late {
				// Inherited receipts written after the recheck starts are also
				// outside the publishing run's own event window.
				wantProducerCommit, wantChange = nil, "unknown"
			}
			assertComparison := func() {
				t.Helper()
				view, err := s.RunCompare(ctx, fixtureTask, ports.RunComparePair{LeftRunID: publishingRun, RightRunID: recheck})
				if err != nil {
					t.Fatal(err)
				}
				got := presentation.ProjectRunCompare(view)
				if !record.Equal(got.Left.ProductID, &product) || !record.Equal(got.Right.ProductID, &product) ||
					!record.Equal(got.Left.Commit, wantProducerCommit) || !record.Equal(got.Right.Commit, wantCommit) ||
					got.Changes.Commit != wantChange {
					t.Fatalf("published product comparison: %+v", got)
				}
			}
			assertComparison()
			if tc.lateOwnedState != "" {
				late := hostReceipt{State: tc.lateOwnedState, Run: recheck, Verified: recheck,
					Spec: task.Spec.Digest, Base: task.Spec.Base, Product: product, Commit: ports.GitOID(strings.Repeat("d", 40))}
				if late.State == "completed" {
					late.Published = &late.Commit
				}
				if err := s.write(ctx, func(tx *sql.Tx) error {
					doc, err := record.JSON(late)
					if err != nil {
						return err
					}
					_, err = tx.ExecContext(ctx, `INSERT INTO events(task_id,run_id,kind,detail_json,created_at)
						VALUES(?,?,'host_git_finalization',?,7)`, fixtureTask, recheck, doc)
					if err == nil && tc.lateOwnedNested {
						_, err = tx.ExecContext(ctx, `UPDATE tasks SET product_json=json_set(product_json,'$.host_finalization',json(?))
							WHERE id=?`, doc, fixtureTask)
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
				assertComparison()
			}
		})
	}
}

func TestRunCompareKeepsLegacyManualOnlyRechecksPublished(t *testing.T) {
	s, ctx, _ := fixtureLocal(t)
	producer := ports.RunID("run-00000000000000000000000000000001")
	first := ports.RunID("run-00000000000000000000000000000002")
	second := ports.RunID("run-00000000000000000000000000000003")
	product := ports.ProductID("product-" + strings.Repeat("a", 64))
	commit := ports.GitOID(strings.Repeat("c", 40))
	const spec = `{"worker_contract":{"commit_on_completion":true,"acceptance":[{"id":"manual","kind":"manual"}]}}`
	specSHA := record.Digest([]byte(spec))
	if err := s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO runs(id,task_id,kind,phase,outcome,created_at,settled_at)
			VALUES(?1,?4,'initial','settled','completed',1,8), (?2,?4,'recheck','settled','completed',11,16),
				(?3,?4,'recheck','settled','completed',21,26)`, producer, first, second, fixtureTask); err != nil {
			return err
		}
		event := func(run ports.RunID, kind string, at int, detail any) error {
			doc, err := record.JSON(detail)
			if err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `INSERT INTO events(task_id,run_id,kind,detail_json,created_at)
				VALUES(?,?,?,?,?)`, fixtureTask, run, kind, doc, at)
			return err
		}
		// Python _check_product, Store.save_checks and _recheck (1c6e711f).
		// Manual-only acceptance leaves no command rows. Only the check start
		// carries the attempt's product. Python settles the row before appending
		// recheck_completed and has no run_settled event for these runs.
		checks := func(run ports.RunID, at int) error {
			if err := event(run, "runtime_run_owner", at, map[string]any{"role": "executor"}); err != nil {
				return err
			}
			if err := event(run, "host_checks_started", at+1, map[string]any{
				"execution_location": "execution_host", "attempt": 1, "product_id": product, "criteria": []string{},
			}); err != nil {
				return err
			}
			if err := event(run, "verification_dispatch_open", at+2, map[string]any{
				"source": "host_checks", "execution": "unknown", "side_effects": "unknown",
			}); err != nil {
				return err
			}
			if err := event(run, "verification_dispatch_resolved", at+3, map[string]any{"source": "host_checks"}); err != nil {
				return err
			}
			return event(run, "checks_finished", at+4, map[string]any{
				"attempt": 1, "passed": true, "failed_criteria": []string{},
			})
		}
		if err := checks(producer, 1); err != nil {
			return err
		}
		// Store.finalize_host_git writes completion immediately after updating
		// settled_at. The retained receipt still names the producer after recheck.
		receipt := map[string]any{"state": "pending", "run_id": producer, "verified_run_id": producer,
			"spec_sha256": specSHA, "branch": "ato/fixture", "base_commit": strings.Repeat("b", 40), "product_id": product}
		if err := event(producer, "host_git_finalization", 6, receipt); err != nil {
			return err
		}
		receipt["candidate_commit"], receipt["tree"], receipt["changed"] = commit, strings.Repeat("d", 40), true
		if err := event(producer, "host_git_finalization", 7, receipt); err != nil {
			return err
		}
		receipt["state"], receipt["commit"] = "completed", commit
		if err := event(producer, "host_git_finalization", 9, receipt); err != nil {
			return err
		}
		for i, run := range []ports.RunID{first, second} {
			at := 11 + 10*i
			if err := checks(run, at); err != nil {
				return err
			}
			if err := event(run, "recheck_completed", at+6, map[string]any{
				"passed": true, "checks_only": true, "checks_passed": true,
			}); err != nil {
				return err
			}
		}
		// Python build_product does not put a run_id in the product document.
		doc, err := record.JSON(map[string]any{"product_id": product, "base": receipt["base_commit"],
			"branch": receipt["branch"], "worktree": "/fixture/checkout", "host_finalization": receipt})
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE tasks SET active_run_id=?,status='completed',
			spec_json=?,spec_sha256=?,product_json=? WHERE id=?`, second, spec, specSHA, doc, fixtureTask)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	assertComparison := func(left, right ports.RunID, leftProduct *ports.ProductID, leftCommit *ports.GitOID) {
		t.Helper()
		view, err := s.RunCompare(ctx, fixtureTask, ports.RunComparePair{LeftRunID: left, RightRunID: right})
		if err != nil {
			t.Fatal(err)
		}
		if len(view.Left.Checks) != 0 || len(view.Right.Checks) != 0 ||
			!record.Equal(view.Left.ProductID, leftProduct) || !record.Equal(view.Left.Commit, leftCommit) ||
			!record.Equal(view.Right.ProductID, &product) || !record.Equal(view.Right.Commit, &commit) {
			got, _ := record.JSON(view)
			t.Fatalf("legacy manual-only comparison: %s", got)
		}
	}
	assertComparison(producer, first, &product, &commit)
	assertComparison(first, second, &product, &commit)

	if err := s.write(ctx, func(tx *sql.Tx) error {
		return affectedRow(tx, ctx, ports.ErrInvalidEvidence, `DELETE FROM events
			WHERE task_id=? AND run_id=? AND kind='host_checks_started'`, fixtureTask, first)
	}); err != nil {
		t.Fatal(err)
	}
	assertComparison(first, second, nil, nil)
}

func TestRunComparePublicationOwnerWindow(t *testing.T) {
	const owner ports.RunID = "run-00000000000000000000000000000001"
	const successor ports.RunID = "run-00000000000000000000000000000002"
	product := ports.ProductID("product-" + strings.Repeat("a", 64))
	commit := ports.GitOID(strings.Repeat("b", 40))
	otherCommit := ports.GitOID(strings.Repeat("c", 40))
	for _, tc := range []struct {
		name, kind                        string
		preliminary, event, nested        bool
		lateCopy, reopen, legacySuccessor bool
		conflictingDispatch               bool
	}{
		{name: "producer event before the next run", kind: "initial", event: true},
		{name: "producer event first recorded after the next run", kind: "initial", lateCopy: true},
		{name: "retry receipt cannot be replayed through the nested copy", kind: "host_finalize", lateCopy: true},
		{name: "genuine nested producer receipt with a successful settlement", kind: "initial", nested: true},
		{name: "nested producer settlement precedes tied legacy recheck checks", kind: "initial", nested: true, legacySuccessor: true},
		{name: "recovery completion after a preliminary settlement", kind: "recheck", preliminary: true, event: true},
		{name: "earliest matching recovery completion without a preliminary settlement", kind: "recheck", event: true, reopen: true},
		{name: "genuine nested recovery without a preliminary settlement", kind: "recheck", nested: true},
		{name: "late recovery completion with a preliminary settlement", kind: "recheck", preliminary: true, lateCopy: true},
		{name: "late recovery completion without a preliminary settlement", kind: "recheck", lateCopy: true},
		{name: "conflicting check dispatch bars owned and inherited publication", kind: "initial", event: true, conflictingDispatch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, ctx, _ := fixtureLocal(t)
			// Both runs' events share a timestamp. Only their sequence establishes
			// whether the receipt was available when the next run began.
			event := func(tx *sql.Tx, run ports.RunID, kind string, detail any) error {
				doc, err := record.JSON(detail)
				if err != nil {
					return err
				}
				_, err = tx.ExecContext(ctx, `INSERT INTO events(task_id,run_id,kind,detail_json,created_at)
					VALUES(?,?,?,?,5)`, fixtureTask, run, kind, doc)
				return err
			}
			receipt := func(state string, oid ports.GitOID) hostReceipt {
				h := hostReceipt{Run: owner, Verified: owner, Product: product, State: state, Commit: oid}
				if state == "completed" {
					h.Published = &oid
				}
				return h
			}
			retain := func(tx *sql.Tx, h hostReceipt) error {
				doc, err := record.JSON(map[string]any{"run_id": successor, "product_id": product,
					"host_finalization": h, "commit": h.Commit, "retained_commit": h.Commit})
				if err != nil {
					return err
				}
				_, err = tx.ExecContext(ctx, `UPDATE tasks SET active_run_id=?,status='completed',product_json=? WHERE id=?`,
					successor, doc, fixtureTask)
				return err
			}
			if err := s.write(ctx, func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, `INSERT INTO runs(id,task_id,kind,phase,outcome,created_at,settled_at)
					VALUES(?1,?3,?4,'settled','completed',1,5),(?2,?3,'recheck','settled','completed',5,6)`,
					owner, successor, fixtureTask, tc.kind); err != nil {
					return err
				}
				checks := map[string]any{"attempt": 1, "passed": true, "product_id": product}
				if tc.conflictingDispatch {
					dispatch := map[string]any{"attempt": 1, "source": "checks", "product_id": "product-" + strings.Repeat("d", 64)}
					if err := event(tx, owner, "verification_dispatch_open", dispatch); err != nil {
						return err
					}
				}
				if err := event(tx, owner, "checks_finished", checks); err != nil {
					return err
				}
				if tc.kind != "initial" {
					if err := event(tx, owner, "host_git_finalization", receipt("pending", commit)); err != nil {
						return err
					}
				}
				if tc.preliminary {
					if err := event(tx, owner, "run_settled", map[string]string{"outcome": "blocked"}); err != nil {
						return err
					}
				}
				if tc.reopen {
					if err := event(tx, owner, "host_git_finalization", receipt("completed", otherCommit)); err != nil {
						return err
					}
				}
				if tc.event {
					if err := event(tx, owner, "host_git_finalization", receipt("completed", commit)); err != nil {
						return err
					}
				}
				if tc.reopen {
					if err := event(tx, owner, "host_git_finalization", receipt("pending", otherCommit)); err != nil {
						return err
					}
					if err := event(tx, owner, "host_git_finalization", receipt("completed", otherCommit)); err != nil {
						return err
					}
				}
				if tc.nested && tc.kind == "initial" {
					if err := event(tx, owner, "run_settled", map[string]string{"outcome": "completed"}); err != nil {
						return err
					}
				}
				if err := event(tx, successor, "checks_finished", checks); err != nil {
					return err
				}
				switch {
				case tc.legacySuccessor:
					if _, err := tx.ExecContext(ctx, `UPDATE runs SET settled_at=5 WHERE id=?`, successor); err != nil {
						return err
					}
				default:
					if err := event(tx, successor, "recheck_completed", checks); err != nil {
						return err
					}
				}
				if tc.kind == "recheck" && tc.nested {
					// With no completion event on the owner, its settled_at
					// must establish that the nested receipt precedes this recheck.
					if _, err := tx.ExecContext(ctx, `UPDATE events SET created_at=6
						WHERE task_id=? AND run_id=? AND kind='recheck_completed'`, fixtureTask, successor); err != nil {
						return err
					}
				}
				if tc.nested {
					return retain(tx, receipt("completed", commit))
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}

			assertComparison := func(t *testing.T) {
				t.Helper()
				var want *ports.GitOID
				if (tc.event || tc.nested) && !tc.conflictingDispatch {
					want = &commit
				}
				view, err := s.RunCompare(ctx, fixtureTask, ports.RunComparePair{LeftRunID: owner, RightRunID: successor})
				if err != nil {
					t.Fatal(err)
				}
				for _, side := range []ports.RunCompareSide{view.Left, view.Right} {
					if !record.Equal(side.ProductID, &product) || !record.Equal(side.Commit, want) {
						got, _ := record.JSON(presentation.ProjectRunCompare(view))
						t.Fatalf("unexpected publication for run %s: %s", side.RunID, got)
					}
				}
			}
			t.Run("before late events", assertComparison)
			if err := s.write(ctx, func(tx *sql.Tx) error {
				if err := event(tx, owner, "host_git_finalization", receipt("blocked", commit)); err != nil {
					return err
				}
				late := receipt("completed", otherCommit)
				if tc.lateCopy {
					late = receipt("completed", commit)
				}
				if err := event(tx, owner, "host_git_finalization", late); err != nil {
					return err
				}
				if !tc.nested {
					return retain(tx, late)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			t.Run("after late events", assertComparison)
		})
	}
}

func TestRunCompareKeepsBlockedProducerUnpublishedAfterRetry(t *testing.T) {
	for _, history := range []string{"completion event", "nested completion"} {
		t.Run(history, func(t *testing.T) {
			testRunCompareKeepsBlockedProducerUnpublishedAfterRetry(t, history == "nested completion")
		})
	}
}

func testRunCompareKeepsBlockedProducerUnpublishedAfterRetry(t *testing.T, nestedOnly bool) {
	t.Helper()
	f := newR2Fixture(t, true, nil)
	c, outcome := f.preparePublication(t, r2Run)
	conflict := ports.ErrHostGitConflict
	if err := f.FinishPublication(f.ctx, ports.GitPublication{
		Candidate: c, State: ports.EffectRejected, Reason: &conflict,
	}, outcome); err != nil {
		t.Fatal(err)
	}

	current := f.current(t)
	retry, err := f.PrepareRun(f.ctx, ports.RunPreparation{Task: current.Summary.Task, RunID: r2Next,
		Kind: ports.RunHostGit, Frozen: current.Spec, ExpectedRowRevision: current.Revision})
	if err != nil {
		t.Fatal(err)
	}
	c.Run, outcome.Run = retry.Binding, retry.Binding
	outcome.ExpectedRevision = f.current(t).Revision
	if _, err = f.PublishAndFinish(f.ctx, c, outcome, func(context.Context) (ports.GitPublication, error) {
		return ports.GitPublication{Candidate: c, State: ports.EffectApplied, RefHead: &c.Commit}, nil
	}); err != nil {
		t.Fatal(err)
	}

	assertComparison := func(t *testing.T) {
		t.Helper()
		view, err := f.RunCompare(f.ctx, fixtureTask, ports.RunComparePair{LeftRunID: r2Run, RightRunID: r2Next})
		if err != nil {
			t.Fatal(err)
		}
		got := presentation.ProjectRunCompare(view)
		if got.Left.State != "blocked" || got.Right.State != "completed" ||
			!record.Equal(got.Left.ProductID, &c.Product.ID) || !record.Equal(got.Right.ProductID, &c.Product.ID) ||
			got.Changes.ProductID != "unchanged" || got.Left.Commit != nil || !record.Equal(got.Right.Commit, &c.Commit) ||
			got.Changes.Commit != "unknown" {
			t.Fatalf("blocked producer and successful retry: %+v", got)
		}
	}
	t.Run("after retry", assertComparison)
	// Model a legacy store where only the retained receipt recorded completion.
	if nestedOnly {
		if err := f.write(f.ctx, func(tx *sql.Tx) error {
			return affectedRow(tx, f.ctx, ports.ErrInvalidEvidence, `DELETE FROM events
				WHERE task_id=? AND run_id=? AND kind='host_git_finalization'
					AND json_extract(detail_json,'$.state')='completed'`, fixtureTask, r2Next)
		}); err != nil {
			t.Fatal(err)
		}
		t.Run("after removing the completion event", assertComparison)
	}
	conflicting := ports.GitOID(strings.Repeat("d", 40))
	for _, tc := range []struct {
		name, state string
		owner       ports.RunID
	}{
		{"late retry pending", "pending", r2Next},
		{"late retry block", "blocked", r2Next},
		{"late retry completion", "completed", r2Next},
		{"late blocked producer completion", "completed", r2Run},
	} {
		t.Run(tc.name, func(t *testing.T) {
			late := hostReceipt{State: tc.state, Run: tc.owner, Verified: r2Run, Product: c.Product.ID, Commit: conflicting}
			if late.State == "completed" {
				late.Published = &conflicting
			}
			if err := f.write(f.ctx, func(tx *sql.Tx) error {
				_, err := f.event(f.ctx, tx, fixtureTask, &late.Run, "host_git_finalization", late)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			assertComparison(t)
		})
	}
	const firstRecheck ports.RunID = "run-00000000000000000000000000000003"
	const secondRecheck ports.RunID = "run-00000000000000000000000000000004"
	for _, run := range []ports.RunID{firstRecheck, secondRecheck} {
		set, checked := f.prepareRecheck(t, run, run == secondRecheck)
		if run == firstRecheck {
			f.approve(t, checked, set.ExpectedInputs.Digest)
		}
		if _, err := f.SettleRecheck(f.ctx, ports.RunOutcome{Run: f.run.Binding, State: "completed",
			Product: &checked, ExpectedInputs: set.ExpectedInputs, ExpectedRevision: f.current(t).Revision},
			func(context.Context) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	view, err := f.RunCompare(f.ctx, fixtureTask, ports.RunComparePair{LeftRunID: firstRecheck, RightRunID: secondRecheck})
	if err != nil {
		t.Fatal(err)
	}
	for _, side := range []ports.RunCompareSide{view.Left, view.Right} {
		if !record.Equal(side.ProductID, &c.Product.ID) || !record.Equal(side.Commit, &c.Commit) {
			t.Fatalf("recheck lost the retry's nested completion: %+v", side)
		}
	}
	if err := f.RecordRemoval(f.ctx, f.current(t), c.Commit); err != nil {
		t.Fatal(err)
	}
	t.Run("after cleanup", assertComparison)
}

func TestRunCompareProducerPublicationWithoutPreliminarySettlement(t *testing.T) {
	for _, kind := range []ports.RunKind{ports.RunInitial, ports.RunResume} {
		t.Run(string(kind), func(t *testing.T) {
			f := newR2Fixture(t, true, nil)
			producer := r2Run
			if kind == ports.RunResume {
				f.claim(t, r2Run)
				if _, err := f.SettleRun(f.ctx, ports.RunOutcome{Run: f.run.Binding, State: "blocked",
					ExpectedRevision: f.current(t).Revision}); err != nil {
					t.Fatal(err)
				}
				producer = r2Next
				current := f.current(t)
				if _, err := f.PrepareRun(f.ctx, ports.RunPreparation{Task: current.Summary.Task, RunID: producer,
					Kind: kind, Frozen: current.Spec, ExpectedRowRevision: current.Revision}); err != nil {
					t.Fatal(err)
				}
			}
			candidate, outcome := f.preparePublication(t, producer)
			if _, err := f.PublishAndFinish(f.ctx, candidate, outcome, func(context.Context) (ports.GitPublication, error) {
				return ports.GitPublication{Candidate: candidate, State: ports.EffectApplied, RefHead: &candidate.Commit}, nil
			}); err != nil {
				t.Fatal(err)
			}
			const recheck ports.RunID = "run-00000000000000000000000000000003"
			set, checked := f.prepareRecheck(t, recheck, false)
			f.approve(t, checked, set.ExpectedInputs.Digest)
			if _, err := f.SettleRecheck(f.ctx, ports.RunOutcome{Run: f.run.Binding, State: "completed",
				Product: &checked, ExpectedInputs: set.ExpectedInputs, ExpectedRevision: f.current(t).Revision},
				func(context.Context) error { return nil }); err != nil {
				t.Fatal(err)
			}
			assertComparison := func(want *ports.GitOID) {
				t.Helper()
				view, err := f.RunCompare(f.ctx, fixtureTask, ports.RunComparePair{LeftRunID: producer, RightRunID: recheck})
				if err != nil {
					t.Fatal(err)
				}
				for _, side := range []ports.RunCompareSide{view.Left, view.Right} {
					if side.State != "completed" || !record.Equal(side.ProductID, &candidate.Product.ID) || !record.Equal(side.Commit, want) {
						got, _ := record.JSON(side)
						t.Fatalf("run %s: want completed with product %s and published=%t, got %s", side.RunID, candidate.Product.ID, want != nil, got)
					}
				}
			}
			assertComparison(&candidate.Commit)

			const completion = `task_id=? AND run_id=? AND kind='host_git_finalization'
				AND json_extract(detail_json,'$.state')='completed'`
			// Model partial history by removing the preliminary settlement. The
			// publisher updates settled_at before recording the completed receipt.
			if err := f.write(f.ctx, func(tx *sql.Tx) error {
				if err := affectedRow(tx, f.ctx, ports.ErrInvalidEvidence, `DELETE FROM events
					WHERE task_id=? AND run_id=? AND kind='run_settled'`, fixtureTask, producer); err != nil {
					return err
				}
				return affectedRow(tx, f.ctx, ports.ErrInvalidEvidence, `UPDATE events SET created_at=(
					SELECT settled_at+0.001 FROM runs WHERE id=events.run_id) WHERE `+completion, fixtureTask, producer)
			}); err != nil {
				t.Fatal(err)
			}
			assertComparison(&candidate.Commit)

			// A copy appended after the recheck cannot stand in for the original
			// completion, even when their timestamps tie.
			if err := f.write(f.ctx, func(tx *sql.Tx) error {
				return affectedRow(tx, f.ctx, ports.ErrInvalidEvidence, `INSERT INTO events(task_id,run_id,kind,detail_json,created_at)
					SELECT task_id,run_id,kind,detail_json,created_at FROM events WHERE `+completion, fixtureTask, producer)
			}); err != nil {
				t.Fatal(err)
			}
			assertComparison(&candidate.Commit)
			if err := f.write(f.ctx, func(tx *sql.Tx) error {
				return affectedRow(tx, f.ctx, ports.ErrInvalidEvidence, `DELETE FROM events WHERE id=(SELECT min(id)
					FROM events WHERE `+completion+`)`, fixtureTask, producer)
			}); err != nil {
				t.Fatal(err)
			}
			assertComparison(nil)
		})
	}
}

func TestRunCompareRecoversVerificationRecheckNestedPublication(t *testing.T) {
	for _, tc := range []struct {
		name, eventHistory          string
		moveRetained, noPreliminary bool
	}{
		{name: "event and nested receipt"},
		{name: "nested receipt and pending candidate", eventHistory: "candidate"},
		{name: "nested receipt and candidate-less pending event", eventHistory: "opening"},
		{name: "nested receipt only", eventHistory: "none"},
		{name: "candidate-less history after retained receipt moves", eventHistory: "opening", moveRetained: true},
		{name: "completion event survives without a pending candidate", eventHistory: "completion"},
		{name: "completion event survives with only a pending candidate", eventHistory: "candidate-completion"},
		{name: "completion event survives without a pending candidate or preliminary settlement", eventHistory: "completion", noPreliminary: true},
		{name: "completion event survives with only a pending candidate and no preliminary settlement", eventHistory: "candidate-completion", noPreliminary: true},
		{name: "legacy recovery without a preliminary settlement", noPreliminary: true},
		{name: "legacy recovery with only nested completion", eventHistory: "candidate", noPreliminary: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testRunCompareVerificationRecoveryPublication(t, tc.eventHistory, tc.moveRetained, tc.noPreliminary)
		})
	}
}

func (f r2Fixture) removePendingPublicationEvent(t *testing.T, run ports.RunID, withCandidate bool) {
	t.Helper()
	if err := f.write(f.ctx, func(tx *sql.Tx) error {
		if err := affectedRow(tx, f.ctx, ports.ErrInvalidEvidence, `DELETE FROM events
			WHERE task_id=? AND run_id=? AND kind='host_git_finalization'
				AND json_extract(detail_json,'$.state')='pending'
				AND (json_extract(detail_json,'$.candidate_commit') IS NOT NULL)=?`, fixtureTask, run, withCandidate); err != nil {
			return err
		}
		// finishPublication settles the run before appending the receipt.
		return affectedRow(tx, f.ctx, ports.ErrInvalidEvidence, `UPDATE events SET created_at=(
			SELECT settled_at+0.001 FROM runs WHERE id=events.run_id)
			WHERE task_id=? AND run_id=? AND kind='host_git_finalization'
				AND json_extract(detail_json,'$.state')='completed'`, fixtureTask, run)
	}); err != nil {
		t.Fatal(err)
	}
}

func testRunCompareVerificationRecoveryPublication(t *testing.T, eventHistory string, moveRetained, noPreliminary bool) {
	t.Helper()
	f := newR2FixtureWithVerificationPolicy(t, true, nil, ports.VerificationFingerprintV1)
	f.finishWorker(t, r2Run)
	failed, candidate := f.openChecks(t)
	failed.Passed = false
	check := &failed.Receipts[0]
	check.State = "failed"
	check.Invocations[0].Passed, check.Invocations[0].ExitCode = false, -1
	check.Diagnostic = &ports.CheckDiagnostic{Code: ports.ErrCheckToolMissing, CommandIndex: 1, ExitCode: -1}
	digest, err := contract.CheckReceiptDigest(fixtureTask, check.Criterion, check.State, check.Invocations)
	if err != nil {
		t.Fatal(err)
	}
	check.Proof.ReceiptID = string(digest)
	if err := f.SaveProgress(f.ctx, ports.RunProgress{Run: f.run.Binding, Stage: record.Document(`{"stage_id":"verify","turn":1}`)}); err != nil {
		t.Fatal(err)
	}
	if err := f.SaveChecks(f.ctx, failed); err != nil {
		t.Fatal(err)
	}
	decision, err := f.DecideVerification(f.ctx, ports.VerificationDecision{Run: f.run.Binding,
		Product: candidate.ID, Input: failed.ExpectedInputs, Dispatch: failed.Dispatch})
	if err != nil || decision.Action != "host_recheck" {
		t.Fatalf("verification recovery decision: %+v %v", decision, err)
	}
	reason := ports.ErrVerificationEnvironment
	if _, err := f.SettleRun(f.ctx, ports.RunOutcome{Run: f.run.Binding, State: "blocked", Reason: &reason,
		Product: &candidate, ExpectedRevision: f.current(t).Revision}); err != nil {
		t.Fatal(err)
	}
	current := f.current(t)
	if _, err := f.PrepareRun(f.ctx, ports.RunPreparation{Task: current.Summary.Task, RunID: r2Next,
		Kind: ports.RunRecheck, Frozen: current.Spec, ExpectedRowRevision: current.Revision, VerificationOnly: true}); err != nil {
		t.Fatal(err)
	}
	f.claim(t, r2Next)
	if bound, err := f.BindVerificationRecheck(f.ctx, f.run.Binding, candidate.ID); err != nil || !bound {
		t.Fatalf("bind verification recovery: bound=%t %v", bound, err)
	}
	passed, verified := f.openChecks(t)
	if err := f.SaveChecks(f.ctx, passed); err != nil {
		t.Fatal(err)
	}
	f.approve(t, verified, passed.ExpectedInputs.Digest)
	publication, outcome := f.openPublication(t, passed.ExpectedInputs, verified)
	assertComparison := func(t *testing.T, wantState string, wantCommit *ports.GitOID) {
		t.Helper()
		view, err := f.RunCompare(f.ctx, fixtureTask, ports.RunComparePair{LeftRunID: r2Run, RightRunID: r2Next})
		if err != nil {
			t.Fatal(err)
		}
		if view.Left.State != "blocked" || view.Right.State != wantState ||
			!record.Equal(view.Left.ProductID, &candidate.ID) || !record.Equal(view.Right.ProductID, &candidate.ID) ||
			view.Left.Commit != nil || !record.Equal(view.Right.Commit, wantCommit) {
			t.Fatalf("producer and verification recovery: %+v", view)
		}
	}
	t.Run("pending", func(t *testing.T) { assertComparison(t, "blocked", nil) })
	if _, err := f.PublishAndFinish(f.ctx, publication, outcome, func(context.Context) (ports.GitPublication, error) {
		return ports.GitPublication{Candidate: publication, State: ports.EffectApplied, RefHead: &publication.Commit}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if noPreliminary {
		if err := f.write(f.ctx, func(tx *sql.Tx) error {
			return affectedRow(tx, f.ctx, ports.ErrInvalidEvidence, `DELETE FROM events
				WHERE task_id=? AND run_id=? AND kind='run_settled'`, fixtureTask, r2Next)
		}); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("completion event", func(t *testing.T) { assertComparison(t, "completed", &publication.Commit) })
	// Model legacy stores with partial publication event history.
	switch eventHistory {
	case "completion", "candidate-completion":
		f.removePendingPublicationEvent(t, r2Next, eventHistory == "completion")
	case "":
	default:
		if err := f.write(f.ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(f.ctx, `DELETE FROM events
				WHERE task_id=? AND run_id=? AND kind='host_git_finalization'
					AND (json_extract(detail_json,'$.state')='completed' OR ?='none'
						OR ?='opening' AND json_extract(detail_json,'$.candidate_commit') IS NOT NULL)`,
				fixtureTask, r2Next, eventHistory, eventHistory)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	if eventHistory != "" {
		t.Run("partial event history", func(t *testing.T) { assertComparison(t, "completed", &publication.Commit) })
	}

	const later ports.RunID = "run-00000000000000000000000000000003"
	set, checked := f.prepareRecheck(t, later, true)
	if _, err := f.SettleRecheck(f.ctx, ports.RunOutcome{Run: f.run.Binding, State: "completed",
		Product: &checked, ExpectedInputs: set.ExpectedInputs, ExpectedRevision: f.current(t).Revision},
		func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	assertHistorical := func(t *testing.T, wantCommit *ports.GitOID) {
		t.Helper()
		view, err := f.RunCompare(f.ctx, fixtureTask, ports.RunComparePair{LeftRunID: r2Next, RightRunID: later})
		if err != nil {
			t.Fatal(err)
		}
		for _, side := range []ports.RunCompareSide{view.Left, view.Right} {
			if side.State != "completed" || !record.Equal(side.ProductID, &candidate.ID) || !record.Equal(side.Commit, wantCommit) {
				t.Fatalf("historical verification recovery comparison: %+v", view)
			}
		}
	}
	assertHistorical(t, &publication.Commit)
	for _, tc := range []struct {
		name   string
		passed bool
	}{
		{name: "late passing checks", passed: true},
		{name: "late failed checks"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := f.write(f.ctx, func(tx *sql.Tx) error {
				return affectedRow(tx, f.ctx, ports.ErrInvalidEvidence, `INSERT INTO events(task_id,run_id,kind,detail_json,created_at)
					SELECT task_id,run_id,kind,json_set(detail_json,'$.passed',json(?)),created_at FROM events
					WHERE task_id=? AND run_id=? AND kind='checks_finished' ORDER BY id LIMIT 1`,
					strconv.FormatBool(tc.passed), fixtureTask, r2Next)
			}); err != nil {
				t.Fatal(err)
			}
			assertComparison(t, "completed", &publication.Commit)
			assertHistorical(t, &publication.Commit)
		})
	}
	wantCommit := &publication.Commit
	if moveRetained {
		// The later run has settled, and a new product replaced the only completion witness.
		if err := f.write(f.ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(f.ctx, `UPDATE tasks SET
				product_json=json_remove(json_set(product_json,'$.product_id',?), '$.host_finalization')
				WHERE id=?`, ports.ProductID("product-"+strings.Repeat("e", 64)), fixtureTask)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		wantCommit = nil
		assertComparison(t, "completed", wantCommit)
		assertHistorical(t, wantCommit)
	}
	for _, late := range []hostReceipt{
		{State: "blocked", Run: r2Next, Verified: r2Next, Product: candidate.ID, Commit: publication.Commit},
		{State: "completed", Run: r2Next, Verified: r2Next, Product: candidate.ID,
			Commit: ports.GitOID(strings.Repeat("d", 40)), Published: new(ports.GitOID(strings.Repeat("d", 40)))},
	} {
		t.Run("after late "+late.State, func(t *testing.T) {
			if err := f.write(f.ctx, func(tx *sql.Tx) error {
				ref, err := f.event(f.ctx, tx, fixtureTask, &late.Run, "host_git_finalization", late)
				if err == nil && moveRetained {
					// Equal timestamps cannot move an event before the subsequent run.
					_, err = tx.ExecContext(f.ctx, `UPDATE events SET created_at=(SELECT settled_at FROM runs WHERE id=?)
						WHERE id=?`, r2Next, ref.ID)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			assertComparison(t, "completed", wantCommit)
			assertHistorical(t, wantCommit)
		})
	}
}

func TestRunCompareBindsFinishedChecksToTheirDispatch(t *testing.T) {
	producer := ports.RunID("run-00000000000000000000000000000001")
	recheck := ports.RunID("run-00000000000000000000000000000002")
	product := ports.ProductID("product-" + strings.Repeat("a", 64))
	other := ports.ProductID("product-" + strings.Repeat("b", 64))
	commit := ports.GitOID(strings.Repeat("c", 40))
	matchedInput := record.Digest([]byte("matched dispatch input"))
	for _, tc := range []struct {
		name, reference            string
		finishedProduct            *ports.ProductID
		competing, missing, failed bool
		wantProduct                *ports.ProductID
		wantInput, wantCommit      bool
	}{
		{name: "explicit ID wins over a newer dispatch for the same attempt", reference: "matched",
			competing: true, wantProduct: &product, wantInput: true, wantCommit: true},
		{name: "legacy completion matches an earlier dispatch of its attempt",
			wantProduct: &product, wantInput: true, wantCommit: true},
		{name: "unresolvable reference falls back to the same attempt", reference: "foreign",
			wantProduct: &product, wantInput: true, wantCommit: true},
		{name: "other attempts and later dispatches cannot supply missing identity", missing: true},
		{name: "finished product survives without a dispatch", missing: true, finishedProduct: &product,
			wantProduct: &product, wantCommit: true},
		{name: "explicit product conflict preserves the finished product", reference: "competing",
			finishedProduct: &product, competing: true, wantProduct: &product},
		{name: "failed checks can identify the product without inheriting the publication",
			wantProduct: &product, failed: true, wantInput: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, ctx, _ := fixtureLocal(t)
			var finished ports.EventRef
			if err := s.write(ctx, func(tx *sql.Tx) error {
				outcome := "completed"
				if tc.failed {
					outcome = "failed"
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO runs(id,task_id,kind,phase,outcome,created_at,settled_at)
					VALUES(?1,?3,'initial','settled','completed',1,2), (?2,?3,'recheck','settled',?4,3,4)`,
					producer, recheck, fixtureTask, outcome); err != nil {
					return err
				}
				dispatch := func(run ports.RunID, attempt int, p ports.ProductID, input ports.SHA256) (ports.EventRef, error) {
					return s.event(ctx, tx, fixtureTask, &run, "verification_dispatch_open", map[string]any{
						"source": "checks", "attempt": attempt, "product_id": p, "input_sha256": input, "input_revision": 1,
					})
				}
				foreign, err := dispatch(producer, 2, other, "")
				if err != nil {
					return err
				}
				if _, err = s.event(ctx, tx, fixtureTask, &producer, "host_git_finalization", hostReceipt{
					Run: producer, Verified: producer, Product: product, State: "completed", Commit: commit, Published: &commit,
				}); err != nil {
					return err
				}
				if _, err = s.event(ctx, tx, fixtureTask, &producer, "run_settled", map[string]any{"outcome": "completed"}); err != nil {
					return err
				}
				attempt := 2
				if tc.missing {
					attempt = 1
				}
				matched, err := dispatch(recheck, attempt, product, matchedInput)
				if err != nil {
					return err
				}
				refs := map[string]ports.EventID{"matched": matched.ID, "foreign": foreign.ID}
				if tc.competing {
					ref, err := dispatch(recheck, 2, other, record.Digest([]byte("competing dispatch")))
					if err != nil {
						return err
					}
					refs["competing"] = ref.ID
				}
				detail := map[string]any{"attempt": 2, "passed": !tc.failed, "product_id": tc.finishedProduct}
				if tc.reference != "" {
					detail["dispatch_id"] = refs[tc.reference]
				}
				if finished, err = s.event(ctx, tx, fixtureTask, &recheck, "checks_finished", detail); err != nil {
					return err
				}
				if _, err = dispatch(recheck, 2, other, record.Digest([]byte("subsequent dispatch"))); err != nil {
					return err
				}
				_, err = s.event(ctx, tx, fixtureTask, &recheck, "run_settled", map[string]any{"outcome": outcome})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			view, err := s.RunCompare(ctx, fixtureTask, ports.RunComparePair{LeftRunID: producer, RightRunID: recheck})
			if err != nil {
				t.Fatal(err)
			}
			var wantCommit *ports.GitOID
			if tc.wantCommit {
				wantCommit = &commit
			}
			var wantInput *ports.SHA256
			if tc.wantInput {
				wantInput = &matchedInput
			}
			if tc.reference == "competing" {
				wantInput = new(record.Digest([]byte("competing dispatch")))
			}
			if !record.Equal(view.Left.ProductID, &product) || !record.Equal(view.Left.Commit, &commit) ||
				!record.Equal(view.Right.ChecksEventID, &finished.ID) || !record.Equal(view.Right.ProductID, tc.wantProduct) ||
				!record.Equal(view.Right.InputSHA256, wantInput) || !record.Equal(view.Right.Commit, wantCommit) {
				t.Fatalf("dispatch-bound comparison: %+v", view)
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
	second := first
	second.State, second.Run, second.Published = "completed", secondRetry, &commit
	if err := s.write(ctx, func(tx *sql.Tx) error {
		first.State = "blocked"
		if _, err := s.event(ctx, tx, fixtureTask, &firstRetry, "host_git_finalization", first); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO runs(id,task_id,kind,phase,outcome,created_at,settled_at)
			VALUES(?,?,'host_finalize','settled','completed',5,6)`, secondRetry, fixtureTask); err != nil {
			return err
		}
		doc, err := record.JSON(second)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE tasks SET active_run_id=?,status='completed',
			product_json=json_set(product_json,'$.host_finalization',json(?)) WHERE id=?`, secondRetry, doc, fixtureTask)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	retainedOnly, err := s.RunCompare(ctx, fixtureTask, ports.RunComparePair{LeftRunID: producing, RightRunID: secondRetry})
	if err != nil {
		t.Fatal(err)
	}
	if !record.Equal(retainedOnly.Left.ProductID, &product) || retainedOnly.Left.Commit != nil ||
		!record.Equal(retainedOnly.Right.ProductID, &product) || !record.Equal(retainedOnly.Right.Commit, &commit) {
		t.Fatalf("nested receipt projected on the wrong run: %+v", retainedOnly)
	}
	if err := s.write(ctx, func(tx *sql.Tx) error {
		ref, err := s.event(ctx, tx, fixtureTask, &secondRetry, "host_git_finalization", second)
		if err == nil {
			_, err = tx.ExecContext(ctx, `UPDATE events SET created_at=6 WHERE id=?`, ref.ID)
		}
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
	view, err = s.RunCompare(ctx, fixtureTask, ports.RunComparePair{LeftRunID: producing, RightRunID: secondRetry})
	if err != nil {
		t.Fatal(err)
	}
	if !record.Equal(view.Left.ProductID, &product) || view.Left.Commit != nil {
		t.Fatalf("retained retry receipt leaked to its producer: %+v", view.Left)
	}
}

func TestRunCompareResolvesRetryReceiptEvidence(t *testing.T) {
	producer := ports.RunID("run-00000000000000000000000000000001")
	retry := ports.RunID("run-00000000000000000000000000000002")
	const laterRetry ports.RunID = "run-00000000000000000000000000000003"
	const firstRecheck ports.RunID = "run-00000000000000000000000000000004"
	const secondRecheck ports.RunID = "run-00000000000000000000000000000005"
	product := ports.ProductID("product-" + strings.Repeat("a", 64))
	other := ports.ProductID("product-" + strings.Repeat("b", 64))
	commit := ports.GitOID(strings.Repeat("c", 40))
	otherCommit := ports.GitOID(strings.Repeat("d", 40))
	for _, tc := range []struct {
		name, outcome, nestedState string
		events                     []string
		nestedOwner                ports.RunID
		otherEvent, otherNested    bool
		conflictingCandidate       bool
		settledAt                  int
		wantProduct                *ports.ProductID
		wantCommit                 *ports.GitOID
	}{
		{name: "completed event", events: []string{"pending", "completed"}, wantProduct: &product, wantCommit: &commit},
		{name: "completed nested receipt without events", nestedState: "completed", wantProduct: &product, wantCommit: &commit},
		{name: "completed nested receipt advances a pending candidate", events: []string{"pending", "pending"},
			nestedState: "completed", wantProduct: &product, wantCommit: &commit},
		{name: "nested completion is too late for the first recheck", events: []string{"pending"},
			nestedState: "completed", settledAt: 9, wantProduct: &product, wantCommit: &commit},
		{name: "pending before both boundaries cannot date a late nested completion", events: []string{"pending"},
			nestedState: "completed", settledAt: 12, wantProduct: &product, wantCommit: &commit},
		{name: "completed event takes precedence over pending nested receipt", events: []string{"completed"},
			nestedState: "pending", wantProduct: &product, wantCommit: &commit},
		{name: "latest blocked event takes precedence over the nested completion", events: []string{"pending", "blocked"},
			nestedState: "completed", wantProduct: &product},
		{name: "blocked retry outcome rejects completed nested receipt", events: []string{"pending"},
			outcome: "blocked", nestedState: "completed", wantProduct: &product},
		{name: "failed retry outcome rejects a completed event", events: []string{"completed"}, outcome: "failed", wantProduct: &product},
		{name: "latest event belongs to a different product", events: []string{"pending", "completed"},
			otherEvent: true, nestedState: "completed", wantProduct: &other, wantCommit: &otherCommit},
		{name: "latest event binds a different pending product", events: []string{"pending", "pending"},
			otherEvent: true, nestedState: "completed", wantProduct: &other},
		{name: "a different pending product supersedes an earlier completion", events: []string{"completed", "pending"},
			otherEvent: true, wantProduct: &other},
		{name: "nested receipt does not match its containing product", events: []string{"pending"},
			otherNested: true, nestedState: "completed", wantProduct: &product},
		{name: "nested receipt belongs to a later retry", events: []string{"pending"},
			nestedOwner: laterRetry, nestedState: "completed", wantProduct: &product},
		{name: "nested receipt conflicts with the recorded candidate", events: []string{"pending"},
			conflictingCandidate: true, nestedState: "completed", wantProduct: &product},
		{name: "pending nested receipt alone establishes identity", nestedState: "pending", wantProduct: &product},
		{name: "producer document alone does not bind the retry"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, ctx, _ := fixtureLocal(t)
			if err := s.write(ctx, func(tx *sql.Tx) error {
				outcome := tc.outcome
				if outcome == "" {
					outcome = "completed"
				}
				retrySettled := tc.settledAt
				if retrySettled == 0 {
					retrySettled = 4
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO runs(id,task_id,kind,phase,outcome,created_at,settled_at)
					VALUES(?1,?3,'initial','settled','blocked',1,2), (?2,?3,'host_finalize','settled',?4,3,?6),
						(?5,?3,'host_finalize','settled','completed',5,6)`,
					producer, retry, fixtureTask, outcome, laterRetry, retrySettled); err != nil {
					return err
				}
				event := func(run ports.RunID, kind string, at int, detail any) error {
					doc, err := record.JSON(detail)
					if err != nil {
						return err
					}
					_, err = tx.ExecContext(ctx, `INSERT INTO events(task_id,run_id,kind,detail_json,created_at)
						VALUES(?,?,?,?,?)`, fixtureTask, run, kind, doc, at)
					return err
				}
				receipt := func(run ports.RunID, state string, p ports.ProductID, candidate ports.GitOID) hostReceipt {
					h := hostReceipt{Run: run, Verified: producer, State: state, Product: p, Commit: candidate}
					if state == "completed" {
						h.Published = &candidate
					}
					return h
				}
				if err := event(producer, "host_git_finalization", 2,
					receipt(producer, "blocked", product, commit)); err != nil {
					return err
				}
				for i, state := range tc.events {
					p, candidate := product, commit
					if tc.otherEvent && i == len(tc.events)-1 {
						p, candidate = other, otherCommit
					}
					if err := event(retry, "host_git_finalization", 4,
						receipt(retry, state, p, candidate)); err != nil {
						return err
					}
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO runs(id,task_id,kind,phase,outcome,created_at,settled_at)
					VALUES(?1,?3,'recheck','settled','passed',7,8), (?2,?3,'recheck','settled','completed',10,11)`,
					firstRecheck, secondRecheck, fixtureTask); err != nil {
					return err
				}
				for i, run := range []ports.RunID{firstRecheck, secondRecheck} {
					detail := map[string]any{"attempt": 1, "passed": true, "product_id": product}
					if err := event(run, "checks_finished", 7+i*3, detail); err != nil {
						return err
					}
					if run == secondRecheck {
						if err := event(run, "recheck_completed", 11, detail); err != nil {
							return err
						}
					}
				}
				fields := map[string]any{"run_id": producer, "product_id": product, "commit": commit, "retained_commit": commit}
				if tc.nestedState != "" {
					run, p, candidate := tc.nestedOwner, product, commit
					if run == "" {
						run = retry
					}
					if tc.otherNested {
						p = other
					}
					if tc.conflictingCandidate {
						candidate = otherCommit
					}
					fields["host_finalization"] = receipt(run, tc.nestedState, p, candidate)
				}
				doc, err := record.JSON(fields)
				if err != nil {
					return err
				}
				_, err = tx.ExecContext(ctx, `UPDATE tasks SET product_json=? WHERE id=?`, doc, fixtureTask)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			view, err := s.RunCompare(ctx, fixtureTask, ports.RunComparePair{LeftRunID: producer, RightRunID: retry})
			if err != nil {
				t.Fatal(err)
			}
			if !record.Equal(view.Left.ProductID, &product) || view.Left.Commit != nil ||
				!record.Equal(view.Right.ProductID, tc.wantProduct) || !record.Equal(view.Right.Commit, tc.wantCommit) {
				t.Fatalf("producer and retry comparison: %+v", view)
			}
			view, err = s.RunCompare(ctx, fixtureTask, ports.RunComparePair{LeftRunID: firstRecheck, RightRunID: secondRecheck})
			if err != nil {
				t.Fatal(err)
			}
			var firstCommit, secondCommit *ports.GitOID
			if record.Equal(tc.wantProduct, &product) {
				firstCommit, secondCommit = tc.wantCommit, tc.wantCommit
			}
			if tc.settledAt > 8 {
				firstCommit = nil
			}
			if tc.settledAt > 11 {
				secondCommit = nil
			}
			if tc.nestedOwner == laterRetry {
				firstCommit, secondCommit = &commit, &commit
			}
			if !record.Equal(view.Left.ProductID, &product) || !record.Equal(view.Right.ProductID, &product) ||
				!record.Equal(view.Left.Commit, firstCommit) || !record.Equal(view.Right.Commit, secondCommit) {
				t.Fatalf("historical recheck comparison: %+v", view)
			}
		})
	}
}

func TestRunCompareRecoversCleanupRetainedCommitForBoundRun(t *testing.T) {
	t.Run("cleanup only", func(t *testing.T) {
		testRunCompareCleanupCommit(t, ports.RunResume, "")
	})
	t.Run("older generation has a same-product blocked receipt", func(t *testing.T) {
		testRunCompareCleanupCommit(t, ports.RunRecheck, "blocked")
	})
	t.Run("older generation has a same-product publication", func(t *testing.T) {
		testRunCompareCleanupCommit(t, ports.RunRecheck, "completed")
	})
}

func testRunCompareCleanupCommit(t *testing.T, cleanedKind ports.RunKind, previousReceiptState string) {
	t.Helper()
	s, ctx, task := fixtureLocal(t)
	oldRun := ports.RunID("run-00000000000000000000000000000001")
	cleanedRun := ports.RunID("run-00000000000000000000000000000002")
	product := ports.ProductID("product-" + strings.Repeat("a", 64))
	commit := ports.GitOID(strings.Repeat("b", 40))
	oldOutcome := "failed"
	var previousCommit *ports.GitOID
	if previousReceiptState != "" {
		oldOutcome = previousReceiptState
		if previousReceiptState == "completed" {
			previousCommit = new(ports.GitOID(strings.Repeat("c", 40)))
		}
	}
	if err := s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO runs(id,task_id,kind,phase,outcome,created_at,settled_at)
			VALUES(?1,?3,'initial','settled',?4,1,2), (?2,?3,?5,'settled','completed',3,4)`,
			oldRun, cleanedRun, fixtureTask, oldOutcome, cleanedKind); err != nil {
			return err
		}
		if _, err := s.event(ctx, tx, fixtureTask, &oldRun, "checks_finished", map[string]any{
			"attempt": 1, "passed": previousReceiptState != "", "product_id": product,
		}); err != nil {
			return err
		}
		if previousReceiptState != "" {
			receipt := hostReceipt{State: previousReceiptState, Run: oldRun, Verified: oldRun, Product: product,
				Published: previousCommit, Base: task.Spec.Base, Spec: task.Spec.Digest}
			if _, err := s.event(ctx, tx, fixtureTask, &oldRun, "host_git_finalization", receipt); err != nil {
				return err
			}
			if _, err := s.event(ctx, tx, fixtureTask, &oldRun, "run_settled", map[string]any{"outcome": oldOutcome}); err != nil {
				return err
			}
			if _, err := s.event(ctx, tx, fixtureTask, nil, "task_generation", map[string]any{"generation": 2}); err != nil {
				return err
			}
			if _, err := s.event(ctx, tx, fixtureTask, &cleanedRun, "checks_finished", map[string]any{
				"attempt": 1, "passed": true, "product_id": product,
			}); err != nil {
				return err
			}
			if _, err := s.event(ctx, tx, fixtureTask, &cleanedRun, "run_settled", map[string]any{"outcome": "completed"}); err != nil {
				return err
			}
			// The older owner is outside this generation even if its receipt
			// was written after the replacement and names the cleanup commit.
			late := hostReceipt{State: "completed", Run: oldRun, Verified: oldRun, Product: product,
				Commit: commit, Published: &commit, Base: task.Spec.Base, Spec: task.Spec.Digest}
			if _, err := s.event(ctx, tx, fixtureTask, &oldRun, "host_git_finalization", late); err != nil {
				return err
			}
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
	if !record.Equal(view.Left.ProductID, &product) || !record.Equal(view.Left.Commit, previousCommit) ||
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
