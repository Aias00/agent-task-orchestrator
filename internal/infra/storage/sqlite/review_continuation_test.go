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
		check := func(want int, run ports.RunID, limit int) {
			t.Helper()
			got, err := reviewContinuation(ctx, tx, p, cfg)
			must(t, err)
			if want == 0 && got != nil || want > 0 && (got == nil || got.Used != want || got.RunID != run || got.GrantedLimit != limit) {
				t.Fatalf("continuation = %+v, want %d prior rejections from %s with grant limit %d", got, want, run, limit)
			}
		}
		const resume = `{"run_kind":"resume","generation":0}`
		add("old", resume, "request_changes", "config-A")
		add("accepted", resume, "approve", "config-A")
		check(0, "", 0)
		add("first", resume, "request_changes", "config-A")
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
