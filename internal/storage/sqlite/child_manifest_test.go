package sqlite

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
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
	if err != nil {
		t.Fatal(err)
	}
	return template, ports.IntegrationManifest{Base: template.Spec.Base, InputTree: &tree, Document: record.Document(doc), Digest: record.Digest([]byte(doc))}
}

func TestChildManifestAtomicAdmission(t *testing.T) {
	s, ctx, template := fixtureLocal(t)
	child, manifest := manifestFixture(t, template)
	if err := s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `CREATE TRIGGER reject_manifest BEFORE INSERT ON events WHEN NEW.kind='dependency_manifest'
			BEGIN SELECT RAISE(ABORT, 'injected receipt fault'); END`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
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
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := s.VerifyChildManifest(ctx, saved, manifest); err != nil {
			t.Fatal(err)
		}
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
	if err != nil {
		t.Fatal(err)
	}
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
	if err != nil {
		t.Fatal(err)
	}
	next := saved
	gen := ports.Generation(1)
	next.Summary.Task.Generation = &gen
	checkout := record.StableTaskID(*next.Summary.Task.ParentID, "execution/child/1")
	wt := *next.Worktree
	wt.Path, wt.Ref = filepath.Join(filepath.Dir(wt.Path), string(checkout)), "ato/"+string(checkout)
	next.Worktree = &wt
	updated, err := s.ReplaceChildGeneration(ctx, saved, next, manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.VerifyChildManifest(ctx, updated, manifest); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReplaceChildGeneration(ctx, updated, next, manifest); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Events(ctx, updated.Summary.Task.ID, nil, 20)
	if err != nil || len(rows) != 3 {
		t.Fatalf("expected two manifests and one generation event: %v %v", rows, err)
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
			if err != nil {
				t.Fatal(err)
			}
			previous := ports.RunID("run-00000000000000000000000000000071")
			next := ports.RunID("run-00000000000000000000000000000072")
			if err := s.write(ctx, func(tx *sql.Tx) error {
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
			}); err != nil {
				t.Fatal(err)
			}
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
			if err := s.VerifyChildManifest(ctx, row, manifest); err != nil {
				t.Fatal(err)
			}
			old, err := s.Run(ctx, previous)
			if err != nil || old.State != ports.RunSettled || old.FinishedAt == nil || old.FinishedAt.Unix() != 11 {
				t.Fatalf("historical run was changed: %+v %v", old, err)
			}
		})
	}
}
