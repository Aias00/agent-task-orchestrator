package sqlite

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// These source cases are delivered unexecuted with the Go rewrite.
func manifestFixture(t *testing.T, template ports.TaskRecord) (ports.TaskRecord, ports.IntegrationManifest) {
	t.Helper()
	parent := ports.TaskID("task-00000000000000000000000000000042")
	gen := ports.Generation(0)
	b := template.Summary.Task
	b.ID, b.Kind, b.ParentID, b.ChildName, b.Generation = record.StableTaskID(parent, "child"), ports.ChildTask, &parent, "child", &gen
	template.Summary.Task = b
	template.Spec.Base = ports.GitOID(strings.Repeat("a", 40))
	template.Origin = ports.SubmissionOrigin{Kind: "child_task"}
	template.Worktree = &ports.Worktree{Task: b, Path: filepath.Join(t.TempDir(), string(b.ID)), Ref: "ato/" + string(b.ID), Base: template.Spec.Base}
	tree := ports.GitOID(strings.Repeat("b", 40))
	doc, err := record.JSON(map[string]any{"base_commit": template.Spec.Base, "input_tree": tree, "dependencies": []any{}})
	must(t, err)
	return template, ports.IntegrationManifest{Base: template.Spec.Base, InputTree: &tree, Document: record.Document(doc), Digest: record.Digest([]byte(doc))}
}

func TestChildManifestAtomicAdmission(t *testing.T) {
	s, ctx, template := fixtureLocal(t)
	child, manifest := manifestFixture(t, template)
	s.execFixture(t, ctx, `CREATE TRIGGER reject_manifest BEFORE INSERT ON events WHEN NEW.kind='dependency_manifest'
			BEGIN SELECT RAISE(ABORT, 'injected receipt fault'); END`)
	if _, err := s.CreateChildTask(ctx, child, manifest); err == nil {
		t.Fatal("receipt failure admitted child")
	}
	if _, err := s.Task(ctx, child.Summary.Task.ID); !record.Is(err, ports.ErrNotFound) {
		t.Fatalf("task insert was not rolled back: %v", err)
	}
}

func TestChildManifestReadRetryAndBinding(t *testing.T) {
	s, ctx, template := fixtureLocal(t)
	child, manifest := manifestFixture(t, template)
	saved, err := s.CreateChildTask(ctx, child, manifest)
	must(t, err)
	for i := 0; i < 2; i++ {
		must(t, s.VerifyChildManifest(ctx, saved, manifest))
	}
	rows, err := s.Events(ctx, saved.Summary.Task.ID, nil, 20)
	if err != nil || len(rows) != 1 || rows[0].Kind != "dependency_manifest" {
		t.Fatalf("retry duplicated or omitted receipt: %v %v", rows, err)
	}
	changed := manifest
	changed.Digest = "wrong"
	if err := s.VerifyChildManifest(ctx, saved, changed); !record.Is(err, ports.ErrInvalidEvidence) {
		t.Fatalf("mismatched digest accepted: %v", err)
	}
	wrongGeneration := ports.Generation(1)
	changedTask := saved
	changedTask.Summary.Task.Generation = &wrongGeneration
	if err := s.VerifyChildManifest(ctx, changedTask, manifest); err == nil {
		t.Fatal("wrong generation accepted")
	}
}

func TestChildManifestMissingHistoryIsNotBackfilled(t *testing.T) {
	s, ctx, template := fixtureLocal(t)
	child, manifest := manifestFixture(t, template)
	// Simulate an older child row admitted before manifest receipts existed.
	saved, err := s.CreateTask(ctx, ports.TaskCreation{Task: child})
	must(t, err)
	saved.Summary.Task = child.Summary.Task
	if err := s.VerifyChildManifest(ctx, saved, manifest); !record.Is(err, ports.ErrInvalidEvidence) {
		t.Fatalf("missing history became verified: %v", err)
	}
	if rows, err := s.Events(ctx, saved.Summary.Task.ID, nil, 20); err != nil || len(rows) != 0 {
		t.Fatalf("read-only verification synthesized history: %v %v", rows, err)
	}
}

func TestChildManifestGenerationReceiptRetainsHistory(t *testing.T) {
	s, ctx, template := fixtureLocal(t)
	child, manifest := manifestFixture(t, template)
	saved, err := s.CreateChildTask(ctx, child, manifest)
	must(t, err)
	next := saved
	gen := ports.Generation(1)
	next.Summary.Task.Generation = &gen
	checkout := record.StableTaskID(*next.Summary.Task.ParentID, "execution/child/1")
	wt := *next.Worktree
	wt.Path, wt.Ref = filepath.Join(filepath.Dir(wt.Path), string(checkout)), "ato/"+string(checkout)
	next.Worktree = &wt
	updated, err := s.ReplaceChildGeneration(ctx, saved, next, manifest)
	must(t, err)
	must(t, s.VerifyChildManifest(ctx, updated, manifest))
	if _, err := s.ReplaceChildGeneration(ctx, updated, next, manifest); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Events(ctx, updated.Summary.Task.ID, nil, 20)
	if err != nil || len(rows) != 3 {
		t.Fatalf("expected two manifests and one generation event: %v %v", rows, err)
	}

	// An old generation's legitimate receipt remains in the ledger.
	_, err = InspectMigrationLedger(ctx, s.path, "tasks")
	must(t, err)
	run := ports.RunID("run-00000000000000000000000000000073")
	_, err = s.PrepareRun(ctx, ports.RunPreparation{Task: next.Summary.Task, RunID: run, Kind: ports.RunInitial,
		ExpectedRowRevision: updated.Revision, Frozen: updated.Spec, Worktree: next.Worktree})
	must(t, err)
	_, err = InspectMigrationLedger(ctx, s.path, "tasks")
	must(t, err)
	// Keep the same task, run, manifest and checkout, but contradict the run's generation.
	const changeGeneration = `UPDATE events SET detail_json=json_set(detail_json,'$.generation',?)
		WHERE run_id=? AND kind='run_prepared'`
	s.execFixture(t, ctx, changeGeneration, 0, run)
	if _, err = InspectMigrationLedger(ctx, s.path, "tasks"); !record.Is(err, ports.ErrBindingChanged) {
		t.Fatalf("migration accepted a run from a different generation: %v", err)
	}
	s.execFixture(t, ctx, changeGeneration, 1, run)
	_, err = InspectMigrationLedger(ctx, s.path, "tasks")
	must(t, err)
	// Matching the row to the receipt alone is insufficient if both still
	// point at the previous generation's checkout.
	setCheckout := func(path, ref string) {
		t.Helper()
		s.execFixture(t, ctx, "UPDATE tasks SET worktree_path=?,branch=? WHERE id=?", path, ref, child.Summary.Task.ID)
		s.execFixture(t, ctx, `UPDATE events SET detail_json=json_set(detail_json,'$.worktree',?)
			WHERE task_id=? AND kind='dependency_manifest' AND json_extract(detail_json,'$.generation')=1`,
			path, child.Summary.Task.ID)
	}
	for _, stale := range []struct{ path, ref string }{
		{child.Worktree.Path, wt.Ref},
		{wt.Path, child.Worktree.Ref},
		{child.Worktree.Path, child.Worktree.Ref},
	} {
		setCheckout(stale.path, stale.ref)
		if _, err = InspectMigrationLedger(ctx, s.path, "tasks"); !record.Is(err, ports.ErrBindingChanged) {
			t.Errorf("migration accepted stale checkout %s, %s: %v", stale.path, stale.ref, err)
		}
	}
	setCheckout(wt.Path, wt.Ref)
	// Replacement records the selected input independently of the admission.
	const changeDigest = `UPDATE events SET detail_json=json_set(detail_json,'$.input_digest',?)
		WHERE task_id=? AND kind='task_generation'`
	s.execFixture(t, ctx, changeDigest, record.Digest([]byte("previous input")), child.Summary.Task.ID)
	if _, err = InspectMigrationLedger(ctx, s.path, "tasks"); !record.Is(err, ports.ErrBindingChanged) {
		t.Fatalf("migration accepted a conflicting generation digest: %v", err)
	}
	s.execFixture(t, ctx, changeDigest, manifest.Digest, child.Summary.Task.ID)
	// A matching inner digest cannot authenticate conflicting outer witnesses.
	for _, field := range []struct {
		path  string
		valid ports.GitOID
	}{
		{"$.integrated_base", manifest.Base},
		{"$.input_tree", *manifest.InputTree},
	} {
		const edit = `UPDATE events SET detail_json=json_set(detail_json,?,?)
			WHERE task_id=? AND kind='dependency_manifest' AND json_extract(detail_json,'$.generation')=1`
		s.execFixture(t, ctx, edit, field.path, strings.Repeat("c", 40), child.Summary.Task.ID)
		if _, err = InspectMigrationLedger(ctx, s.path, "tasks"); !record.Is(err, ports.ErrInvalidEvidence) {
			t.Errorf("migration accepted conflicting %s: %v", field.path, err)
		}
		s.execFixture(t, ctx, edit, field.path, field.valid, child.Summary.Task.ID)
	}
	_, err = InspectMigrationLedger(ctx, s.path, "tasks")
	must(t, err)
	// Legacy preparations without a generation retain their manifest binding.
	s.execFixture(t, ctx, `UPDATE events SET detail_json=json_remove(detail_json,'$.generation')
		WHERE run_id=? AND kind='run_prepared'`, run)
	_, err = InspectMigrationLedger(ctx, s.path, "tasks")
	must(t, err)

	// An extra receipt for the current generation conflicts even if the newest is valid.
	s.execFixture(t, ctx, `INSERT INTO events(task_id,run_id,kind,detail_json,created_at)
		SELECT task_id,run_id,kind,detail_json,created_at FROM events WHERE task_id=? AND kind='dependency_manifest'
		AND json_extract(detail_json,'$.generation')=1`, child.Summary.Task.ID)
	_, err = InspectMigrationLedger(ctx, s.path, "tasks")
	if !record.Is(err, ports.ErrInvalidEvidence) {
		t.Fatalf("migration accepted a repeated current-generation receipt: %v", err)
	}
	s.execFixture(t, ctx, `UPDATE events SET detail_json=json_set(detail_json,'$.repo_key','different-repository')
		WHERE id=(SELECT min(id) FROM events WHERE task_id=? AND kind='dependency_manifest'
		AND json_extract(detail_json,'$.generation')=1)`, child.Summary.Task.ID)
	_, err = InspectMigrationLedger(ctx, s.path, "tasks")
	if !record.Is(err, ports.ErrInvalidEvidence) {
		t.Fatalf("migration ignored the earlier conflicting receipt: %v", err)
	}
}

func TestReadmissionReceiptIsAtomicWithNewRunAndPreservesLegacyResume(t *testing.T) {
	for _, failReceipt := range []bool{false, true} {
		name := "resume"
		if failReceipt {
			name = "receipt_fault"
		}
		t.Run(name, func(t *testing.T) {
			s, ctx, template := fixtureLocal(t)
			child, manifest := manifestFixture(t, template)
			legacy, err := s.CreateTask(ctx, ports.TaskCreation{Task: child})
			must(t, err)
			previous := ports.RunID("run-00000000000000000000000000000071")
			next := ports.RunID("run-00000000000000000000000000000072")
			must(t, s.write(ctx, func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, `INSERT INTO runs(id,task_id,kind,phase,outcome,error_code,created_at,settled_at)
					VALUES(?,?,'initial','settled','blocked','MANUAL_REQUIRED',10,11)`, previous, legacy.Summary.Task.ID); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `UPDATE tasks SET active_run_id=?,status='blocked' WHERE id=?`, previous, legacy.Summary.Task.ID); err != nil {
					return err
				}
				if failReceipt {
					_, err := tx.ExecContext(ctx, `CREATE TRIGGER reject_readmission BEFORE INSERT ON events WHEN NEW.kind='dependency_manifest'
						BEGIN SELECT RAISE(ABORT, 'injected receipt fault'); END`)
					return err
				}
				return nil
			}))
			p := ports.RunPreparation{Task: child.Summary.Task, RunID: next, Kind: ports.RunResume,
				ExpectedRowRevision: legacy.Revision, Frozen: legacy.Spec, Worktree: legacy.Worktree}
			got, err := s.PrepareReadmittedChildRun(ctx, p, manifest, &previous)
			row, active, readErr := s.WatchdogTarget(ctx, p.Task.ID)
			if readErr != nil || active == nil {
				t.Fatalf("active row %+v %+v %v", row, active, readErr)
			}
			if failReceipt {
				if err == nil || active.Binding.RunID != previous || row.Revision != legacy.Revision {
					t.Fatalf("failed write left new evidence: %+v %+v %v", row, active, err)
				}
				if _, err := s.Run(ctx, next); !record.Is(err, ports.ErrNotFound) {
					t.Fatalf("new run survived receipt rollback: %v", err)
				}
				return
			}
			if err != nil || got.Binding.RunID != next || active.Binding.RunID != next {
				t.Fatalf("historical resume was not admitted: %+v %v", got, err)
			}
			must(t, s.VerifyChildManifest(ctx, row, manifest))
			old, err := s.Run(ctx, previous)
			if err != nil || old.State != ports.RunSettled || old.FinishedAt == nil || old.FinishedAt.Unix() != 11 {
				t.Fatalf("historical run was changed: %+v %v", old, err)
			}
		})
	}
}
