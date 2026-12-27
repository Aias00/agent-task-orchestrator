package http_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	parentfixture "github.com/Aias00/agent-task-orchestrator/internal/testkit/testfixture/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	rest "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
	"github.com/Aias00/agent-task-orchestrator/web/workbench"
)

func TestExecutionBoardBrowser(t *testing.T) {
	playwright := os.Getenv("ATO_BOARD_PLAYWRIGHT")
	if playwright == "" {
		t.Skip("set ATO_BOARD_PLAYWRIGHT to the Playwright module entry point")
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	root := t.TempDir()
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("ATO_HOME", filepath.Join(root, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	t.Setenv("ATO_REPO_ROOT", "")
	ctx := t.Context()
	layout := host.LayoutFromEnv()
	_, err := host.Maintenance(ctx, layout, "initialize", "local")
	must(err)
	local, err := host.Bootstrap(ctx)
	must(err)
	t.Cleanup(func() { must(local.Close()) })

	repo := ports.Repository{Alias: "fixture", Root: filepath.Join(root, "fixture"), Key: "fixture-repo"}
	cfg := boardConfig(ports.LocalAuthority)
	cfg.ExecutionBoardActions = true
	cfg.Repositories = map[ports.RepoAlias]ports.Repository{repo.Alias: repo}
	alice := cfg.Principals["alice"]
	alice.Repos = map[ports.RepoAlias]bool{repo.Alias: true}
	cfg.Principals["alice"] = alice
	reader := cfg.Principals["reader"]
	reader.Scopes = map[ports.Scope]bool{ports.ScopeRead: true}
	cfg.Principals["reader"] = reader
	must(local.ConfigureLocal(cfg))

	base := ports.GitOID(strings.Repeat("a", 40))
	parentDoc := fmt.Appendf(nil, `{"base_commit":%q,"repo_alias":%q,"repo_root":%q,"repo_key":%q,
		"max_parallel":2,"order":["prepare","package"],"parent":{"worker_contract":{"objective":"Synthetic release","acceptance":[]}},
		"nodes":[{"id":"prepare","depends_on":[],"spec":{"worker_contract":{"objective":"Prepare inputs","acceptance":[]}}},
		{"id":"package","depends_on":["prepare"],"spec":{"worker_contract":{"objective":"Package release","acceptance":[]}}}]}`,
		base, repo.Alias, repo.Root, repo.Key)
	parentDoc = parentfixture.Frozen(t, parentDoc)
	parent, err := local.Parents.CreateParent(ctx, ports.ParentAdmission{
		Definition: ports.ParentDefinition{Document: parentDoc},
		Request: ports.RequestIntent{Caller: ports.Caller{Principal: "alice", Authority: ports.LocalAuthority},
			Operation: ports.OpSubmit, Key: "board-browser-smoke", Digest: contract.SHA256(parentDoc)},
	})
	must(err)
	taskID := ports.TaskID("task-00000000000000000000000000000001")
	runID := ports.RunID("run-00000000000000000000000000000001")
	seedBrowserRun(t, layout.TasksDB, local, taskID, runID, base)
	questionTask := ports.TaskID("task-00000000000000000000000000000002")
	spec := json.RawMessage(`{"worker_contract":{"objective":"Synthetic question task","acceptance":[]}}`)
	_, err = local.Local.CreateTask(ctx, ports.TaskCreation{Task: ports.TaskRecord{
		Summary: ports.TaskSummary{Task: ports.TaskBinding{ID: questionTask, Kind: ports.StandaloneTask,
			Repository: contract.WorkspaceRepository(local.App.WorkspaceDir, "alice", questionTask)}},
		Spec: ports.FrozenSpec{Document: spec, Base: base, Digest: contract.SHA256(spec)},
	}})
	must(err)
	question, err := local.Local.OpenQuestion(ctx, ports.Question{TaskID: questionTask, Kind: "clarification", Text: "Please answer the synthetic question."}, nil)
	must(err)
	acceptanceTask := ports.TaskID("task-00000000000000000000000000000004")
	seedBrowserAcceptance(t, layout.TasksDB, local, acceptanceTask, base)

	webRoot, err := filepath.Abs("../../../web/workbench")
	must(err)
	files, err := workbench.Release()
	must(err)
	assets, err := rest.LoadExecutionBoardAssets(files)
	must(err)
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	must(err)
	origin := "http://" + listener.Addr().String()
	cfg.AllowedHosts = map[string]bool{listener.Addr().String(): true}
	cfg.AllowedOrigins = map[string]bool{origin: true}
	handler := (&rest.Service{Config: cfg, Gateway: local.Gateway, BasePath: "/local",
		Ops: catalog.ServerOperations(ports.LocalAuthority, false), ExecutionBoardAssets: assets}).NewHandler()
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })

	cmdCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	script := filepath.Join(webRoot, "tests", "browser-smoke.mjs")
	cmd := exec.CommandContext(cmdCtx, "node", script, playwright, origin+boardMount+"/",
		alice.Token, string(parent.Task.ID), string(parent.Children[1].Task.ID), string(taskID), string(runID),
		string(questionTask), question.Occurrence.ID, reader.Token, string(acceptanceTask))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("browser smoke: %v\n%s", err, out)
	}
	t.Log(strings.TrimSpace(string(out)))
}

func seedBrowserAcceptance(t *testing.T, database string, local *host.Services, taskID ports.TaskID, base ports.GitOID) {
	t.Helper()
	ctx := t.Context()
	spec := json.RawMessage(`{"worker_contract":{"objective":"Synthetic manual acceptance","acceptance":[{"id":"manual","kind":"manual","description":"Review the fixture product."}]}}`)
	binding := ports.TaskBinding{ID: taskID, Kind: ports.StandaloneTask,
		Repository: contract.WorkspaceRepository(local.App.WorkspaceDir, "alice", taskID)}
	if _, err := local.Local.CreateTask(ctx, ports.TaskCreation{Task: ports.TaskRecord{
		Summary: ports.TaskSummary{Task: binding}, Spec: ports.FrozenSpec{Document: spec, Base: base, Digest: contract.SHA256(spec)},
	}}); err != nil {
		t.Fatal(err)
	}
	run := ports.RunID("run-00000000000000000000000000000004")
	product := fmt.Sprintf(`{"product_id":%q,"run_id":%q,"base":%q,"commit":%q}`,
		"product-"+strings.Repeat("a", 64), run, base, base)
	db, err := sql.Open("sqlite", database)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.ExecContext(ctx, `INSERT INTO runs(id,task_id,kind,phase,outcome,created_at,settled_at)
		VALUES(?,?,'initial','settled','completed',100,200)`, run, taskID); err != nil {
		t.Fatal(err)
	}
	if _, err = db.ExecContext(ctx, `UPDATE tasks SET status='awaiting_acceptance',active_run_id=?,product_json=? WHERE id=?`,
		run, product, taskID); err != nil {
		t.Fatal(err)
	}
}

func seedBrowserRun(t *testing.T, database string, local *host.Services, taskID ports.TaskID, runID ports.RunID, base ports.GitOID) {
	t.Helper()
	ctx := t.Context()
	spec := json.RawMessage(`{"worker_contract":{"objective":"Synthetic observed run","acceptance":[]}}`)
	binding := ports.TaskBinding{ID: taskID, Kind: ports.StandaloneTask,
		Repository: contract.WorkspaceRepository(local.App.WorkspaceDir, "alice", taskID)}
	if _, err := local.Local.CreateTask(ctx, ports.TaskCreation{Task: ports.TaskRecord{
		Summary: ports.TaskSummary{Task: binding}, Spec: ports.FrozenSpec{Document: spec, Base: base, Digest: contract.SHA256(spec)},
	}}); err != nil {
		t.Fatal(err)
	}
	// Populate a retained run without starting a worker or creating a worktree.
	db, err := sql.Open("sqlite", database)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	write := func(query string, args ...any) int64 {
		t.Helper()
		result, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			t.Fatal(err)
		}
		id, err := result.LastInsertId()
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	write(`INSERT INTO runs(id,task_id,kind,phase,outcome,error_code,created_at,settled_at)
		VALUES(?,?,'initial','settled','blocked','CHECKS_FAILED',100,200)`, runID, taskID)
	write(`UPDATE tasks SET status='blocked',active_run_id=?,reason='CHECKS_FAILED' WHERE id=?`, runID, taskID)
	event := func(kind, detail string, at float64) int64 {
		return write(`INSERT INTO events(task_id,run_id,kind,detail_json,created_at) VALUES(?,?,?,?,?)`,
			taskID, runID, kind, detail, at)
	}
	event("worker_dispatch_open", `{"attempt":1}`, 110)
	event("worker_usage", `{"attempt":1,"mode":"delta","input_tokens":0}`, 120)
	dispatch := event("verification_dispatch_open", `{"source":"checks","attempt":1,"check_binding":{"source_instance":"local"}}`, 130)
	event(ports.CheckExecutionStartedEvent, fmt.Sprintf(`{"dispatch_id":%d,"check_id":"check-00000000000000000000000000000001","manifest_sha256":%q}`,
		dispatch, contract.SHA256([]byte("synthetic manifest"))), 131)
	check := write(`INSERT INTO checks(task_id,run_id,criterion_id,state,receipt_id,output_excerpt,attempt,diagnostic_json,created_at)
		VALUES(?,?,'fixture-check','failed','fixture-receipt','synthetic-private-command-output',1,
		'{"command_index":1,"returncode":7,"code":"CHECK_FAILED"}',132)`, taskID, runID)
	event("checks_finished", fmt.Sprintf(`{"dispatch_id":%d,"passed":false,"attempt":1,"failure":"CHECKS_FAILED","check_row_ids":[%d]}`,
		dispatch, check), 132)
	for i := range 21 {
		event("fixture_progress", `{}`, float64(150+i))
	}
	event("fixture_retained_event", `{"secret":"synthetic-private-event-body"}`, 200)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}
