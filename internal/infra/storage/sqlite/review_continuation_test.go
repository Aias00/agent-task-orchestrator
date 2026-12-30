package sqlite

import (
	"database/sql"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestReviewContinuationLedgerBoundaries(t *testing.T) {
	s, ctx, task := fixtureLocal(t)
	p := ports.RunPreparation{Task: task.Summary.Task, Kind: ports.RunResume}
	gen := ports.Generation(0)
	p.Task.Generation = &gen
	cfg := &ports.ReviewerConfig{Digest: "config-A"}
	must(t, s.write(ctx, func(tx *sql.Tx) error {
		add := func(run, mode, verdict, config string) {
			t.Helper()
			_, err := tx.ExecContext(ctx, "INSERT INTO runs(id,task_id,kind,phase,created_at) VALUES(?,?,'resume','settled',0)", run, fixtureTask)
			must(t, err)
			_, err = tx.ExecContext(ctx, "INSERT INTO events(task_id,run_id,kind,detail_json,created_at) VALUES(?,?,'run_prepared',?,0)", fixtureTask, run, mode)
			must(t, err)
			if verdict != "" {
				_, err = tx.ExecContext(ctx, `INSERT INTO reviews(task_id,run_id,round,reviewer_kind,verdict,verdict_json,product_id,reviewer_sha256,created_at)
					VALUES(?,?,1,'codex',?,'{}','product',?,0)`, fixtureTask, run, verdict, config)
				must(t, err)
			}
		}
		var firstID int64
		check := func(want int, run ports.RunID, limit int) {
			t.Helper()
			got, err := reviewContinuation(ctx, tx, p, cfg)
			must(t, err)
			if want == 0 && got != nil || want > 0 && (got == nil || got.Used != want || got.RunID != run || got.GrantedLimit != limit || got.FirstReviewID != firstID) {
				t.Fatalf("continuation = %+v, want %d prior rejections from %s with grant limit %d", got, want, run, limit)
			}
		}
		const resume = `{"run_kind":"resume","generation":0}`
		add("old", resume, "request_changes", "config-A")
		add("accepted", resume, "approve", "config-A")
		check(0, "", 0)
		add("first", resume, "request_changes", "config-A")
		must(t, tx.QueryRowContext(ctx, "SELECT id FROM reviews WHERE task_id=? AND run_id='first'", fixtureTask).Scan(&firstID))
		add("other", `{"run_kind":"resume","generation":1}`, "request_changes", "config-A")
		add("manual", `{"run_kind":"recheck","generation":0}`, "request_changes", "config-A")
		add("verify", `{"run_kind":"resume","generation":0,"verification_only":true}`, "request_changes", "config-A")
		add("interrupted", `{"run_kind":"resume","generation":0,"review_budget":2}`, "", "")
		_, err := tx.ExecContext(ctx, `INSERT INTO events(task_id,kind,detail_json,created_at) VALUES(?,'task_input_stored','{"text":"repair_source"}',0)`, fixtureTask)
		must(t, err)
		check(1, "first", 3)
		add("second", resume, "request_changes", "config-A")
		check(2, "second", 3)
		add("replaced", resume, "request_changes", "config-B")
		check(0, "", 0)
		return nil
	}))
}

func TestReviewBudgetBindsLegacyAndCurrentFirstReceipt(t *testing.T) {
	current := ports.ReviewContinuation{FirstReviewID: 9, RunID: "run", ProductID: "product", Used: 4, GrantedLimit: 5}
	prior := current
	prior.FirstReviewID = 0
	if !sameReviewSeries(prior, current) {
		t.Fatal("legacy question did not match the same ledger")
	}
	prior.Used--
	if sameReviewSeries(prior, current) {
		t.Fatal("legacy comparison ignored changed usage")
	}
	prior = current
	prior.FirstReviewID++
	if sameReviewSeries(prior, current) {
		t.Fatal("different first reviews shared a grant")
	}
}

func TestRepairFailureLedgerBoundaries(t *testing.T) {
	s, ctx, task := fixtureLocal(t)
	p := ports.RunPreparation{Task: task.Summary.Task, Kind: ports.RunResume}
	p.Task.Generation = new(ports.Generation(0))
	cfg := &ports.ReviewerConfig{Digest: "config"}
	must(t, s.write(ctx, func(tx *sql.Tx) error {
		add := func(run string, mode string, verdict string) {
			t.Helper()
			_, err := tx.ExecContext(ctx, "INSERT INTO runs(id,task_id,kind,phase,created_at) VALUES(?,?,'resume','settled',0)", run, fixtureTask)
			must(t, err)
			_, err = tx.ExecContext(ctx, "INSERT INTO events(task_id,run_id,kind,detail_json,created_at) VALUES(?,?,'run_prepared',?,0)", fixtureTask, run, mode)
			must(t, err)
			if verdict != "" {
				_, err = tx.ExecContext(ctx, `INSERT INTO reviews(task_id,run_id,round,reviewer_kind,verdict,verdict_json,product_id,reviewer_sha256,created_at)
    VALUES(?,?,1,'codex',?,'{}','product','config',0)`, fixtureTask, run, verdict)
				must(t, err)
			}
		}
		receipt := func(run string, complete bool, signature string, used int) {
			t.Helper()
			result, err := tx.ExecContext(ctx, `INSERT INTO events(task_id,run_id,kind,detail_json,created_at) VALUES(?,?,'worker_dispatch_open','{"attempt":1}',0)`, fixtureTask, run)
			must(t, err)
			id, err := result.LastInsertId()
			must(t, err)
			for range 2 {
				_, err = tx.ExecContext(ctx, `INSERT INTO events(task_id,run_id,kind,detail_json,created_at)
     VALUES(?,?,'worker_repair_coverage',json_object('dispatch_id',?,'attempt',1,'complete',?,'failure_signature',?,'execution_failures',?),0)`, fixtureTask, run, id, complete, signature, used)
				must(t, err)
			}
		}
		check := func(failures, streak int, sig string) {
			t.Helper()
			c, err := reviewContinuation(ctx, tx, p, cfg)
			must(t, err)
			if c == nil || c.RepairFailures != failures || c.RepairStreak != streak || c.RepairSignature != sig {
				t.Fatalf("unexpected repair ledger: %+v", c)
			}
		}
		const resume = `{"run_kind":"resume","generation":0}`
		add("first", resume, "request_changes")
		receipt("first", false, "sig", 0)
		add("foreign", `{"run_kind":"resume","generation":1}`, "")
		receipt("foreign", false, "foreign", 7)
		add("recheck", `{"run_kind":"recheck","generation":0}`, "")
		receipt("recheck", false, "recheck", 8)
		add("verify", `{"run_kind":"resume","generation":0,"verification_only":true}`, "")
		receipt("verify", false, "verify", 6)
		check(1, 0, "sig")
		add("grant", `{"run_kind":"resume","generation":0,"review_budget":3}`, "")
		check(1, 0, "sig")
		receipt("grant", false, "sig", 2)
		check(2, 1, "sig")
		add("fixed", resume, "request_changes")
		receipt("fixed", true, "", 0)
		check(2, 0, "")
		add("next", resume, "")
		receipt("next", false, "other", 4)
		check(4, 0, "other")
		add("done", resume, "approve")
		add("new", resume, "request_changes")
		check(0, 0, "")
		return nil
	}))
}
