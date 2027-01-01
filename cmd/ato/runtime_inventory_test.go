package main

import (
	"database/sql"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func TestRuntimeStatusIncludesUnsettledLedgers(t *testing.T) {
	f := legacyRuntimeCLI(t, fixtureFindOutput+fixtureWorkerOK)
	status := func() ports.RuntimeReport {
		return value[ports.RuntimeReport](t, f.call(t, "system", "runtime-status"))
	}
	empty := status()
	if empty.ActiveRuns == nil || empty.Unresolved == nil || empty.PendingCommands == nil || empty.Draining {
		t.Fatalf("empty inventory must provide explicit lists: %+v", empty)
	}
	args := f.spec(t, `{"objective":"Synthetic task","scope":"fixture","authorization":"fixture",
		"acceptance":[{"id":"review","kind":"manual","description":"Review fixture"}]}`, "")
	task := runtimeTaskID(t, f.call(t, append([]string{"run", "--foreground"}, args...)...))
	layout := host.LayoutFromEnv()
	db, err := sql.Open("sqlite", layout.TasksDB)
	requireNoError(t, err)
	defer db.Close()
	_, err = db.Exec("UPDATE tasks SET active_run_id=NULL WHERE id=?", task)
	requireNoError(t, err)
	_, err = db.Exec(`INSERT INTO events(task_id,kind,detail_json,created_at) VALUES(?,'worker_dispatch_open','{}',1)`, task)
	requireNoError(t, err)
	f.call(t, "system", "drain", "--mode", "drain")

	requests, err := sql.Open("sqlite", layout.RequestsDB)
	requireNoError(t, err)
	defer requests.Close()
	_, err = requests.Exec(`INSERT INTO requests(principal,key_hash,args_hash,operation,state,created_at)
		VALUES ('fixture','key','args','submit','unresolved',1)`)
	requireNoError(t, err)

	requireNoError(t, sqlite.InitializeNode(t.Context(), layout.NodeJournalDB))
	node, err := sql.Open("sqlite", layout.NodeJournalDB)
	requireNoError(t, err)
	defer node.Close()
	_, err = node.Exec("INSERT INTO commands(id,task_id,digest,state) VALUES('fixture-command',?,'digest','reserved')", task)
	requireNoError(t, err)

	blocked := status()
	issues := value[host.RuntimeIssues](t, f.call(t, "system", "runtime-status", "--issues"))
	if issues.Scope != "local_execution" || len(issues.Unresolved) != 1 || len(issues.Historical) != 1 || issues.Historical[0].Task != task || issues.Pending != 1 {
		t.Fatalf("local issues %+v", issues)
	}
	if !blocked.Draining || len(blocked.ActiveRuns) != 0 ||
		len(blocked.Unresolved) != 1 || blocked.Unresolved[0].Reason != ports.ErrRequestUnresolved ||
		len(blocked.HistoricalUnresolved) != 1 || blocked.HistoricalUnresolved[0].Ref.TaskID != task ||
		blocked.HistoricalUnresolved[0].Reason != ports.ErrExecutionUnknown ||
		len(blocked.PendingCommands) != 1 || blocked.PendingCommands[0].State != ports.CommandPending {
		t.Fatalf("incomplete runtime inventory: %+v", blocked)
	}
	_, err = db.Exec(`INSERT INTO events(task_id,kind,detail_json,created_at) VALUES(?,'worker_dispatch_resolved','{}',2)`, task)
	requireNoError(t, err)
	_, err = requests.Exec("UPDATE requests SET state='complete',result_json='{}' WHERE key_hash='key'")
	requireNoError(t, err)
	_, err = node.Exec("UPDATE commands SET state='recorded',result='{}'")
	requireNoError(t, err)
	clear := status()
	if !clear.Draining || len(clear.ActiveRuns)+len(clear.Unresolved)+len(clear.PendingCommands) != 0 {
		t.Fatalf("reconciled inventory: %+v", clear)
	}
}
