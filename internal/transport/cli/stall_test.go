package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	rest "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/mcpbridge"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type stallQueries struct {
	ports.TaskQueries
	ports.IngressStore
	recorded int
	requests []ports.EvidenceRequest
}

func (q *stallQueries) StartIngress(context.Context, ports.IngressAttempt) error {
	q.recorded++
	return &ports.APIError{Code: ports.ErrForbidden}
}

func (q *stallQueries) Evidence(ctx context.Context, c ports.Caller, req ports.EvidenceRequest) (ports.EvidenceView, error) {
	q.requests = append(q.requests, req)
	return ports.EvidenceView{Target: ports.TaskBinding{ID: req.Target.TaskID}, Section: *req.Section, Document: []byte(`{"stall_diagnosis":{"category":"unknown"},"unprojected":"secret"}`)}, nil
}

type stallAuth struct{}

func (stallAuth) Authorize(ctx context.Context, req ports.AuthorityRequest) (ports.AuthorizedScope, error) {
	if req.Task == nil {
		return ports.AuthorizedScope{}, nil
	}
	return ports.AuthorizedScope{Task: &ports.TaskBinding{ID: req.Task.TaskID, Kind: ports.StandaloneTask}}, nil
}

func TestStatusDiagnosisMatchesHTTP(t *testing.T) {
	const id = "task-0123456789abcdef0123456789abcdef"
	const run = "run-0123456789abcdef0123456789abcdef"
	q := &stallQueries{}
	gw := &gateway.Gateway{Backend: gateway.Backend{Queries: q, Ingress: q, Authorizer: stallAuth{}, Projector: presentation.New()}}
	var stdout, stderr bytes.Buffer
	opts := Options{Gateway: gw, Out: &stdout, Err: &stderr}
	if code := Run(t.Context(), opts, []string{"status", id, "--diagnosis", "--run-id", run}); code != 0 || !bytes.Contains(stdout.Bytes(), []byte("stall_diagnosis")) {
		t.Fatalf("CLI %d %s %s", code, stdout.String(), stderr.String())
	}
	principal := auth.Principal{Name: "reader", Token: "fixture-reader", Authority: ports.LocalAuthority, Scopes: map[ports.Scope]bool{ports.ScopeRead: true}}
	handler := (&rest.Service{Gateway: gw, Ops: catalog.LocalOperations, Config: auth.Config{AllowedHosts: map[string]bool{"example.com": true}, Principals: map[ports.PrincipalID]auth.Principal{principal.Name: principal}}}).NewHandler()
	request := httptest.NewRequest("GET", "/api/v1/tasks/"+id+"/evidence?section=stall_diagnosis&run_id="+run, nil)
	request.Header.Set("Authorization", "Bearer "+principal.Token)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != 200 || !bytes.Contains(response.Body.Bytes(), []byte("stall_diagnosis")) || bytes.Contains(response.Body.Bytes(), []byte("unprojected")) {
		t.Fatalf("REST %d %s", response.Code, response.Body)
	}
	if q.recorded != 0 {
		t.Fatalf("journaled %d diagnosis requests", q.recorded)
	}
	if len(q.requests) != 2 {
		t.Fatalf("dispatched %d times", len(q.requests))
	}
	for _, r := range q.requests {
		if r.Run == nil || string(*r.Run) != run || r.Timeline != nil || r.Section == nil || *r.Section != ports.EvidenceStallDiagnosis || string(r.Target.TaskID) != id {
			t.Fatalf("bad selector %+v", r)
		}
	}
}

func TestStallConfiguredCLIAndRESTProtectedProjection(t *testing.T) {
	f := newTaskHistoryFixture(t)
	id, _ := f.add(11, f.repo, f.base, false)
	run := f.settle(id, "completed", "completed", nil)
	f.exec("INSERT INTO events(task_id,run_id,kind,detail_json,created_at) VALUES(?,?,'worker_dispatch_open',?,0)", id, run, `{"attempt":1,"revision":0,"input_sha256":"`+strings.Repeat("b", 64)+`"}`)
	f.exec("INSERT INTO events(task_id,run_id,kind,detail_json,created_at) VALUES(?,?,'worker_dispatch_resolved','{}',0)", id, run)
	const private = "ConfiguredOpaqueProjectionValue93004"
	spec := []byte(`{"schema_version":1,"worker_contract":{"acceptance":[],"objective":"verify ` + private + `"}}`)
	f.exec("UPDATE tasks SET spec_json=?,spec_sha256=? WHERE id=?", string(spec), contract.SHA256(spec), id)
	cfg := configFile{
		listenerPolicy: listenerPolicy{AllowedHosts: []string{"example.com"}},
		Repositories:   map[string]string{"demo": f.repo.Root},
		Principals: map[string]configPrincipal{"reader": {TokenEnv: "ATO_SERVER_TOKEN_STALL_READER", Scopes: []string{"read"}, Repositories: []string{"demo"}},
			"other": {TokenEnv: "ATO_SERVER_TOKEN_STALL_OTHER", Scopes: []string{"read"}, Repositories: []string{"demo"}}},
		StdioPrincipal: "reader",
	}
	t.Setenv("ATO_SERVER_TOKEN_STALL_READER", "local-test-opaque-reader-long-value-5127")
	t.Setenv("ATO_SERVER_TOKEN_STALL_OTHER", private)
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
	left, right := mcp.NewInMemoryTransports()
	session, e := server.Connect(t.Context(), left, nil)
	historyMust(t, e)
	defer session.Close()
	client, e := mcp.NewClient(&mcp.Implementation{Name: "fixture"}, nil).Connect(t.Context(), right, nil)
	historyMust(t, e)
	defer client.Close()
	snapshot, e := f.services.Local.ReadStallSnapshot(t.Context(), ports.TaskBinding{ID: id, Kind: ports.StandaloneTask, Repository: f.repo}, nil)
	historyMust(t, e)
	if !strings.Contains(snapshot.Objective, private) {
		t.Fatal("fixture was already redacted")
	}
	type export struct {
		Diagnosis json.RawMessage `json:"stall_diagnosis"`
		Brief     json.RawMessage `json:"takeover_brief"`
		Text      string          `json:"takeover_text"`
	}
	decode := func(data []byte) export {
		t.Helper()
		var v export
		historyMust(t, json.Unmarshal(data, &v))
		if len(v.Brief) == 0 || len(v.Diagnosis) == 0 || v.Text == "" || bytes.Contains(data, []byte(private)) || !bytes.Contains(data, []byte("goal_redacted")) {
			t.Fatal("unprotected or incomplete export")
		}
		var pretty bytes.Buffer
		historyMust(t, json.Compact(&pretty, []byte(v.Text)))
		if !bytes.Equal(pretty.Bytes(), v.Brief) || !bytes.Equal(v.Brief, v.Diagnosis) {
			t.Fatal("brief and rendered text diverged")
		}
		return v
	}
	for range 3 {
		cli := decode(f.run("", "status", string(id), "--diagnosis", "--config", path, "--run-id", string(run)))
		request := httptest.NewRequest("GET", "/api/v1/tasks/"+string(id)+"/evidence?section=stall_diagnosis&run_id="+string(run), nil)
		request.Header.Set("Authorization", "Bearer "+policy.Principals["reader"].Token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, request)
		if w.Code != 200 {
			t.Fatalf("REST status %d %s", w.Code, w.Body)
		}
		var result struct {
			Data json.RawMessage `json:"data"`
		}
		historyMust(t, json.Unmarshal(w.Body.Bytes(), &result))
		httpView := decode(result.Data)
		reply, e := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "ato_evidence", Arguments: map[string]any{"task_id": string(id), "run_id": string(run), "section": "stall_diagnosis"}})
		historyMust(t, e)
		raw, e := json.Marshal(reply)
		historyMust(t, e)
		if reply.IsError || bytes.Contains(raw, []byte(private)) {
			t.Fatal("protected MCP export failed")
		}
		historyMust(t, json.Unmarshal([]byte(reply.Content[0].(*mcp.TextContent).Text), &result))
		stdioView := decode(result.Data)
		if !bytes.Equal(cli.Diagnosis, stdioView.Diagnosis) {
			t.Fatal("stdio and configured status disagree")
		}
		if !bytes.Equal(cli.Diagnosis, httpView.Diagnosis) {
			t.Fatal("REST and configured status disagree")
		}
	}
	historyMust(t, f.services.Local.CheckStallVersion(t.Context(), id, snapshot.Version))
}

type stallIssueReads struct {
	ports.ProjectQueries
	ports.ProjectWorkbenchService
	revoke func()
	target ports.TaskTarget
}

func (a *stallIssueReads) IssueTaskContext(ctx context.Context, c ports.Caller, issue ports.IssueID, target ports.TaskTarget, op ports.Operation) (context.Context, error) {
	a.target = target
	return ctx, nil
}
func (a *stallIssueReads) AuthorizeIssueTask(ctx context.Context, c ports.Caller, issue ports.IssueID, target ports.TaskTarget, op ports.Operation) error {
	if a.revoke != nil {
		a.revoke()
	}
	return nil
}

func TestStallIssueForwardingAndRevocation(t *testing.T) {
	q := &stallQueries{}
	issues := &stallIssueReads{}
	gw := &gateway.Gateway{Backend: gateway.Backend{Queries: q, Ingress: q, Authorizer: stallAuth{}, Projector: presentation.New(), ProjectQueries: issues, Workbench: issues}}
	root := "task-0123456789abcdef0123456789abcdef"
	child := "task-00000000000000000000000000000002"
	run := "run-123456789abcdef0123456789abcdef0"
	args := map[string]any{"issue_id": "issue-00000000000000000000000000000001", "root_task_id": root, "child_task_id": child, "operation": "evidence", "section": "stall_diagnosis"}
	store := auth.NewConfigStore(auth.Config{Principals: map[ports.PrincipalID]auth.Principal{"reader": {Name: "reader", Scopes: map[ports.Scope]bool{ports.ScopeRead: true}}}})
	ctx := auth.WithPolicySource(auth.WithConfig(t.Context(), store.Current()), store.Current)
	call := func(ok bool) {
		t.Helper()
		r := gw.Call(ctx, auth.LocalCaller(), catalog.IssueTaskRead, args)
		if r.OK != ok || !ok && len(r.Data) > 0 && string(r.Data) != "null" || q.recorded != 0 {
			t.Fatalf("issue read=%v expected=%t journal=%d", r, ok, q.recorded)
		}
	}
	call(true)
	if len(q.requests) != 1 || q.requests[0].Run != nil {
		t.Fatal("unexpected default selector")
	}
	for _, bad := range []string{"", "bad"} {
		args["run_id"] = bad
		call(false)
		if len(q.requests) != 1 {
			t.Fatal("invalid selector read the latest run")
		}
	}
	args["run_id"] = run
	call(true)
	if len(q.requests) != 2 || q.requests[1].Run == nil || string(*q.requests[1].Run) != run || q.requests[1].Target.TaskID != ports.TaskID(root) || issues.target.TaskID != ports.TaskID(root) || issues.target.ChildTaskID == nil || string(*issues.target.ChildTaskID) != child || !ports.Equal(q.requests[1].Target.ChildTaskID, issues.target.ChildTaskID) {
		t.Fatalf("lost selectors %+v", q.requests)
	}
	issues.revoke = func() {
		cfg := store.Current()
		cfg.Principals = maps.Clone(cfg.Principals)
		delete(cfg.Principals, "reader")
		store.Swap(cfg)
	}
	call(false)
	if len(q.requests) != 3 {
		t.Fatal("reload did not occur after underlying read")
	}
}
