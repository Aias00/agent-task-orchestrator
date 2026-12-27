package sqlite

import (
	"strconv"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func TestRuntimeSQLiteBusyRetriesACPReceipt(t *testing.T) {
	s, ctx, _ := fixtureLocal(t)
	lock, err := connect(s.path, "rw")
	must(t, err)
	defer lock.Close()
	tx, err := lock.BeginTx(ctx, nil)
	must(t, err)
	defer tx.Rollback()
	must(t, s.writer.PingContext(ctx))
	if _, err := s.writer.ExecContext(ctx, "PRAGMA busy_timeout=20"); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		done <- s.RecordACPReceipt(ctx, ports.ACPReceipt{State: ports.EffectApplied,
			Dispatch: ports.ACPDispatch{Intent: ports.ACPIntent{RequestID: "missing-request"}},
			Receipt:  ports.JSONDocument(`{"delivery":"finished"}`)})
	}()
	select {
	case err := <-done:
		t.Fatalf("appeared to give up after the driver's 20ms busy timeout: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	must(t, tx.Rollback())
	select {
	case err := <-done:
		if !record.Is(err, ports.ErrNotFound) {
			t.Fatalf("expected missing receipt after contention: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("write did not retry")
	}
	var rows int
	if err := lock.QueryRowContext(ctx, "SELECT count(*) FROM acpx_reviews").Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("missing ACP request mutated the ledger: %d, %v", rows, err)
	}
}

func TestRuntimeSQLiteReadonlyProbeAndFutureSchema(t *testing.T) {
	s, ctx, _ := fixtureLocal(t)
	external, err := connect(s.path, "rw")
	must(t, err)
	defer external.Close()
	lock, err := external.BeginTx(ctx, nil)
	must(t, err)
	defer lock.Rollback()
	probe, err := OpenLocal(ctx, s.path, fixtureCodec{}, "fixture", true)
	must(t, err)
	if probe.writer != nil {
		t.Fatal("read-only probe provisioned a write connection")
	}
	if _, err := probe.Task(ctx, fixtureTask); err != nil {
		t.Fatal(err)
	}
	if _, err := probe.reader.ExecContext(ctx, "PRAGMA user_version=1"); err == nil {
		t.Fatal("reader permits writes")
	}
	must(t, probe.Close())
	must(t, lock.Rollback())

	future := ports.LocalSchemaVersion + 1
	if _, err := external.ExecContext(ctx, "PRAGMA user_version="+strconv.Itoa(future)); err != nil {
		t.Fatal(err)
	}
	for _, readonly := range []bool{true, false} {
		if _, err := OpenLocal(ctx, s.path, fixtureCodec{}, "fixture", readonly); !record.Is(err, ports.ErrLocalSchemaMismatch) {
			t.Fatalf("opened future schema read-only=%v: %v", readonly, err)
		}
	}
	if got, err := version(ctx, external); err != nil || got != future {
		t.Fatalf("changed future version: %d %v", got, err)
	}
}

func TestRuntimeNotificationDedupeConflictPreservesFirst(t *testing.T) {
	s, ctx, task := fixtureLocal(t)
	if task.Summary.State != "queued" || task.Summary.Task.ID != fixtureTask {
		t.Fatalf("bad task row: %+v", task.Summary)
	}
	n := ports.Notification{TaskID: fixtureTask, Kind: ports.NoticeCompletion, Target: task.Origin.SessionID, DedupeKey: "completion:synthetic", Body: "done"}
	first, err := s.EnqueueNotice(ctx, n)
	must(t, err)
	next, err := s.EnqueueNotice(ctx, n)
	if err != nil || first.ID != next.ID {
		t.Fatalf("exact replay changed ID: %+v, %v", next, err)
	}
	n.Body = "done again"
	if _, err := s.EnqueueNotice(ctx, n); !record.Is(err, ports.ErrRequestConflict) {
		t.Fatalf("conflicting replay accepted: %v", err)
	}
	pending, err := s.Pending(ctx)
	if err != nil || len(pending) != 1 || pending[0].ID != first.ID || pending[0].Body != "done" {
		t.Fatalf("changed original notice: %+v, %v", pending, err)
	}
}
