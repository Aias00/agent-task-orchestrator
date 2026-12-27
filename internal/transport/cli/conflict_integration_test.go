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

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	rest "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
)

func TestConflictIntegrationCollaborationHost(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("ATO_HOME", filepath.Join(dir, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(dir, "codex"))
	t.Setenv("ATO_REPO_ROOT", "")
	t.Setenv("ATO_PROJECT_CONTROL_ID", "fixture")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	layout := host.LayoutFromEnv()
	must(sqlite.InitializeLocal(ctx, layout.TasksDB))
	must(sqlite.InitializeRequests(ctx, layout.RequestsDB))
	services, err := host.Bootstrap(ctx)
	must(err)
	t.Cleanup(func() { must(services.Close()) })
	admin := auth.Principal{Name: "admin", Token: "fixture-admin", Authority: ports.LocalAuthority,
		Personal: true, Repos: map[ports.RepoAlias]bool{"demo": true},
		Scopes: map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeControl: true, ports.ScopeMaintain: true}}
	reader := auth.Principal{Name: "reader", Token: "fixture-reader", Authority: ports.LocalAuthority,
		Personal: true, Scopes: map[ports.Scope]bool{ports.ScopeRead: true}}
	cfg := auth.Config{Principals: map[ports.PrincipalID]auth.Principal{admin.Name: admin, reader.Name: reader},
		AllowedHosts: map[string]bool{"fixture.invalid": true}, MaxBodyBytes: 65536,
		Repositories:   map[ports.RepoAlias]ports.Repository{"demo": {Alias: "demo"}},
		InsightPricing: ports.InsightPricing{Version: "combined-fixture"}}
	must(services.ConfigureLocal(cfg))
	project, err := services.MigrateProjects(ctx, cfg)
	must(err)
	must(services.OpenProjectResources(ctx))
	gw := services.Gateway
	before := services.Projects
	var out bytes.Buffer
	opts := Options{Host: services, Gateway: gw, Out: &out, Err: &out}
	if gw.Backend.Workbench != before || gw.Backend.Resources != before || before.TeamTasks == nil ||
		before.ResolveAttachment == nil || gw.Backend.Automation == nil || before.Repository != services.ProjectStore {
		t.Fatal("listener capabilities are not attached to the same collaboration application")
	}
	_, err = before.SetProjectMember(ctx, auth.LocalCaller(), "grant", ports.ProjectMembership{
		Project: project.ID, Principal: admin.Name, Role: ports.ProjectAdmin, Active: true,
	})
	must(err)

	id, err := contract.NewID("resource")
	must(err)
	must(services.ProjectStore.Write(ctx, func(tx ports.ProjectWriteTx) error {
		return tx.InsertResource(ports.StoredProjectResource{Summary: ports.ProjectResource{
			ID: ports.ProjectResourceID(id), Project: project.ID, Repository: "demo",
		}, Repo: cfg.Repositories["demo"]}, nil)
	}))
	projectPath := "/api/v1/projects/" + string(project.ID)
	handler := (&rest.Service{Gateway: gw, Config: cfg, Ops: catalog.ServerOperations(ports.LocalAuthority, gw.Backend.Automation != nil), MCPPath: "/mcp"}).NewHandler()
	request := func(token, method, route, body, key string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "https://fixture.invalid"+route, strings.NewReader(body)).WithContext(ctx)
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		r.Header.Set("Idempotency-Key", key)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	discovery := request(admin.Token, "GET", "/api/v1/openapi.json", "", "")
	if discovery.Code != 200 || !bytes.Contains(discovery.Body.Bytes(), []byte(`"/api/v1/vcs/{receipt_id}"`)) ||
		bytes.Contains(discovery.Body.Bytes(), []byte(`"/api/v1/vcs/{receipt_id}/reconcile"`)) {
		t.Fatal("REST must discover the retained receipt without provider reconciliation")
	}
	if w := request(admin.Token, "POST", "/api/v1/vcs/old-receipt/reconcile", "", "retired-route"); w.Code != 404 {
		t.Fatalf("retired provider reconciliation is still routed: %d %s", w.Code, w.Body.String())
	}
	call := func(token, method, route, body, key string, code ports.ErrorCode) json.RawMessage {
		t.Helper()
		w := request(token, method, route, body, key)
		var res envelope.Result
		must(json.Unmarshal(w.Body.Bytes(), &res))
		if code == "" && !res.OK || code != "" && (res.OK || res.Error == nil || res.Error.Code != code) {
			t.Fatalf("%s %s: %s", method, route, w.Body.String())
		}
		if res.IngressID == "" || w.Header().Get("X-ATO-Ingress-ID") != res.IngressID {
			t.Fatalf("%s %s has no matching ingress reference: %s", method, route, w.Body.String())
		}
		return res.Data
	}

	issueBody := `{"title":"Combined fixture","objective":"Check collaboration composition"}`
	var issue ports.Issue
	must(json.Unmarshal(call(admin.Token, "POST", projectPath+"/issues", issueBody, "issue", ""), &issue))
	issuePath := "/api/v1/issues/" + string(issue.ID)
	call(admin.Token, "POST", issuePath+"/comments", `{"revision":1,"text":"shared record"}`, "comment", "")
	dispatchBody := `{"expected_revision":2,"repo":"demo","spec":{"objective":"only queue"},"purpose":"team-compatible"}`
	var manual ports.DispatchReceipt
	must(json.Unmarshal(call(admin.Token, "POST", issuePath+"/dispatches", dispatchBody, "dispatch", ""), &manual))
	call(admin.Token, "POST", issuePath+"/dispatches",
		`{"revision":2,"expected_revision":2,"repo":"demo","spec":{},"purpose":"ambiguous"}`, "ambiguous", ports.ErrUsage)
	if timeline := call(admin.Token, "GET", issuePath+"/timeline", "", "", ""); !bytes.Contains(timeline, []byte(manual.ID)) {
		t.Fatalf("queued dispatch lost its Workbench timeline reference: %s", timeline)
	}

	teamArgs := filepath.Join(dir, "team.json")
	must(os.WriteFile(teamArgs, fmt.Appendf(nil,
		`{"project_id":%q,"kind":"skill","name":"fixture","request_id":"team","body":{"source":"fixture","source_revision":"v1","text":"Use the approved checks."}}`,
		project.ID), 0600))
	if exit := Run(ctx, opts, []string{"project", "collaborate", "team_resource_save", "--json", teamArgs}); exit != 0 {
		t.Fatalf("team CLI exit %d: %s", exit, out.String())
	}
	if got := call(admin.Token, "GET", projectPath+"/team/skill", "", "", ""); !bytes.Contains(got, []byte(`"source_revision":"v1"`)) {
		t.Fatalf("team skill did not survive REST read: %s", got)
	}
	out.Reset()
	if exit := Run(ctx, opts, []string{"project", "call", "team-resources", fmt.Sprintf(`{"project_id":%q,"kind":"skill"}`, project.ID)}); exit != 0 ||
		!bytes.Contains(out.Bytes(), []byte(`"source_revision":"v1"`)) {
		t.Fatalf("project call did not read the team skill: %d %s", exit, out.String())
	}
	if got := call(admin.Token, "GET", projectPath+"/resources", "", "", ""); !bytes.Contains(got, []byte(id)) {
		t.Fatalf("project resource was not visible: %s", got)
	}
	out.Reset()
	if exit := Run(ctx, opts, []string{"project", "resources", "nodes", "--args", fmt.Sprintf(`{"project_id":%q,"repo":"demo"}`, project.ID)}); exit != 0 ||
		!bytes.Contains(out.Bytes(), []byte(`"data":["local"]`)) {
		t.Fatalf("resource node CLI exit %d: %s", exit, out.String())
	}
	if got := call(admin.Token, "GET", issuePath+"/insights", "", "", ""); !bytes.Contains(got, []byte("combined-fixture")) {
		t.Fatalf("listener lost insight pricing: %s", got)
	}
	call(reader.Token, "GET", issuePath+"/insights", "", "", ports.ErrNotFound)
	call(reader.Token, "GET", projectPath+"/resources", "", "", ports.ErrNotFound)

	triggers := projectPath + "/trigger-rules"
	// Seed historical data without publishing an active rule through the service.
	db, err := sql.Open("sqlite", sqlite.ProjectPath(layout.TasksDB))
	must(err)
	defer db.Close()
	rule := ports.TriggerVersion{Rule: ports.TriggerRule{
		Project: project.ID, ID: "old", Version: 1, Repository: "demo", State: "active", Source: "manual", Action: "create",
	}}
	doc, err := json.Marshal(rule)
	must(err)
	_, err = db.ExecContext(ctx, `INSERT INTO collab_trigger_versions(project,rule,version,document) VALUES(?,?,?,?)`,
		rule.Rule.Project, rule.Rule.ID, rule.Rule.Version, string(doc))
	must(err)
	if got := call(admin.Token, "GET", triggers, "", "", ""); !bytes.Contains(got, []byte(`"id":"old"`)) {
		t.Fatalf("historical rule missing: %s", got)
	}
	if w := request(admin.Token, "POST", triggers, `{"rule":{"id":"new"}}`, "trigger-rule"); w.Code != 404 {
		t.Fatalf("retired trigger write is still mounted: %d %s", w.Code, w.Body)
	}
	_, err = before.SetProjectMember(ctx, auth.LocalCaller(), "grant-reader-project", ports.ProjectMembership{
		Project: project.ID, Principal: reader.Name, Role: ports.ProjectAdmin, Active: true,
	})
	must(err)
	if got := call(reader.Token, "GET", triggers, "", "", ""); !bytes.Contains(got, []byte(`"items":[]`)) {
		t.Fatalf("trigger list disclosed a rule without repository access: %s", got)
	}
	call(reader.Token, "GET", triggers+"/old", "", "", ports.ErrForbidden)
	ready, err := before.ReadyProjectDispatches(ctx, 10)
	must(err)
	if len(ready) != 1 || ready[0] != manual.ID {
		t.Fatalf("ordinary project worker lost its dispatch: %v", ready)
	}

	mcp := request(admin.Token, "POST", "/mcp", `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, "")
	for _, tool := range []string{"ato_issue_insights", "ato_team_resources", "ato_trigger_receipts", "ato_action_items", "ato_task_surface"} {
		if mcp.Code != 200 || !bytes.Contains(mcp.Body.Bytes(), []byte(tool)) {
			t.Fatalf("missing %s in MCP tools: %d %s", tool, mcp.Code, mcp.Body.String())
		}
	}
	var tools struct {
		Result struct {
			Tools []struct {
				Name        string `json:"name"`
				InputSchema struct {
					Properties map[string]json.RawMessage `json:"properties"`
				} `json:"inputSchema"`
			} `json:"tools"`
		} `json:"result"`
	}
	must(json.Unmarshal(mcp.Body.Bytes(), &tools))
	requiredFields := map[string]string{"ato_team_resources": "revision", "ato_trigger_receipts": "rule_id",
		"ato_trigger_rule_list": "cursor", "ato_project_resource_nodes": "repo"}
	retired := map[string]bool{
		"ato_trigger_rule_put": true, "ato_trigger_fire": true,
		"ato_vcs_create": true, "ato_vcs_bind": true, "ato_vcs_refresh": true,
	}
	for _, tool := range tools.Result.Tools {
		if retired[tool.Name] {
			t.Errorf("retired tool %s exposed to an administrator", tool.Name)
		}
		field, tracked := requiredFields[tool.Name]
		if tracked && tool.InputSchema.Properties[field] != nil {
			delete(requiredFields, tool.Name)
		}
	}
	if len(requiredFields) != 0 {
		t.Fatalf("MCP inputs missing from discovery: %v", requiredFields)
	}
	clusterPrincipal := admin
	clusterPrincipal.Authority = ports.ClusterAuthority
	clusterConfig := cfg
	clusterConfig.Principals = map[ports.PrincipalID]auth.Principal{clusterPrincipal.Name: clusterPrincipal}
	clusterHandler := (&rest.Service{Gateway: gw, Config: clusterConfig, MCPPath: "/mcp",
		Ops: catalog.ServerOperations(ports.ClusterAuthority, gw.Backend.Automation != nil)}).NewHandler()
	clusterRequest := httptest.NewRequest("POST", "https://fixture.invalid/mcp",
		strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)).WithContext(ctx)
	clusterRequest.Header.Set("Authorization", "Bearer "+clusterPrincipal.Token)
	clusterRequest.Header.Set("Content-Type", "application/json")
	clusterRequest.Header.Set("Accept", "application/json, text/event-stream")
	clusterMCP := httptest.NewRecorder()
	clusterHandler.ServeHTTP(clusterMCP, clusterRequest)
	for _, tool := range []string{"ato_recheck", "ato_action_items", "ato_task_surface", "ato_issue_insights", "ato_trigger_receipts"} {
		if clusterMCP.Code != 200 || !bytes.Contains(clusterMCP.Body.Bytes(), []byte(tool)) {
			t.Fatalf("missing %s in cluster MCP tools: %d %s", tool, clusterMCP.Code, clusterMCP.Body.String())
		}
	}
	readerMCP := request(reader.Token, "POST", "/mcp", `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`, "")
	if readerMCP.Code != 200 || !bytes.Contains(readerMCP.Body.Bytes(), []byte("ato_issue_insights")) ||
		bytes.Contains(readerMCP.Body.Bytes(), []byte("ato_issue_create")) ||
		bytes.Contains(readerMCP.Body.Bytes(), []byte("ato_team_resource_save")) ||
		bytes.Contains(readerMCP.Body.Bytes(), []byte("ato_trigger_fire")) ||
		bytes.Contains(mcp.Body.Bytes(), []byte("ato_recheck")) {
		t.Fatalf("read principal received the wrong MCP tools: %d %s", readerMCP.Code, readerMCP.Body.String())
	}
	badMCP := request(admin.Token, "POST", "/mcp", `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"ato_issue_find","arguments":{"limit":"2"}}}`, "")
	if badMCP.Code != 200 || !bytes.Contains(badMCP.Body.Bytes(), []byte(`"isError":true`)) ||
		!bytes.Contains(badMCP.Body.Bytes(), []byte(`"ingress_id"`)) {
		t.Fatalf("MCP schema validation lost its ingress reference: %d %s", badMCP.Code, badMCP.Body.String())
	}
}
