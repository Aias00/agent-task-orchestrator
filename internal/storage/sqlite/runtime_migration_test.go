package sqlite

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

func TestRuntimeSQLiteBusyRetriesACPReceipt(t *testing.T) {
	s, ctx, _ := fixtureLocal(t)
	lock, err := connect(s.path, "rw")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	tx, err := lock.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := s.writer.PingContext(ctx); err != nil {
		t.Fatal(err)
	}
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
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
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
	if err != nil {
		t.Fatal(err)
	}
	defer external.Close()
	lock, err := external.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback()
	probe, err := OpenLocal(ctx, s.path, fixtureCodec{}, "fixture", true)
	if err != nil {
		t.Fatal(err)
	}
	if probe.writer != nil {
		t.Fatal("read-only probe provisioned a write connection")
	}
	if _, err := probe.Task(ctx, fixtureTask); err != nil {
		t.Fatal(err)
	}
	if _, err := probe.reader.ExecContext(ctx, "PRAGMA user_version=1"); err == nil {
		t.Fatal("reader permits writes")
	}
	if err := probe.Close(); err != nil {
		t.Fatal(err)
	}
	if err := lock.Rollback(); err != nil {
		t.Fatal(err)
	}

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

func TestRuntimeLegacySchemaDecisions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version int
		remove  []string
		wal     bool
	}{
		{"schema2", 2, []string{"  spec_timeout_source TEXT,\n", "  timeout_seconds INTEGER,\n", "  timeout_source TEXT,\n"}, false},
		{"schema2_wal", 2, []string{"  spec_timeout_source TEXT,\n", "  timeout_seconds INTEGER,\n", "  timeout_source TEXT,\n"}, true},
		{"unversioned_child", 0, []string{"  child_pid INTEGER,\n", "  child_pid_identity TEXT,\n"}, false},
		{"drained_schema5", 5, []string{"  child_pid INTEGER,\n", "  child_pid_identity TEXT,\n", "  spec_timeout_source TEXT,\n", "  timeout_seconds INTEGER,\n", "  timeout_source TEXT,\n"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "fixture.db")
			raw, err := connect(path, "rwc")
			if err != nil {
				t.Fatal(err)
			}
			defer raw.Close()
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			if tc.wal {
				_, err = raw.ExecContext(ctx, "PRAGMA journal_mode=WAL")
				must(err)
			}
			ddl := localDDL
			for _, field := range tc.remove {
				ddl = strings.Replace(ddl, field, "", 1)
			}
			_, err = raw.ExecContext(ctx, ddl)
			must(err)
			tx, err := raw.BeginTx(ctx, nil)
			must(err)
			must(setVersion(ctx, tx, tc.version))
			const run = "run-00000000000000000000000000000001"
			_, err = tx.ExecContext(ctx, `INSERT INTO tasks(id,repo_root,repo_key,base_commit,branch,worktree_path,spec_json,spec_sha256,status,
				active_run_id,acceptance_json,created_at,updated_at) VALUES(?,'/repo','/repo/.git','base','branch','/wt',
				'{"worker_contract":{"timeout_seconds":42}}','digest','stopped',?,'{"disposition":"accepted","criteria":[]}',1,2)`, fixtureTask, run)
			must(err)
			_, err = tx.ExecContext(ctx, `INSERT INTO runs(id,task_id,kind,phase,created_at) VALUES(?,?,'initial','settled',1)`, run, fixtureTask)
			must(err)
			_, err = tx.ExecContext(ctx, `INSERT INTO events(task_id,run_id,kind,detail_json,created_at) VALUES(?,?,'task_submitted','{}',1)`, fixtureTask, run)
			must(err)
			must(tx.Commit())
			history := func() [3]string {
				t.Helper()
				var rows [3]string
				must(raw.QueryRowContext(ctx, `SELECT json_array(id,repo_root,repo_key,base_commit,branch,worktree_path,spec_json,spec_sha256,status,
					active_run_id,acceptance_json,created_at,updated_at) FROM tasks`).Scan(&rows[0]))
				must(raw.QueryRowContext(ctx, `SELECT json_array(id,task_id,kind,phase,created_at) FROM runs`).Scan(&rows[1]))
				must(raw.QueryRowContext(ctx, `SELECT json_array(task_id,run_id,kind,detail_json,created_at) FROM events`).Scan(&rows[2]))
				return rows
			}
			before := history()
			if _, err = OpenLocal(ctx, path, fixtureCodec{}, "fixture", false); !record.Is(err, ports.ErrLocalSchemaMismatch) {
				t.Fatalf("historical database opened automatically: %v", err)
			}
			if tc.version == 5 {
				if _, err = MigrateLocal(ctx, path, ports.NotificationUpgrade); !record.Is(err, ports.ErrBusy) {
					t.Fatalf("upgrade bypassed drain: %v", err)
				}
				must(DrainLegacyLocal(ctx, path, "fixture"))
			}
			for range 2 {
				if tc.version == 5 {
					_, err = MigrateLocal(ctx, path, ports.NotificationUpgrade)
					must(err)
					var count int
					must(raw.QueryRowContext(ctx, `SELECT count(*) FROM pragma_table_info('runs') WHERE name IN ('child_pid','child_pid_identity','timeout_seconds','timeout_source')`).Scan(&count))
					if count != 4 {
						t.Fatalf("missing migrated columns: %d", count)
					}
					var pid, timeout *int64
					var birth, source, specSource *string
					must(raw.QueryRowContext(ctx, `SELECT child_pid,child_pid_identity,timeout_seconds,timeout_source,spec_timeout_source FROM runs JOIN tasks ON runs.task_id=tasks.id`).Scan(&pid, &birth, &timeout, &source, &specSource))
					if pid != nil || birth != nil || timeout != nil || source != nil || specSource != nil {
						t.Fatal("migration invented historical metadata")
					}
				} else {
					want := ports.ErrStateCorrupt
					if tc.wal {
						want = ports.ErrLocalSchemaMismatch
					}
					if err := InitializeLocal(ctx, path); !record.Is(err, want) {
						t.Fatalf("initialize changed historical journal: %v", err)
					}
					if _, err := MigrateLocal(ctx, path, ports.NotificationUpgrade); tc.wal && !record.Is(err, ports.ErrBusy) || !tc.wal && !record.Is(err, ports.ErrStateCorrupt) {
						t.Fatalf("unexpected explicit upgrade result: %v", err)
					}
				}
				if after := history(); after != before {
					t.Fatalf("historical rows changed: %v", after)
				}
				var integrity string
				must(raw.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&integrity))
				if integrity != "ok" {
					t.Fatal(integrity)
				}
				var foreignKeys int
				must(raw.QueryRowContext(ctx, "SELECT count(*) FROM pragma_foreign_key_check").Scan(&foreignKeys))
				if foreignKeys != 0 {
					t.Fatal("foreign key violation")
				}
				want := tc.version
				if want == 5 {
					want = ports.LocalSchemaVersion
				}
				if got, err := version(ctx, raw); err != nil || got != want {
					t.Fatalf("version %d, want %d: %v", got, want, err)
				}
			}
		})
	}
}

func TestRuntimeNotificationDedupeConflictPreservesFirst(t *testing.T) {
	s, ctx, task := fixtureLocal(t)
	if task.Summary.State != "queued" || task.Summary.Task.ID != fixtureTask {
		t.Fatalf("bad task row: %+v", task.Summary)
	}
	n := ports.Notification{TaskID: fixtureTask, Kind: ports.NoticeCompletion, Target: task.Origin.SessionID, DedupeKey: "completion:synthetic", Body: "done"}
	first, err := s.EnqueueNotice(ctx, n)
	if err != nil {
		t.Fatal(err)
	}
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
