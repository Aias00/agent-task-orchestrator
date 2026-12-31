package cli

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/github"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	rest "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/mcpbridge"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMergePreviewCLI(t *testing.T) {
	f := newTaskHistoryFixture(t)
	id, _ := f.add(76, f.repo, f.base, false)
	left := fixturePreviewCommit(f, "left", "left")
	right := fixturePreviewCommit(f, "right", "right")
	query := []string{"merge-preview", string(id), "--mode", "pair", "--left", left, "--right", right}
	read := func(args ...string) map[string]any {
		t.Helper()
		data := f.run("", args...)
		if bytes.Contains(data, []byte(f.repo.Root)) {
			t.Fatal("exposed repository path")
		}
		var reply struct {
			Report map[string]any `json:"merge_preview"`
		}
		historyMust(t, json.Unmarshal(data, &reply))
		if reply.Report == nil {
			t.Fatalf("missing report: %s", data)
		}
		return reply.Report
	}
	first := read(query...)
	if first["repository"] == nil || first["repository"] == string(f.repo.Key) {
		t.Fatal("unsafe repository binding")
	}
	if first["status"] != string(gitops.PreviewClean) || first["stale"] != false || first["complete"] != true {
		t.Fatalf("pair: %+v", first)
	}
	again := read(append(query, "--cached")...)
	if again["cached"] != true || again["stale"] != false || again["preview_fingerprint"] != first["preview_fingerprint"] {
		t.Fatalf("cache: %+v", again)
	}
	// Both transports must resolve the same authorized repository and use
	// only the immutable OIDs. They may never accept a caller-selected path.
	cfg := configFile{
		listenerPolicy: listenerPolicy{AllowedHosts: []string{"example.com"}},
		Repositories:   map[string]string{"demo": f.repo.Root},
		Principals: map[string]configPrincipal{"reader": {TokenEnv: "ATO_SERVER_TOKEN_PREVIEW_READER", Scopes: []string{"read"}, Repositories: []string{"demo"}},
			"other": {TokenEnv: "ATO_SERVER_TOKEN_PREVIEW_OTHER", Scopes: []string{"read"}, Repositories: []string{"demo"}}},
		StdioPrincipal: "reader",
	}
	t.Setenv("ATO_SERVER_TOKEN_PREVIEW_READER", "local-test-opaque-reader-long-value-5127")
	t.Setenv("ATO_SERVER_TOKEN_PREVIEW_OTHER", "local-fixture-preview-authority-88274")
	path := filepath.Join(f.root, "server.json")
	writeReloadConfig(t, path, cfg)
	policy, e := LoadServerConfig(t.Context(), path)
	historyMust(t, e)
	f.services.ConfigureTaskReads(policy)
	f.services.Gateway.Backend.Authorizer = f.services.Queries.Auth
	svc := &rest.Service{Gateway: f.services.Gateway, Config: policy, Ops: catalog.LocalOperations}
	h := svc.NewHandler()
	stdio, e := LoadStdioServerConfig(t.Context(), path)
	historyMust(t, e)
	server, e := mcpbridge.NewStdioServer(auth.WithConfig(t.Context(), stdio), f.services.Gateway, stdio.Principals[stdio.StdioPrincipal], false)
	historyMust(t, e)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	session, e := server.Connect(t.Context(), serverTransport, nil)
	historyMust(t, e)
	defer session.Close()
	client, e := mcp.NewClient(&mcp.Implementation{Name: "fixture"}, nil).Connect(t.Context(), clientTransport, nil)
	historyMust(t, e)
	defer client.Close()
	request := httptest.NewRequest("GET", "/api/v1/tasks/"+string(id)+"/evidence?section=merge_preview&preview_mode=pair&left="+left+"&right="+right, nil)
	request.Header.Set("Authorization", "Bearer "+policy.Principals["reader"].Token)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, request)
	if w.Code != 200 || !bytes.Contains(w.Body.Bytes(), []byte("preview_fingerprint")) || bytes.Contains(w.Body.Bytes(), []byte(f.repo.Root)) {
		t.Fatalf("REST %d %s", w.Code, w.Body)
	}
	reply, e := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "ato_evidence", Arguments: map[string]any{"task_id": string(id), "section": "merge_preview", "preview_mode": "pair", "left": left, "right": right}})
	historyMust(t, e)
	raw, e := json.Marshal(reply)
	historyMust(t, e)
	if reply.IsError || !bytes.Contains(raw, []byte("preview_fingerprint")) || bytes.Contains(raw, []byte(f.repo.Root)) {
		t.Fatalf("MCP preview %s", raw)
	}
	cache := github.PreviewCache{Root: host.LayoutFromEnv().StateRoot}
	report, ok := cache.Load(id, gitops.PreviewPair)
	if !ok {
		t.Fatal("no independent cache")
	}
	checkStale := func(args ...string) {
		t.Helper()
		r := read(append(args, "--cached")...)
		if r["stale"] != true || r["status"] != string(gitops.PreviewUnavailable) || r["steps"] != nil || r["candidates"] != nil {
			t.Fatalf("unsafe stale evidence %+v", r)
		}
	}
	checkStale("merge-preview", string(id), "--mode", "pair", "--left", right, "--right", left)
	checkStale(append(query, "--base-oid", left)...)
	attributes := filepath.Join(string(f.repo.Key), "info", "attributes")
	historyMust(t, os.WriteFile(attributes, []byte("* merge=union\n"), 0600))
	checkStale(query...)
	if got := read(query...); got["status"] != string(gitops.PreviewClean) {
		t.Fatalf("refresh attributes: %v", got)
	}
	historyMust(t, os.WriteFile(attributes, []byte("* -merge\n"), 0600))
	checkStale(query...)
	historyMust(t, os.Remove(attributes))
	report.Algorithm = "old"
	report.Fingerprint = report.MergePreviewInput.Fingerprint()
	historyMust(t, cache.Save(id, report))
	checkStale(query...)
	if got := read(query...); got["stale"] != false {
		t.Fatal(got)
	}
	historyMust(t, os.Remove(filepath.Join(string(f.repo.Key), "objects", left[:2], left[2:])))
	checkStale(query...)
	if got := read(query...); got["status"] != string(gitops.PreviewUnavailable) {
		t.Fatal(got)
	}
	f.run(ports.ErrUsage, "merge-preview", string(id), "--mode", "pair", "--left", "HEAD", "--right", right)
	f.run(ports.ErrUsage, "merge-preview", string(id), "--mode", "ordered_dependencies", "--left", strings.Repeat("0", 40))
}

func fixturePreviewCommit(f *taskHistoryFixture, path, text string) string {
	f.t.Helper()
	f.git(f.repo.Root, "checkout", "--detach", string(f.base))
	historyMust(f.t, os.WriteFile(filepath.Join(f.repo.Root, path), []byte(text), 0600))
	f.git(f.repo.Root, "add", path)
	f.git(f.repo.Root, "commit", "-m", text)
	return f.git(f.repo.Root, "rev-parse", "HEAD")
}

func TestOrderedMergePreviewCLI(t *testing.T) {
	f := newTaskHistoryFixture(t)
	p := f.addParent()
	for i := range p.Children {
		ch := &p.Children[i]
		path := ch.Task.ChildName
		if i < 2 {
			path = "shared"
		}
		commit := fixturePreviewCommit(f, path, ch.Task.ChildName)
		run := ports.RunID(fmt.Sprintf("run-%032d", i+1))
		ch.State, ch.RunID = "passed", &run
		ch.Artifact = &ports.DependencyProduct{ChildName: ch.Task.ChildName, TaskID: ch.Task.ID, RunID: run,
			Generation: ch.Generation, ProductID: ports.ProductID(fmt.Sprintf("product-%064d", i+1)), Commit: ports.GitOID(commit),
			Tree: ports.GitOID(f.git(f.repo.Root, "rev-parse", commit+"^{tree}"))}
	}
	authority := &overviewAuthority{snapshot: p}
	trust := host.LocalTrust{Rows: f.services.Local, Parents: authority}
	f.services.Queries.Auth = trust
	f.services.Queries.Parent.Service.Authority = authority
	f.services.Queries.Parent.Service.Auth = trust
	f.services.Gateway.Backend.Authorizer = trust
	query := []string{"merge-preview", string(p.Task.ID), "--mode", "ordered_dependencies"}
	read := func(args ...string) string { t.Helper(); return string(f.run("", args...)) }
	report := read(query...)
	for _, want := range []string{`"status":"conflict"`, `"status":"not_previewed"`, `"conflict_files":["shared"]`, `"stale":false`} {
		if !strings.Contains(report, want) {
			t.Fatalf("missing %s in %s", want, report)
		}
	}
	checkCache := func(stale bool) {
		t.Helper()
		report := read(append(query, "--cached")...)
		if !strings.Contains(report, fmt.Sprintf(`"stale":%t`, stale)) || strings.Contains(report, `"conflict_files":["shared"]`) == stale {
			t.Fatalf("cache should have stale=%t: %s", stale, report)
		}
	}
	checkCache(false)
	authority.snapshot.Children[1].Artifact.ProductID = ports.ProductID("product-" + strings.Repeat("7", 64))
	checkCache(true)
	if got := read("merge-preview", string(p.Task.ID), "--mode", "scope"); !strings.Contains(got, `"scope_unknown"`) {
		t.Fatal(got)
	}
	if authority.snapshot.Final.Manifest != nil {
		t.Fatal("preview persisted a prospective manifest")
	}
}

func TestPreviewIssueSelectors(t *testing.T) {
	q := &stallQueries{}
	links := &stallIssueReads{}
	gw := gateway.Gateway{Backend: gateway.Backend{Queries: q, Ingress: q, Authorizer: stallAuth{}, Projector: presentation.New(), ProjectQueries: links, Workbench: links}}
	args := map[string]any{"issue_id": "issue-00000000000000000000000000000001", "root_task_id": "task-00000000000000000000000000000001", "operation": "evidence", "section": "merge_preview"}
	check := func(ok bool) {
		t.Helper()
		before := len(q.requests)
		r := gw.Call(t.Context(), auth.LocalCaller(), catalog.IssueTaskRead, args)
		if r.OK != ok || !ok && len(q.requests) != before || q.recorded != 0 {
			t.Fatalf("selector %v -> %v, reads %d, ingress %d", args, r.Error, len(q.requests)-before, q.recorded)
		}
	}
	check(true)
	if q.requests[0].Preview == nil || q.requests[0].Preview.Cached || q.requests[0].Preview.Mode != "" {
		t.Fatalf("unexpected defaults %+v", q.requests)
	}
	for _, key := range []string{"base_oid", "preview_cache", "preview_mode", "left", "right"} {
		args[key] = ""
		check(false)
		gw.Backend.Ingress = nil // ordinary sections use the normal request log
		args["section"] = "execution"
		args[key] = "pair"
		check(false)
		gw.Backend.Ingress = q
		args["section"] = "merge_preview"
		delete(args, key)
	}
}

func TestProjectMergePreviewReadOnlyStartup(t *testing.T) {
	f := newTaskHistoryFixture(t)
	id, _ := f.add(74, f.repo, f.base, false)
	left := fixturePreviewCommit(f, "left", "left")
	right := fixturePreviewCommit(f, "right", "right")
	layout := host.LayoutFromEnv()
	historyMust(t, sqlite.MigrateProjects(t.Context(), layout.TasksDB, host.LocalProjectControl()))
	db, err := sql.Open("sqlite", sqlite.ParentPath(layout.TasksDB))
	historyMust(t, err)
	defer db.Close()
	requests, err := sql.Open("sqlite", layout.RequestsDB)
	historyMust(t, err)
	defer requests.Close()
	count := func(db *sql.DB, query string) int {
		t.Helper()
		var n int
		historyMust(t, db.QueryRowContext(t.Context(), query).Scan(&n))
		return n
	}
	run := func(want bool, args ...string) {
		t.Helper()
		var out bytes.Buffer
		code, handled := RunReadOnly(t.Context(), Options{Out: &out, Err: &out}, args)
		if !handled || (code == 0) != want || want && !bytes.Contains(out.Bytes(), []byte("preview_fingerprint")) ||
			!want && !bytes.Contains(out.Bytes(), []byte("NOT_FOUND")) {
			t.Fatalf("read-only dispatch %v: %v %d %s", args, handled, code, out.String())
		}
	}
	issue := fmt.Sprintf(`{"issue_id":"issue-00000000000000000000000000000001","root_task_id":"%s","operation":"evidence","section":"merge_preview","preview_mode":"pair","left":"%s","right":"%s"}`, id, left, right)
	for _, missing := range []bool{false, true} {
		if missing {
			_, err = db.ExecContext(t.Context(), "DROP TABLE lifecycle_parent")
			historyMust(t, err)
		}
		before := count(requests, "SELECT count(*) FROM lifecycle_ingress")
		rows := count(f.db, "SELECT count(*) FROM tasks")
		parentRows := 0
		if !missing {
			parentRows = count(db, "SELECT count(*) FROM lifecycle_parent")
		}
		run(true, "project", "evidence", string(id), "--section", "merge_preview", "--preview-mode", "pair", "--left", left, "--right", right)
		run(false, "project", "call", "issue-task-read", issue)
		if count(requests, "SELECT count(*) FROM lifecycle_ingress") != before || count(f.db, "SELECT count(*) FROM tasks") != rows ||
			!missing && count(db, "SELECT count(*) FROM lifecycle_parent") != parentRows ||
			missing && count(db, "SELECT count(*) FROM sqlite_master WHERE name='lifecycle_parent'") != 0 {
			t.Fatal("preview changed task, request, or parent ledger")
		}
	}
}
