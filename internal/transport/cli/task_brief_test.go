package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	rest "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
)

func TestBriefBoundedAndAuthorized(t *testing.T) {
	f := newTaskHistoryFixture(t)
	question, _ := f.add(1, f.repo, f.base, false)
	otherRepo, otherBase := f.newRepo("restricted")
	secret, _ := f.add(2, otherRepo, otherBase, false)
	origin, _ := f.add(3, f.repo, f.base, false)
	quiet, _ := f.add(4, f.repo, f.base, false)
	workflow := f.addParent()
	f.goalSpec(question, "构建可验证的执行报告 "+strings.Repeat("证据", 100)+"\nRun /private/worktree/check.sh --secret")
	f.goalSpec(origin, "保留用户原始目标")
	f.goalSpec(quiet, strings.Repeat("可读目标", 150)+"\nRun /private/worktree/check.sh --secret")
	f.goalSpec(secret, "Restricted objective")
	f.run("", "goal", "link", string(question), "--after", string(origin))
	f.run("", "goal", "link", string(quiet), "--with", string(secret))
	f.run("", "archive", string(origin), "--reason", "Retain original goal")
	f.exec("UPDATE tasks SET status='waiting_input' WHERE id=?", question)
	f.exec("INSERT INTO events(task_id,kind,detail_json,created_at) VALUES(?,'question_opened','{}',1)", question)
	f.exec("UPDATE tasks SET status='blocked',reason='CHECKS_FAILED' WHERE id=?", secret)
	run := f.settle(quiet, "running", "blocked", nil)
	f.exec("UPDATE runs SET phase='running',settled_at=NULL WHERE id=?", run)
	sampled := float64(time.Now().Unix())
	f.exec(`INSERT INTO watchdog_state(task_id,revision,run_id,sampled_at,evidence_complete)
		SELECT id,revision,active_run_id,?,1 FROM tasks WHERE id=?`, sampled, quiet)
	f.exec(`INSERT INTO watchdog_alerts(id,task_id,run_id,code,state,evidence_json,first_seen,last_seen)
		VALUES('fixture',?,?,'EXECUTION_STALLED','active','{}',?,?)`, quiet, run, sampled, sampled)

	// Grow the ledger without launching a worker or creating extra worktrees.
	f.exec(`WITH RECURSIVE n(i) AS (VALUES(20) UNION ALL SELECT i+1 FROM n WHERE i<575)
		INSERT INTO tasks(id,repo_root,repo_key,base_commit,branch,spec_json,spec_sha256,status,created_at,updated_at)
		SELECT printf('task-%032x',i),repo_root,repo_key,base_commit,branch,spec_json,spec_sha256,'running',1,1
		FROM n,tasks WHERE id=?`, question)
	read := func(args ...string) (ports.TaskBrief, string) {
		t.Helper()
		var out, stderr bytes.Buffer
		code, handled := RunReadOnly(t.Context(), Options{Out: &out, Err: &stderr}, append([]string{"brief"}, args...))
		if !handled || code != 0 || !utf8.Valid(out.Bytes()) || !json.Valid(out.Bytes()) {
			t.Fatalf("brief %v failed with %d: %s %s", args, code, &out, &stderr)
		}
		reply := historyDecode[envelope.Result](t, out.Bytes())
		return historyDecode[ports.TaskBrief](t, reply.Data), out.String()
	}
	global, wire := read()
	if !slices.ContainsFunc(global.Tasks, func(row ports.TaskBriefRow) bool { return row.Task == quiet && row.GoalTask == secret }) {
		t.Fatalf("global brief lost an authorized cross-repository origin: %s", wire)
	}
	if len(wire) > ports.TaskBriefBytes || !global.Partial || global.Omitted == 0 || global.Unknown == 0 ||
		len(global.Tasks) < 3 || global.Tasks[0].Task != question || global.Tasks[0].Action != "input" ||
		global.Tasks[0].GoalTask != origin || global.Tasks[0].Goal != "保留用户原始目标" || global.Tasks[0].Event == "" ||
		strings.Contains(wire, "/private/") || !strings.Contains(wire, string(secret)) {
		t.Fatalf("brief lost priority, objective, bounds, or evidence: %s", wire)
	}
	t.Chdir(f.repo.Root)
	repo, wire := read("--repo", ".")
	if repo.Scope != "repository" || strings.Contains(wire, string(secret)) || strings.Contains(wire, "Restricted objective") {
		t.Fatalf("repository brief escaped its scope: %s", wire)
	}
	expanded, expandedWire := read("--repo", ".", "--expand")
	if len(expanded.Tasks) <= len(repo.Tasks) || expanded.Omitted != expanded.Considered-len(expanded.Tasks) || strings.Contains(expandedWire, "/private/") {
		t.Fatalf("expansion lost its omission count: %+v", expanded)
	}
	if !slices.ContainsFunc(expanded.Tasks, func(row ports.TaskBriefRow) bool {
		return row.Task == quiet && row.Activity == "quiet" && row.Action == "inspect"
	}) ||
		!slices.ContainsFunc(expanded.Tasks, func(row ports.TaskBriefRow) bool { return row.Task == workflow.Task.ID && len(row.Progress) > 0 }) {
		t.Fatalf("missing observed quiet task or grouped workflow: %+v", expanded.Tasks)
	}
	for _, member := range append(workflow.Children, workflow.Final) {
		if slices.ContainsFunc(expanded.Tasks, func(row ports.TaskBriefRow) bool { return row.Task == member.Task.ID }) {
			t.Fatalf("workflow member counted twice: %s", member.Task.ID)
		}
	}
	cfgPath := filepath.Join(f.root, "brief-server.json")
	t.Setenv("ATO_SERVER_TOKEN_BRIEF_FIXTURE", "brief-fixture-example-token-000000001")
	config := map[string]any{
		"allowed_hosts": []string{"example.test"}, "allowed_origins": []string{"https://example.test"},
		"execution_board_enabled": true, "stdio_principal": "reader",
		"repositories": map[string]string{"demo": f.repo.Root, "restricted": otherRepo.Root},
		"principals":   map[string]any{"reader": map[string]any{"token_env": "ATO_SERVER_TOKEN_BRIEF_FIXTURE", "scopes": []string{"read"}, "personal": true, "repositories": []string{"demo"}}},
	}
	raw, err := json.Marshal(config)
	historyMust(t, err)
	historyMust(t, os.WriteFile(cfgPath, raw, 0600))
	f.goalSpec(origin, "brief-fixture-example-token-000000001")
	network, wire := read("--config", cfgPath)
	if network.Considered != repo.Considered || network.Unknown != repo.Unknown || strings.Contains(wire, string(secret)) || strings.Contains(wire, "brief-fixture-example-token-000000001") {
		t.Fatalf("configured global scope included restricted facts: %s", wire)
	}
	f.run(ports.ErrNotFound, "brief", "--config", cfgPath, "--repo", "restricted")
	cfg, err := LoadServerConfig(t.Context(), cfgPath)
	historyMust(t, err)
	historyMust(t, f.services.ConfigureLocal(cfg))
	handler := (&rest.Service{Config: cfg, Gateway: f.services.Gateway, Ops: catalog.ServerOperations(ports.LocalAuthority, false)}).NewHandler()
	request := httptest.NewRequest(http.MethodGet, "https://example.test/api/v1/brief?repo=demo&expand=true&limit=2", nil)
	request.Header.Set("Authorization", "Bearer brief-fixture-example-token-000000001")
	reply := httptest.NewRecorder()
	handler.ServeHTTP(reply, request)
	if reply.Code != http.StatusOK || strings.Contains(reply.Body.String(), string(secret)) {
		t.Fatalf("authorized REST brief: %d %s", reply.Code, reply.Body.String())
	}
	form := url.Values{"action": {"login"}, "credential": {cfg.Principals["reader"].Token}}
	login := httptest.NewRequest(http.MethodPost, "https://example.test/workbench/board/", strings.NewReader(form.Encode()))
	login.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	login.Header.Set("Origin", "https://example.test")
	reply = httptest.NewRecorder()
	handler.ServeHTTP(reply, login)
	cookies := reply.Result().Cookies()
	if reply.Code != http.StatusSeeOther || len(cookies) != 1 {
		t.Fatalf("workbench sign-in: %d %s", reply.Code, reply.Body.String())
	}
	board := httptest.NewRequest(http.MethodGet, "https://example.test/workbench/api/v1/brief?repo=demo&limit=2", nil)
	board.AddCookie(cookies[0])
	reply = httptest.NewRecorder()
	handler.ServeHTTP(reply, board)
	if reply.Code != http.StatusOK || strings.Contains(reply.Body.String(), string(secret)) {
		t.Fatalf("authorized workbench brief: %d %s", reply.Code, reply.Body.String())
	}
}

func TestStatusSinceReplayAndEvidence(t *testing.T) {
	f := newTaskHistoryFixture(t)
	id, _ := f.add(1, f.repo, f.base, false)
	other, _ := f.add(2, f.repo, f.base, false)
	first := f.settle(id, "blocked", "blocked", "CHECKS_FAILED")
	second := ports.RunID("run-00000000000000000000000000000009")
	f.exec("INSERT INTO runs(id,task_id,kind,phase,outcome,created_at,settled_at) VALUES(?,?,'resume','settled','completed',3,4)", second, id)
	f.exec("UPDATE tasks SET status='completed',reason=NULL,active_run_id=?,revision=revision+1 WHERE id=?", second, id)
	add := func(taskID ports.TaskID, run ports.RunID, kind string, detail string, at float64) int64 {
		t.Helper()
		var sequence int64
		historyMust(t, f.db.QueryRowContext(t.Context(), `INSERT INTO events(task_id,run_id,kind,detail_json,created_at)
			VALUES(?,?,?,?,?) RETURNING id`, taskID, run, kind, detail, at).Scan(&sequence))
		return sequence
	}
	started := add(id, first, "worker_started", `{"state":"running","prompt":"sensitive prompt"}`, 100)
	foreign := add(other, second, "checks_finished", `{"passed":true}`, 100)
	check := add(id, first, "checks_finished", `{"passed":false,"attempt":1,"argv":["private executable"],"output":"/private/fixture"}`, 100)
	add(id, second, "worker_started", `{}`, 100)
	add(id, second, "native_input_grant", `{}`, 100)
	last := add(id, second, "checks_finished", `{"passed":true,"attempt":2}`, 100)
	eventID := func(taskID ports.TaskID, sequence int64) string {
		return fmt.Sprintf("sqlite:%s:%d", taskID, sequence)
	}
	read := func(taskID ports.TaskID, cursor string, limit int) ports.TaskChanges {
		t.Helper()
		var out, stderr bytes.Buffer
		args := []string{"status", string(taskID), "--since", cursor, "--limit", strconv.Itoa(limit)}
		code, handled := RunReadOnly(t.Context(), Options{Out: &out, Err: &stderr}, args)
		if !handled || code != 0 {
			t.Fatalf("%v failed %d: %s %s", args, code, &out, &stderr)
		}
		reply := historyDecode[envelope.Result](t, out.Bytes())
		return historyDecode[ports.TaskChanges](t, reply.Data)
	}
	page := read(id, "0", 2)
	if !page.HasMore || len(page.Events) != 2 || page.NextCursor == "0" {
		t.Fatalf("expected initial page with a continuation: %+v", page)
	}
	late := add(id, first, "worker_finished", `{"outcome":"blocked"}`, 5)
	all := read(id, "0", 100)
	var replay []ports.LifecycleEntry
	for {
		replay = append(replay, page.Events...)
		if !page.HasMore {
			break
		}
		follow := read(id, page.NextCursor, 2)
		if retried := read(id, page.NextCursor, 2); !reflect.DeepEqual(follow, retried) {
			t.Fatalf("same cursor changed its page: %+v %+v", follow, retried)
		}
		page = follow
	}
	if !reflect.DeepEqual(replay, all.Events) || all.HasMore || all.NextCursor != eventID(id, late) {
		t.Fatalf("paged replay differs after late evidence: %+v vs %+v", replay, all)
	}
	prior := int64(0)
	for _, e := range replay {
		if e.Cursor <= prior || e.TaskID != id || e.Cursor == foreign || e.Kind == "native_input_grant" {
			t.Fatalf("unsafe event order or scope: %+v", e)
		}
		prior = e.Cursor
	}
	empty := read(id, all.NextCursor, 3)
	if len(empty.Events) != 0 || empty.NextCursor != all.NextCursor || empty.HasMore || empty.Gap != nil {
		t.Fatalf("empty page advanced cursor: %+v", empty)
	}
	for _, c := range []struct{ cursor, gap string }{
		{eventID(other, foreign), "cursor_scope_mismatch"},
		{strconv.FormatInt(foreign, 10), "cursor_unavailable"},
		{eventID(id, late+1000), "cursor_ahead"},
	} {
		if out := read(id, c.cursor, 5); out.Gap == nil || out.Gap.Reason != c.gap || !out.ResyncRequired || out.NextCursor != "" || len(out.Events) != 0 || out.Next == "" {
			t.Fatalf("invalid cursor %s did not request resync: %+v", c.cursor, out)
		}
	}
	f.exec("DELETE FROM events WHERE id=?", started)
	if stale := read(id, eventID(id, started), 4); stale.Gap == nil || stale.Gap.Reason != "cursor_unavailable" {
		t.Fatalf("deleted cursor looked current: %+v", stale)
	}
	wire := f.run("", "evidence", eventID(id, check))
	evidence := historyDecode[ports.LifecycleEntry](t, wire)
	if evidence.Cursor != check || evidence.RunID == nil || *evidence.RunID != first || evidence.Kind != "checks_finished" || evidence.Facts["passed"] != false ||
		bytes.Contains(wire, []byte("private")) {
		t.Fatalf("exact event returned wrong or private details: %s", wire)
	}
	f.run("", "evidence", strconv.FormatInt(last, 10), "--task-id", string(id))
	f.run(ports.ErrUsage, "evidence", strconv.FormatInt(last, 10))
	f.run(ports.ErrNotFound, "evidence", eventID(id, check), "--task-id", string(other))
	f.run(ports.ErrNotFound, "evidence", strconv.FormatInt(foreign, 10), "--task-id", string(id))
	workflow := f.addParent()
	dag := read(workflow.Task.ID, "0", 100)
	if len(dag.Events) == 0 || !strings.HasPrefix(dag.NextCursor, "dag:"+string(workflow.Task.ID)+":") {
		t.Fatalf("DAG stream unavailable: %+v", dag)
	}
	member := dag.Events[len(dag.Events)-1]
	exact := historyDecode[ports.LifecycleEntry](t, f.run("", "evidence", member.EventID))
	if exact.EventID != member.EventID || exact.TaskID != member.TaskID || exact.Kind != member.Kind {
		t.Fatalf("DAG lookup did not preserve task and event identity: %+v", exact)
	}
	if legacy := f.run("", "status", string(id)); !bytes.Contains(legacy, []byte(`"status":"completed"`)) || bytes.Contains(legacy, []byte("resync_required")) {
		t.Fatalf("legacy status changed: %s", legacy)
	}

	// Exercise the network binding and verify that another repository cannot
	// be reached through either a task selector or a qualified event ID.
	hiddenRepo, hiddenBase := f.newRepo("hidden")
	hidden, _ := f.add(3, hiddenRepo, hiddenBase, false)
	hiddenEvent := add(hidden, second, "worker_finished", `{"outcome":"failed"}`, 1)
	decision := add(id, second, "question_answered", `{"answer":"private answer"}`, 1)
	p := auth.Principal{Name: "reader", Authority: ports.LocalAuthority, Token: "synthetic-read-token", Scopes: map[ports.Scope]bool{ports.ScopeRead: true}, Repos: map[ports.RepoAlias]bool{"demo": true}}
	cfg := auth.Config{AllowedHosts: map[string]bool{"example.test": true}, Repositories: map[ports.RepoAlias]ports.Repository{"demo": f.repo, "hidden": hiddenRepo},
		Principals: map[ports.PrincipalID]auth.Principal{p.Name: p}}
	historyMust(t, f.services.ConfigureLocal(cfg))
	handler := (&rest.Service{Config: cfg, Gateway: f.services.Gateway, Ops: catalog.ServerOperations(ports.LocalAuthority, false)}).NewHandler()
	for path, want := range map[string]int{
		"/tasks/" + string(id) + "/changes?since=0&limit=2":                http.StatusOK,
		"/tasks/" + string(id) + "/events/" + eventID(id, check):           http.StatusOK,
		"/tasks/" + string(hidden) + "/changes?since=0":                    http.StatusNotFound,
		"/tasks/" + string(id) + "/events/" + eventID(hidden, hiddenEvent): http.StatusNotFound,
		"/tasks/" + string(id) + "/events/" + eventID(id, decision):        http.StatusNotFound,
	} {
		req := httptest.NewRequest(http.MethodGet, "https://example.test/api/v1"+path, nil)
		req.Header.Set("Authorization", "Bearer "+p.Token)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != want || want == http.StatusNotFound && strings.Contains(rec.Body.String(), string(hidden)) {
			t.Fatalf("%s returned %d, want %d: %s", path, rec.Code, want, rec.Body.String())
		}
	}
}
