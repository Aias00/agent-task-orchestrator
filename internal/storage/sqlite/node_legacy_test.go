package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

// Write the frozen Python v1 rows directly, independent of Go journal writers.
func TestPythonV1JournalRecognizesReadOnlyReceiptsAndFences(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ATO_HOME", home)
	t.Setenv("CODEX_HOME", filepath.Join(home, "codex"))
	path := filepath.Join(home, "node-journal.db")
	ctx := context.Background()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	node := ports.NodeBinding{Cluster: "fixture", Node: "node", Instance: "node-00000000000000000000000000000001"}
	cmd := ports.CommandRecord{ID: "command-00000000000000000000000000000001", TaskID: fixtureTask, Kind: ports.CommandSubmit, Version: 3, Digest: "fixture-digest"}
	run := ports.RunID("run-00000000000000000000000000000001")
	result := `{"schema_version": 1, "ok": true, "data": {"run_id":"run-00000000000000000000000000000001","reconciled":true}, "error": null}`
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{`PRAGMA journal_mode=WAL`, nil},
		{`CREATE TABLE identity(id INTEGER PRIMARY KEY CHECK(id=1), instance TEXT NOT NULL, cluster_id TEXT, node_id TEXT)`, nil},
		{`CREATE TABLE commands(id TEXT PRIMARY KEY,task_id TEXT NOT NULL,digest TEXT NOT NULL,state TEXT NOT NULL,run_id TEXT,previous_run_id TEXT,result TEXT)`, nil},
		{`CREATE TABLE fences(task_id TEXT PRIMARY KEY,version INTEGER NOT NULL,epoch INTEGER NOT NULL)`, nil},
		{`INSERT INTO identity VALUES(1,?,?,?)`, []any{node.Instance, node.Cluster, node.Node}},
		{`INSERT INTO commands VALUES(?,?,?,'recorded',?,NULL,?)`, []any{cmd.ID, cmd.TaskID, cmd.Digest, run, result}},
		{`INSERT INTO commands VALUES('command-00000000000000000000000000000002',?,?,'reserved',NULL,?,NULL)`, []any{cmd.TaskID, "second", run}},
		{`INSERT INTO fences VALUES(?,3,7)`, []any{cmd.TaskID}},
		{`PRAGMA user_version=1`, nil},
	} {
		if _, err := db.ExecContext(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatal(err)
		}
	}
	ro, err := OpenNode(ctx, path, fixtureCodec{}, true)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	fence := ports.NodeFence{Binding: node, TaskID: cmd.TaskID, Version: 3, Epoch: 7}
	got, err := ro.ReadCommand(ctx, fence, cmd)
	if err != nil || got == nil || got.State != ports.EffectApplied || !record.Equal(got.RunID, &run) || string(got.Receipt) != result {
		t.Fatalf("historical receipt %+v %v", got, err)
	}
	last, err := ro.LastRun(ctx, cmd.TaskID)
	if err != nil || !record.Equal(last, &run) {
		t.Fatalf("historical run %+v %v", last, err)
	}
	ambiguous := cmd
	ambiguous.ID, ambiguous.Digest, ambiguous.Kind = "command-00000000000000000000000000000002", "second", ports.CommandResume
	got, err = ro.ReadCommand(ctx, fence, ambiguous)
	if err != nil || got == nil || got.State != ports.EffectUnknown || got.RunID != nil || !record.Equal(got.PreviousRunID, &run) {
		t.Fatalf("historical reservation %+v %v", got, err)
	}
	writable, err := OpenNode(ctx, path, fixtureCodec{}, false)
	if err != nil {
		t.Fatal(err)
	}
	defer writable.Close()
	if b, err := writable.BindNode(ctx, node.Cluster, node.Node); err != nil || b != node {
		t.Fatalf("pinned identity %+v %v", b, err)
	}
	if _, err := writable.ReserveCommand(ctx, *got); !record.Is(err, ports.ErrRequestUnresolved) {
		t.Fatalf("ambiguous replay %v", err)
	}
	fresh := ambiguous
	fresh.ID, fresh.Digest = "command-00000000000000000000000000000003", "fresh"
	if _, err := writable.ReserveCommand(ctx, ports.JournalEntry{Command: fresh, Fence: fence}); !record.Is(err, ports.ErrExecutionUnknown) {
		t.Fatalf("replacement of ambiguous launch reservation %v", err)
	}
	if replacement, err := ro.ReadCommand(ctx, fence, fresh); err != nil || replacement != nil {
		t.Fatalf("uncertain reservation created another command: %+v %v", replacement, err)
	}
	changed := cmd
	changed.Digest = "wrong"
	if _, err := ro.ReadCommand(ctx, fence, changed); !record.Is(err, ports.ErrRequestConflict) {
		t.Fatalf("digest replay %v", err)
	}
	fence.Epoch--
	if _, err := ro.ReadCommand(ctx, fence, cmd); !record.Is(err, ports.ErrLeaseLost) {
		t.Fatalf("stale fence %v", err)
	}
	if _, err := writable.BindNode(ctx, node.Cluster, "wrong-node"); !record.Is(err, ports.ErrBindingChanged) {
		t.Fatalf("repin %v", err)
	}
}
