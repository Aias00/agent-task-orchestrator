package sqlite

import (
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

func TestWatchdogHistoricalErrorsAndMetricWriteCAS(t *testing.T) {
	store, ctx, task := fixtureLocal(t)
	err := store.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET created_at=90 WHERE id=?`, fixtureTask); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO watchdog_state
			(task_id,revision,status,sampled_at,sample_error,diff_error,metrics_json)
			VALUES(?,?,?,100,'SAMPLE_UNAVAILABLE','DIFF_UNAVAILABLE',?)`,
			fixtureTask, task.Revision, task.Summary.State, `{"observed_active_seconds":9,"observation":{"state":"quiet"}}`)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	sample, _, err := store.ReadWatchdog(ctx, fixtureTask)
	if err != nil || sample == nil || sample.State != ports.ObservationUnavailable {
		t.Fatalf("legacy sample: %#v %v", sample, err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(sample.Detail, &fields); err != nil ||
		string(fields["sample_error"]) != `"SAMPLE_UNAVAILABLE"` ||
		string(fields["diff_error"]) != `"DIFF_UNAVAILABLE"` ||
		string(fields["observed_active_seconds"]) != "9" {
		t.Fatalf("legacy record: %s (%v)", sample.Detail, err)
	}
	next := ports.WatchdogSample{
		Task: task.Summary.Task, Revision: task.Revision, At: time.Unix(103, 250_000_000),
		Detail: json.RawMessage(`{"observer_progress":"synthetic","prior_sampled_at":100,"observed_active_seconds":9}`),
	}
	if err := store.SaveWatchdog(ctx, next, nil); err != nil {
		t.Fatal(err)
	}
	late := next
	late.At = time.Unix(102, 0)
	late.Detail = json.RawMessage(`{"observer_progress":"late","prior_sampled_at":103.25}`)
	if err := store.SaveWatchdog(ctx, late, nil); !record.Is(err, ports.ErrBindingChanged) {
		t.Fatalf("late sample: %v", err)
	}
	conflict := next
	conflict.At = time.Unix(104, 0)
	if err := store.SaveWatchdog(ctx, conflict, nil); !record.Is(err, ports.ErrBindingChanged) {
		t.Fatalf("stale metric predecessor: %v", err)
	}
	sample, _, err = store.ReadWatchdog(ctx, fixtureTask)
	if err != nil || sample == nil {
		t.Fatalf("new sample: %#v %v", sample, err)
	}
	fields = nil
	if err := json.Unmarshal(sample.Detail, &fields); err != nil || string(fields["wall_seconds"]) != "13.25" ||
		fields["sample_error"] != nil || fields["diff_error"] != nil || string(fields["observed_active_seconds"]) != "9" {
		t.Fatalf("new record: %s (%v)", sample.Detail, err)
	}
}
