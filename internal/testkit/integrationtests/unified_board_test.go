package integrationtests

import (
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	rest "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
)

// Exercise the same question through the local ledger, TLS controller,
// CLI registry, HTTP/MCP gateway and a read-only workbench session.
func TestUnifiedBoard(t *testing.T) {
	f := newLocal(t)
	f.queries.Layout.TasksDB = f.path
	f.seed(t, taskOne, runTwo, f.repo)
	fixtureSQL(t, f, "UPDATE runs SET phase='settled' WHERE id=?", runTwo)
	fixtureSQL(t, f, "UPDATE tasks SET status='blocked',reason='REVIEW_CHANGES_REQUESTED',active_run_id=? WHERE id=?", runTwo, taskOne)
	q, err := f.store.OpenQuestion(f.ctx, ports.Question{TaskID: taskOne, RunID: pointer(runTwo),
		Kind: ports.ReviewBudgetQuestion, Reason: "REVIEW_CHANGES_REQUESTED", Text: "Grant another review round?"}, nil)
	must(t, err)
	unifiedNoticeBoard(t, f, nil)
	p := f.cfg.Principals["fixture"]
	p.Name, p.Token = "reader", flowToken
	delete(f.cfg.Principals, "fixture")
	const origin = "http://127.0.0.1:8787"
	f.cfg.AllowedHosts["127.0.0.1:8787"] = true
	f.cfg.AllowedOrigins = map[string]bool{origin: true}

	node := ports.NodeBinding{Cluster: "team", Node: "east", Instance: "fixture-instance"}
	authority := unifiedAuthority{row: ports.ClusterTask{
		Task:      ports.TaskBinding{ID: taskTwo, Kind: ports.StandaloneTask, Repository: ports.Repository{Alias: "demo"}},
		Placement: ports.Placement{Node: node, Repo: "demo", LocalTaskID: taskOne},
		Status:    "running", Snapshot: &ports.StatusView{Document: json.RawMessage(`{"status":"running"}`)},
	}}
	scopes := map[ports.Scope]bool{ports.ScopeRead: true}
	grants := cluster.Grants{Authority: authority, Principals: map[ports.PrincipalID]cluster.PrincipalGrant{
		p.Name: {Scopes: scopes, Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{"east": {"demo": true}}},
	}}
	service := cluster.Service{Authority: authority, Index: authority, Auth: grants, NodesRPC: unifiedNode{}, RPCTimeout: time.Second}
	remote := httptest.NewUnstartedServer(nil)
	t.Cleanup(remote.Close)
	token := "synthetic-reader-" + strings.Repeat("0", 32)
	cfg := auth.Config{ExecutionBoardEnabled: true, AllowedHosts: map[string]bool{remote.Listener.Addr().String(): true},
		Principals: map[ports.PrincipalID]auth.Principal{p.Name: {Name: p.Name, Authority: ports.ClusterAuthority, Scopes: scopes, Token: token}}}
	remote.Config.Handler = (&rest.Service{Config: cfg, Cluster: true, Gateway: host.NewClusterGateway(service, ports.InsightPricing{}, nil),
		Ops: catalog.ServerOperations(ports.ClusterAuthority, false)}).NewHandler()
	remote.StartTLS()
	p.TaskSources = &auth.TaskSources{Local: "desk", Clusters: []auth.TaskCluster{
		{ID: "team", Origin: remote.URL, Client: remote.Client(), Token: token},
	}}
	f.cfg.Principals[p.Name] = p
	h := (&rest.Service{Config: f.cfg, Gateway: f.gw, Ops: catalog.LocalOperations, MCPPath: "/mcp"}).NewHandler()
	ca := filepath.Join(f.root, "board.pem")
	must(t, os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: remote.Certificate().Raw}), 0600))
	file := filepath.Join(f.root, "board.json")
	t.Setenv("ATO_SERVER_TOKEN_BOARD", token)
	must(t, os.WriteFile(file, []byte(jsonText(t, map[string]any{"local": "desk", "clusters": []any{map[string]any{
		"id": "team", "origin": remote.URL, "ca_file": ca, "token_env": "ATO_SERVER_TOKEN_BOARD",
	}}})), 0600))
	t.Setenv("ATO_SOURCES_FILE", file)
	t.Setenv("ATO_HOME", f.root)
	opts := cli.Options{Gateway: f.gw, Host: &host.Services{App: f.app, Queries: f.queries}}
	status := cliReply(t, f.ctx, opts, "status", "desk:"+string(taskOne))
	requireReply(t, status, "")
	if !strings.Contains(string(status.Data), string(q.ID)) || !strings.Contains(string(status.Data), "awaiting_review_budget") {
		t.Fatalf("CLI lost current decision: %s", status.Data)
	}
	list := cliReply(t, f.ctx, opts, "list")
	requireReply(t, list, "")
	if !strings.Contains(string(list.Data), "team:"+string(taskTwo)) {
		t.Fatalf("CLI missing controller placement: %s", list.Data)
	}
	login := httptest.NewRequest(http.MethodPost, origin+"/workbench/board/", strings.NewReader(url.Values{
		"credential": {p.Token}, "action": {"login"},
	}.Encode()))
	login.Header.Set("Origin", origin)
	login.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, login)
	if w.Code != http.StatusSeeOther || len(w.Result().Cookies()) != 1 {
		t.Fatalf("login: %d", w.Code)
	}
	cookie := w.Result().Cookies()[0]
	read := func(browser bool, path string) envelope.Result {
		t.Helper()
		prefix := "/api/v1/"
		if browser {
			prefix = "/workbench/api/v1/"
		}
		req := httptest.NewRequest(http.MethodGet, origin+prefix+path, nil)
		if browser {
			req.AddCookie(cookie)
		} else {
			req.Header.Set("Authorization", "Bearer "+p.Token)
		}
		out := httptest.NewRecorder()
		h.ServeHTTP(out, req)
		if out.Code != 200 {
			t.Fatalf("%s: %d %s", path, out.Code, out.Body)
		}
		return decode[envelope.Result](t, out.Body.Bytes())
	}
	rpc, _ := callMCP(t, f.ctx, h, p.Token, "", "ato_execution_board", map[string]any{"source": "all"})
	const joined = "execution-board?source=all"
	for name, reply := range map[string]envelope.Result{"MCP": rpc, "REST": read(false, joined), "workbench": read(true, joined)} {
		requireReply(t, reply, "")
		var page struct {
			Groups []struct {
				Ref  string              `json:"root_task_ref"`
				Root ports.ExecutionCard `json:"root"`
			} `json:"groups"`
		}
		must(t, json.Unmarshal(reply.Data, &page))
		rows := map[string]ports.ExecutionCard{}
		for _, g := range page.Groups {
			rows[g.Ref] = g.Root
		}
		local, remoteRow := rows["desk:"+string(taskOne)], rows["team:"+string(taskTwo)]
		if len(page.Groups) != 2 || local.TaskID != taskOne || local.Responsible != ports.ResponsibleHuman || local.Review != "awaiting_review_budget" ||
			len(local.Questions) != 1 || local.Questions[0].QuestionID != q.ID || local.Questions[0].OccurrenceID != q.Occurrence.ID ||
			remoteRow.TaskID != taskTwo || remoteRow.Node == nil || *remoteRow.Node != "east" {
			t.Fatalf("%s mismatched decision or placement: %s", name, reply.Data)
		}
	}
	remote.Close()
	lost := read(true, joined)
	requireReply(t, lost, "")
	var partial struct {
		Partial bool `json:"partial"`
		Errors  []struct {
			Source string          `json:"task_source"`
			Code   ports.ErrorCode `json:"code"`
		} `json:"source_errors"`
		Groups []struct {
			Ref  string              `json:"root_task_ref"`
			Root ports.ExecutionCard `json:"root"`
		} `json:"groups"`
		Next *string `json:"next_cursor"`
	}
	must(t, json.Unmarshal(lost.Data, &partial))
	if !partial.Partial || partial.Next != nil || len(partial.Errors) != 1 || partial.Errors[0].Source != "team" ||
		partial.Errors[0].Code == "" || len(partial.Groups) != 1 || partial.Groups[0].Ref != "desk:"+string(taskOne) ||
		len(partial.Groups[0].Root.Questions) != 1 || partial.Groups[0].Root.Questions[0].OccurrenceID != q.Occurrence.ID {
		t.Fatalf("workbench did not isolate controller loss: %s", lost.Data)
	}
}
