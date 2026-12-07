package sqlite

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation/execution"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

func TestBoardProductEvidenceParity(t *testing.T) {
	s, ctx, task := fixtureLocal(t)
	const run = ports.RunID("run-00000000000000000000000000000019")
	const reviewer = `{"agent":{"kind":"codex"}}`
	const spec = `{"worker_contract":{"acceptance":[{"id":"build","kind":"command"}]}}`
	const childName = "build"
	taskID := record.StableTaskID(fixtureTask, childName)
	task.Summary.Task.ID = taskID
	task.Origin = ports.SubmissionOrigin{Kind: "child_task"}
	if _, err := s.CreateTask(ctx, ports.TaskCreation{Task: task}); err != nil {
		t.Fatal(err)
	}
	base := task.Spec.Base
	runID, generation := run, ports.Generation(3)
	specSHA, reviewerSHA := record.Digest([]byte(spec)), record.Digest([]byte(reviewer))
	product := ports.ProductID("product-" + strings.Repeat("b", 64))
	manifest := ports.SHA256(strings.Repeat("d", 64))
	checkDigest, err := contract.ProductChecksDigest([]string{"receipt-1"})
	if err != nil {
		t.Fatal(err)
	}
	worktree := filepath.Join(t.TempDir(), string(taskID))
	binding := ports.ExecutionBinding{TaskID: taskID, RunID: &runID, Generation: &generation}
	runBinding := ports.RunBinding{Task: task.Summary.Task, RunID: run, Owner: "fixture-owner", Attempt: 1}
	runBinding.Task.Generation = &generation

	write := func(fn func(*sql.Tx) error) {
		t.Helper()
		if err := s.write(ctx, fn); err != nil {
			t.Fatal(err)
		}
	}
	exec := func(tx *sql.Tx, sql string, args ...any) {
		t.Helper()
		if _, err := tx.ExecContext(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	event := func(tx *sql.Tx, kind string, v any) ports.EventID {
		t.Helper()
		e, err := s.event(ctx, tx, taskID, &runID, kind, v)
		if err != nil {
			t.Fatal(err)
		}
		return e.ID
	}
	write(func(tx *sql.Tx) error {
		exec(tx, `INSERT INTO runs(id,task_id,kind,phase,created_at,pid,pid_identity)
			VALUES(?,?,'initial','running',1,?,?)`, run, taskID, os.Getpid(), runBinding.Owner)
		exec(tx, `UPDATE tasks SET origin_kind='child_task',status='running',active_run_id=?,worktree_path=?,spec_sha256=?,spec_json=?,reviewer_json=?
			WHERE id=?`, run, worktree, specSHA, spec, reviewer, taskID)
		return nil
	})
	addInput := func(text string) {
		t.Helper()
		key := ports.RequestKey(text)
		if _, err := s.AppendInput(ctx, runBinding.Task, "fixture", ports.OriginCLI, ports.InputAddRequest{
			Mutation: ports.Mutation{Key: &key}, Text: text,
		}); err != nil {
			t.Fatal(err)
		}
	}
	addInput("first")
	addInput("second")
	frozen, err := s.FreezeInputs(ctx, runBinding)
	if err != nil {
		t.Fatal(err)
	}
	input := frozen.Digest
	snapshot := snapshotDocument{Revision: frozen.Revision, Digest: input, Generation: &generation}
	write(func(tx *sql.Tx) error {
		repo := task.Summary.Task.Repository
		validManifest := map[string]any{"version": 1, "producer": "parent_admission", "generation": generation, "spec_sha256": specSHA,
			"parent_task_id": fixtureTask, "child_name": childName,
			"worktree": worktree, "repo_key": repo.Key, "repo_root": repo.Root, "input_digest": manifest}
		event(tx, "dependency_manifest", validManifest)
		for key, wrong := range map[string]any{"version": 2, "repo_key": "/other/.git", "repo_root": "/other"} {
			original := validManifest[key]
			validManifest[key], validManifest["input_digest"] = wrong, input
			event(tx, "dependency_manifest", validManifest)
			validManifest[key] = original
		}
		dispatch := event(tx, "verification_dispatch_open", map[string]string{"source": "checks"})
		event(tx, "checks_finished", map[string]any{
			"passed": true, "attempt": 1, "product_id": product, "input_sha256": input, "input_revision": 2, "dispatch_id": dispatch,
			"check_binding": checkBindingV1{Spec: specSHA, Generation: &generation},
		})
		event(tx, "verification_dispatch_resolved", map[string]any{"source": "checks", "dispatch_id": dispatch})
		exec(tx, `INSERT INTO checks(task_id,run_id,criterion_id,state,receipt_id,attempt,product_id,base_commit,created_at)
			VALUES(?,?,'build','passed','receipt-1',1,?,?,2)`, taskID, run, product, base)
		exec(tx, `INSERT INTO reviews(id,task_id,run_id,round,reviewer_kind,verdict,verdict_json,product_id,reviewer_sha256,created_at)
			VALUES(1,?,?,1,'codex','approve','{}',?,?,2)`, taskID, run, product, reviewerSHA)
		event(tx, "single_review_applicability", approvalApplicability{ReviewID: 1, Product: product, Base: base,
			Config: reviewerSHA, Spec: specSHA, Input: snapshot})
		return nil
	})
	addInput("late")
	doc, err := record.JSON(map[string]any{
		"product_id": product, "run_id": run, "base": base, "checks_sha256": checkDigest, "attempt": 1,
		"task_input": snapshot,
	})
	if err != nil {
		t.Fatal(err)
	}
	current, err := s.Task(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	settled, err := s.SettleRun(ctx, ports.RunOutcome{
		Run: runBinding, ExpectedRevision: current.Revision, ExpectedInputs: frozen, State: "completed",
		Product: &ports.Product{ID: product, Run: runBinding, Base: base, ChecksSHA256: checkDigest,
			InputRevision: &frozen.Revision, InputSHA256: &input, Document: record.Document(doc)},
	})
	if err != nil || settled.Outcome == nil || *settled.Outcome != "blocked" ||
		settled.Reason == nil || *settled.Reason != ports.ErrInputPending {
		t.Fatalf("late input did not block settlement: %+v, %v", settled, err)
	}

	assertProof := func(wantChecks, wantReview bool) ports.ExecutionCard {
		t.Helper()
		rows, err := s.boardRows(ctx)
		if err != nil {
			t.Fatal(err)
		}
		row := rows[taskID]
		if row.manifest.Input != manifest {
			t.Fatalf("local matched another dependency manifest: %+v", row.manifest)
		}
		f := ports.ExecutionPhaseFacts{Kind: ports.ChildTask, RawStatus: row.Summary.State,
			ExecutionProductBinding: ports.ExecutionProductBinding{ExecutionBinding: binding}}
		row.apply(s.instance, time.Now(), &f)
		if (f.Technical.Checks != nil) != wantChecks || (f.Technical.ReviewPassed != nil) != wantReview {
			t.Fatalf("unexpected local proof: %+v", f.Technical)
		}
		samples, err := s.BoardObservations(ctx, "")
		if err != nil || len(samples) != 1 {
			t.Fatalf("could not export board sample: %+v %v", samples, err)
		}
		proof := samples[0].Product
		if !wantChecks && !wantReview {
			if proof != nil {
				t.Fatalf("exported invalid evidence: %+v", proof)
			}
		} else if proof == nil || proof.ID != product || proof.ManifestSHA != manifest || proof.InputSHA != input ||
			!record.Equal(proof.ChecksPassedAt, f.ChecksPassedAt) ||
			(wantReview && proof.ReviewerSHA != reviewerSHA) || (!wantReview && proof.ReviewerSHA != "") {
			t.Fatalf("export diverged from local proof: %+v vs %+v", proof, f.Technical)
		}
		return execution.ProjectExecutionPhase("", f)
	}
	if card := assertProof(true, true); card.RawStatus != "blocked" || card.DisplayPhase != ports.PhaseBlocked {
		t.Fatalf("bound evidence changed the blocked card: %+v", card)
	}
	// Host finalization settles the producing run as blocked while preserving the proof.
	write(func(tx *sql.Tx) error {
		exec(tx, "UPDATE runs SET outcome='blocked',error_code=? WHERE id=?", ports.ErrHostFinalizationPending, run)
		exec(tx, "UPDATE tasks SET status='blocked',reason=? WHERE id=?", ports.ErrHostFinalizationPending, taskID)
		return nil
	})
	assertProof(true, true)
	write(func(tx *sql.Tx) error {
		exec(tx, "UPDATE runs SET outcome='completed',error_code=NULL WHERE id=?", run)
		exec(tx, "UPDATE tasks SET status='completed',reason=NULL WHERE id=?", taskID)
		return nil
	})
	write(func(tx *sql.Tx) error {
		exec(tx, "UPDATE tasks SET product_json=json_remove(product_json,'$.checks_sha256','$.task_input')")
		exec(tx, "UPDATE reviews SET verdict='request_changes'")
		return nil
	})
	assertProof(false, false)
	write(func(tx *sql.Tx) error {
		exec(tx, `UPDATE tasks SET product_json=json_set(product_json,'$.checks_sha256',?,
			'$.task_input',json_object('sha256',?,'revision',2),'$.attempt',2)`, checkDigest, input)
		exec(tx, "UPDATE reviews SET verdict='approve'")
		return nil
	})
	assertProof(false, true)
	write(func(tx *sql.Tx) error {
		exec(tx, "UPDATE tasks SET product_json=json_set(product_json,'$.producing_run_id',?)",
			"run-00000000000000000000000000000018")
		return nil
	})
	assertProof(true, true)
	write(func(tx *sql.Tx) error {
		exec(tx, "UPDATE tasks SET product_json=json_remove(json_set(product_json,'$.attempt',1),'$.producing_run_id')")
		return nil
	})
	write(func(tx *sql.Tx) error {
		const panel = `{"agent":{"kind":"codex"},"members":[{"agent":{"kind":"codex"},"id":"one"}]}`
		panelSHA := record.Digest([]byte(panel))
		exec(tx, "UPDATE tasks SET reviewer_json=?", panel)
		exec(tx, "UPDATE reviews SET reviewer_sha256=?", panelSHA)
		exec(tx, "UPDATE events SET detail_json=json_set(detail_json,'$.reviewer_sha256',?) WHERE kind='single_review_applicability'", panelSHA)
		return nil
	})
	assertProof(true, false)
	write(func(tx *sql.Tx) error {
		exec(tx, "UPDATE tasks SET reviewer_json=?", reviewer)
		exec(tx, "UPDATE reviews SET reviewer_sha256=?", reviewerSHA)
		exec(tx, "UPDATE events SET detail_json=json_set(detail_json,'$.reviewer_sha256',?) WHERE kind='single_review_applicability'", reviewerSHA)
		return nil
	})
	for _, tc := range []struct {
		path  string
		wrong any
		right any
	}{
		{"$.spec_sha256", input, specSHA},
		{"$.base_commit", "other-base", base},
		{"$.input.sha256", manifest, input},
		{"$.input.revision", 3, 2},
	} {
		write(func(tx *sql.Tx) error {
			exec(tx, "UPDATE events SET detail_json=json_set(detail_json,?,?) WHERE kind='single_review_applicability'", tc.path, tc.wrong)
			return nil
		})
		assertProof(true, false)
		write(func(tx *sql.Tx) error {
			exec(tx, "UPDATE events SET detail_json=json_set(detail_json,?,?) WHERE kind='single_review_applicability'", tc.path, tc.right)
			return nil
		})
	}
	write(func(tx *sql.Tx) error {
		exec(tx, "UPDATE reviews SET reviewer_kind='claude'")
		return nil
	})
	assertProof(true, false)
	write(func(tx *sql.Tx) error {
		exec(tx, "UPDATE reviews SET reviewer_kind='codex'")
		exec(tx, "UPDATE checks SET receipt_id='other-receipt'")
		return nil
	})
	assertProof(false, true)
	write(func(tx *sql.Tx) error {
		exec(tx, "UPDATE checks SET receipt_id='receipt-1'")
		exec(tx, "UPDATE reviews SET reviewer_kind='panel'")
		event(tx, "verification_dispatch_open", map[string]string{"source": "checks"})
		return nil
	})
	assertProof(false, false)
}

func TestBoardWorkerWitnessParity(t *testing.T) {
	for _, tc := range []struct {
		name    string
		detail  string
		settled bool
		age     time.Duration
		worker  *bool
		active  bool
	}{
		{name: "live child", detail: `"metric_version":1,"execution":"quiet","owner_disposition":"live","child_disposition":"live"`, worker: new(true), active: true},
		{name: "exited child", detail: `"metric_version":1,"execution":"quiet","owner_disposition":"live","child_disposition":"exited"`, worker: new(false), active: true},
		{name: "unknown child", detail: `"metric_version":1,"execution":"quiet","owner_disposition":"live","child_disposition":"unknown"`, active: true},
		{name: "current owner only", detail: `"metric_version":1,"execution":"quiet","owner_disposition":"live"`, active: true},
		{name: "legacy owner only", detail: `"execution":"quiet","owner_disposition":"live"`, worker: new(true), active: true},
		{name: "unsettled exit", detail: `"metric_version":1,"execution":"exited","owner_disposition":"exited"`, worker: new(false)},
		{name: "settled exit", detail: `"metric_version":1,"execution":"exited","owner_disposition":"unknown"`, worker: new(false), settled: true},
		{name: "settled exit beyond worker TTL", detail: `"metric_version":1,"execution":"exited","owner_disposition":"unknown"`,
			worker: new(false), settled: true, age: 2 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, ctx, _ := fixtureLocal(t)
			run := ports.RunID("run-00000000000000000000000000000001")
			at := record.Unix(time.Now().Add(-time.Second - tc.age))
			if err := s.write(ctx, func(tx *sql.Tx) error {
				phase := ports.RunRunning
				if tc.settled {
					phase = ports.RunSettled
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO runs(id,task_id,kind,phase,created_at)
					VALUES(?,?,'initial',?,1)`, run, fixtureTask, phase); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `UPDATE tasks SET origin_kind='child_task',active_run_id=? WHERE id=?`, run, fixtureTask); err != nil {
					return err
				}
				if tc.settled {
					if _, err := tx.ExecContext(ctx, "UPDATE runs SET outcome='completed',settled_at=? WHERE id=?", at, run); err != nil {
						return err
					}
					if _, err := tx.ExecContext(ctx, `UPDATE tasks SET status='completed',updated_at=? WHERE id=?`, at, fixtureTask); err != nil {
						return err
					}
				}
				_, err := tx.ExecContext(ctx, `INSERT INTO watchdog_state(task_id,revision,run_id,status,sampled_at,evidence_complete,metrics_json)
					SELECT id,revision,active_run_id,status,?,1,? FROM tasks WHERE id=?`,
					at, `{"source_instance":"fixture",`+tc.detail+"}", fixtureTask)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			rows, err := s.boardRows(ctx)
			if err != nil {
				t.Fatal(err)
			}
			row := rows[fixtureTask]
			f := ports.ExecutionPhaseFacts{
				ExecutionProductBinding: ports.ExecutionProductBinding{ExecutionBinding: ports.ExecutionBinding{RunID: &run}},
				Run:                     row.run,
			}
			row.applySample(s.instance, time.Now(), &f)
			samples, err := s.BoardObservations(ctx, "")
			if err != nil || len(samples) != 1 {
				t.Fatalf("read board samples: %+v %v", samples, err)
			}
			got := samples[0]
			wantActivity := f.Activity
			if tc.settled {
				if f.Activity != "exited" {
					t.Fatalf("settled worker activity = %q, want exited", f.Activity)
				}
				wantActivity = execution.BoardSettledExitActivity
			}
			if !record.Equal(f.ActiveWorker, tc.worker) || !record.Equal(got.ActiveWorker, f.ActiveWorker) ||
				f.ActiveWorkerAt == nil || !record.Equal(got.ActiveWorkerAt, f.ActiveWorkerAt) ||
				f.Run.Active != tc.active || got.RunActive != f.Run.Active || got.Activity != wantActivity {
				t.Fatalf("worker facts diverged: local=%+v export=%+v", f, got)
			}
		})
	}
}
