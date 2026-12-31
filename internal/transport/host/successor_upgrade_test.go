package host

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
)

func TestSuccessorUpgradeRehearsalAndRecovery(t *testing.T) {
	for _, version := range []int{7, 8} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			ctx := t.Context()
			root := t.TempDir()
			source := filepath.Join(root, "tasks.db")
			layout := Layout{TasksDB: source, RequestsDB: sqlite.RequestPath(source), NodeJournalDB: filepath.Join(root, "cluster.db")}
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			must(sqlite.InitializeLocal(ctx, source))
			must(sqlite.InitializeRequests(ctx, layout.RequestsDB))
			must(sqlite.InitializeParents(ctx, source))
			const successorTables = "SELECT name FROM sqlite_schema WHERE type='table' AND (name GLOB 'budget_*' OR name='execution_archive')"
			schema := func(path string, expected int) {
				t.Helper()
				db, err := sql.Open("sqlite", path)
				must(err)
				defer db.Close()
				var actual int
				must(db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&actual))
				if actual != expected {
					t.Fatalf("expected schema %d, observed %d", expected, actual)
				}
				if path == sqlite.ParentPath(source) {
					return
				}
				var ledgers int
				must(db.QueryRowContext(ctx, "SELECT count(*) FROM ("+successorTables+")").Scan(&ledgers))
				if (expected == ports.LocalSchemaVersion) != (ledgers > 0) {
					t.Fatalf("schema %d contains %d successor tables", expected, ledgers)
				}
			}
			db, err := sql.Open("sqlite", source)
			must(err)
			// Rehearse from the old layout, including an empty ledger namespace.
			var drop string
			must(db.QueryRowContext(ctx, "SELECT group_concat('DROP TABLE '||quote(name)||';','') FROM ("+successorTables+" ORDER BY rowid DESC)").Scan(&drop))
			_, err = db.ExecContext(ctx, drop)
			must(err)
			if version == 7 {
				_, err = db.ExecContext(ctx, "DROP INDEX idx_host_check_open_key; DROP INDEX idx_host_check_claim_key; DROP INDEX idx_host_check_settlement")
				must(err)
			}
			_, err = db.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version=%d", version))
			must(err)
			must(db.Close())
			must(sqlite.DrainLegacyLocal(ctx, source, "operator"))
			dest := filepath.Join(root, "backup")
			saved, err := SnapshotUpgradeSource(ctx, layout, dest)
			must(err)
			if saved["schema"] != version || saved["draining"] != true {
				t.Fatal(saved)
			}
			copyDB := filepath.Join(dest, "v2", "ato.db")
			schema(copyDB, version)
			for _, db := range []string{copyDB, source} {
				result, err := Maintenance(ctx, Layout{TasksDB: db}, "migrate", "local")
				must(err)
				if result.(map[string]int)["local"] != ports.LocalSchemaVersion {
					t.Fatal(result)
				}
				schema(db, ports.LocalSchemaVersion)
				current, draining, err := sqlite.UpgradeSourceSchema(ctx, db)
				must(err)
				if current != ports.LocalSchemaVersion || !draining {
					t.Fatal(current, draining)
				}
			}
			for range 2 {
				ack, err := Maintenance(ctx, layout, "rollback", "parent")
				must(err)
				if ack.(map[string]int)["parent"] != 3 {
					t.Fatal(ack)
				}
				schema(sqlite.ParentPath(source), 3)
			}
		})
	}
}
