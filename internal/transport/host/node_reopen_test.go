package host

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
)

func TestOfflineNodeReopen(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	t.Setenv("ATO_HOME", root)
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	layout := LayoutFromEnv()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err := Maintenance(ctx, layout, "initialize", "local")
	must(err)
	local, err := sqlite.OpenLocal(ctx, layout.TasksDB, contract.Codec{}, "local", false)
	must(err)
	_, err = local.CommitDrain(ctx, "local-operator", ports.Drain)
	must(local.Close())
	must(err)
	check := func(allowed bool) {
		t.Helper()
		_, err := Maintenance(ctx, layout, "reopen-node", "node")
		if (err == nil) != allowed {
			t.Fatalf("allowed=%t err=%v", allowed, err)
		}
		_, drained, err := sqlite.UpgradeSourceSchema(ctx, layout.TasksDB)
		must(err)
		if drained == allowed {
			t.Fatal("unexpected admission state")
		}
	}
	check(false)
	_, err = Maintenance(ctx, layout, "initialize", "node")
	must(err)
	for _, path := range []string{filepath.Join(filepath.Dir(layout.NodeJournalDB), "service.lock"), filepath.Join(layout.StateRoot, "observer.lock")} {
		lease, err := (platform.Locks{}).Acquire(ctx, path, false)
		must(err)
		check(false)
		must(lease.Release())
	}
	db, err := sql.Open("sqlite", sqlite.ParentPath(layout.TasksDB))
	must(err)
	_, err = db.Exec("PRAGMA user_version=3")
	must(err)
	must(db.Close())
	check(false)
	_, err = Maintenance(ctx, layout, "migrate", "parent")
	must(err)
	check(true)
	check(true)
}
