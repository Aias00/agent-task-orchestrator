package sqlite

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestHistoricalStatusFieldsAndDispatchRedaction(t *testing.T) {
	s, ctx, row := fixtureLocal(t)
	first := ports.RunID("run-00000000000000000000000000000001")
	second := ports.RunID("run-00000000000000000000000000000002")
	final := ports.RunID("run-00000000000000000000000000000003")
	frozen := int64(60)
	row.Spec.Contract.LegacyTimeoutSeconds = &frozen
	digest := strings.Repeat("a", 64)
	if err := s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO runs(id,task_id,kind,phase,outcome,error_code,created_at,settled_at,timeout_seconds,timeout_source,worker_timed_out)
			VALUES(?,?,'initial','settled','blocked','TIMEOUT',1,2,NULL,NULL,NULL),
				  (?,?,'resume','settled','blocked','TIMEOUT',3,4,90,'resume_override',1),
				  (?,?,'host_finalize','settled','blocked',NULL,5,6,NULL,NULL,NULL)`,
			first, fixtureTask, second, fixtureTask, final, fixtureTask)
		if err != nil {
			return err
		}
		if _, err = s.event(ctx, tx, fixtureTask, &second, "task_input_snapshot", map[string]any{"revision": 1, "sha256": digest, "ids": []string{"private-input-id"}, "text": "hidden-input"}); err != nil {
			return err
		}
		_, err = s.event(ctx, tx, fixtureTask, &second, "verification_dispatch_open", map[string]any{
			"source": "host_checks", "execution": "unknown", "side_effects": "unknown", "command": "/private/tool", "stdout": "secret-diagnostic", "run_id": "wrong-run"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	history, repeated, err := s.StatusHistory(ctx, row)
	if err != nil || len(history) != 3 || repeated != nil {
		t.Fatalf("history=%+v repeated=%+v err=%v", history, repeated, err)
	}
	if history[0]["run_id"] != first || history[0]["created_at"] != float64(1) || history[0]["worker_timed_out"] != false ||
		*history[0]["timeout_seconds"].(*int64) != frozen || history[0]["timeout_source"] != "legacy" ||
		history[1]["worker_timed_out"] != true || history[1]["timeout_source"] != "resume_override" ||
		history[2]["timeout_source"] != "not_applicable" {
		t.Fatalf("historical fields %+v", history)
	}
	uncertainty, err := s.ExecutionUncertainty(ctx, fixtureTask, &second)
	if err != nil || uncertainty["source"] != "host_checks" || *uncertainty["run_id"].(*ports.RunID) != second {
		t.Fatalf("uncertainty=%+v err=%v", uncertainty, err)
	}
	wire, err := json.Marshal([]any{history, uncertainty})
	if err != nil || !strings.Contains(string(wire), digest) {
		t.Fatalf("wire=%s err=%v", wire, err)
	}
	for _, forbidden := range []string{"private-input-id", "hidden-input", "/private/tool", "secret-diagnostic", "wrong-run"} {
		if strings.Contains(string(wire), forbidden) {
			t.Fatalf("private historical field %q", forbidden)
		}
	}
	if err := s.write(ctx, func(tx *sql.Tx) error {
		_, err := s.event(ctx, tx, fixtureTask, &second, "verification_dispatch_resolved", map[string]any{"source": "host_checks"})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if uncertainty, err := s.ExecutionUncertainty(ctx, fixtureTask, &second); err != nil || uncertainty != nil {
		t.Fatalf("resolved uncertainty=%+v err=%v", uncertainty, err)
	}
}

func TestHistoricalStatusRecognizesWorkerStartAndUnacknowledgedInput(t *testing.T) {
	s, ctx, _ := fixtureLocal(t)
	run := ports.RunID("run-00000000000000000000000000000001")
	appendEvent := func(kind string, data any) {
		t.Helper()
		if err := s.write(ctx, func(tx *sql.Tx) error { _, err := s.event(ctx, tx, fixtureTask, &run, kind, data); return err }); err != nil {
			t.Fatal(err)
		}
	}
	appendEvent("worker_started", map[string]any{})
	u, err := s.ExecutionUncertainty(ctx, fixtureTask, &run)
	if err != nil || u["source"] != "legacy_worker_start" {
		t.Fatalf("legacy worker fence %+v %v", u, err)
	}
	appendEvent("worker_finished", map[string]any{})
	offer := map[string]any{"input_id": "input-private", "thread_id": "thread-private", "turn_id": "turn-private", "authority": map[string]any{"epoch": 0}}
	appendEvent("native_input_offered", offer)
	u, err = s.ExecutionUncertainty(ctx, fixtureTask, &run)
	if err != nil || u["code"] != ports.ErrInputDeliveryUnknown || len(u) != 2 {
		t.Fatalf("input fence %+v %v", u, err)
	}
	appendEvent("native_input_ack", offer)
	u, err = s.ExecutionUncertainty(ctx, fixtureTask, &run)
	if err != nil || u != nil {
		t.Fatalf("acknowledged input fence %+v %v", u, err)
	}
}
