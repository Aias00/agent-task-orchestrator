package integrationtests

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	rest "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
)

type publicCase struct {
	operation, method, path, scope, fields string
	cluster, allowedCase                   bool
}

func TestOperationMatrixPublic(t *testing.T) {
	testID := string(taskOne)
	path := "/api/v1/tasks/" + testID
	hash := strings.Repeat("1", 64)
	question := "request-00000000000000000000000000000001"
	cases := []publicCase{
		{"runtime_status", "GET", "/api/v1/runtime", "maintain", "", false, true},
		{"runtime_drain", "POST", "/api/v1/runtime/drain", "maintain", `{"mode":"drain","request_id":"matrix"}`, false, true},
		{"repositories", "GET", "/api/v1/repositories", "read", "", false, true},
		{"validate", "POST", "/api/v1/validate", "control", `{"repo":"invisible","spec":{}}`, false, true},
		{"submit", "POST", "/api/v1/tasks", "control", `{"repo":"invisible","spec":{},"request_id":"matrix"}`, false, true},
		{"list", "GET", "/api/v1/tasks", "read", "", false, true},
		{"status", "GET", path, "read", "", false, true},
		{"diff", "GET", path + "/diff", "read", "", false, true},
		{"reviews", "GET", path + "/reviews", "read", "", false, true},
		{"trace", "GET", path + "/trace", "read", "", false, true},
		{"stop", "POST", path + "/stop", "control", `{"request_id":"matrix"}`, false, true},
		{"recover", "POST", path + "/recover", "human",
			fmt.Sprintf(`{"request_id":"matrix","run_id":%q,"recovery_token":%q,"evidence_sha256":%q}`, runOne, hash, hash), false, true},
		{"resume", "POST", path + "/resume", "control", `{"request_id":"matrix"}`, false, true},
		{"input_add", "POST", path + "/inputs", "control", `{"request_id":"matrix","text":"synthetic"}`, false, true},
		{"input_list", "GET", path + "/inputs", "read", "", false, true},
		{"receipts", "GET", path + "/receipts", "read", `{"consumer":"matrix"}`, false, true},
		{"receipt_ack", "POST", path + "/receipts/ack", "control",
			fmt.Sprintf(`{"request_id":"matrix","consumer":"matrix","cursor":1,"receipt_id":%q}`, "receipt-"+hash), false, true},
		{"inbox", "GET", path + "/inbox", "read", "", false, true},
		{"answer", "POST", path + "/questions/" + question + "/answer", "human",
			`{"request_id":"matrix","answer":"synthetic"}`, false, true},
		{"accept", "POST", path + "/accept", "human", `{"request_id":"matrix"}`, false, true},
		{"resolve", "POST", path + "/resolve", "control",
			fmt.Sprintf(`{"request_id":"matrix","commit":%q}`, hash[:40]), false, true},
		{"evidence", "GET", path + "/evidence", "read", "", false, true},
		{"nodes", "GET", "/api/v1/nodes", "read", "", true, false},
		{"artifact", "GET", path + "/artifact", "read", "", true, false},
		{"artifact_read", "GET", path + "/artifacts/" + hash, "read", "", true, false},
	}
	for _, tc := range cases {
		t.Run(tc.operation, func(t *testing.T) {
			f := newLocal(t)
			body := map[string]any{}
			if tc.fields != "" {
				body = decode[map[string]any](t, []byte(tc.fields))
			}
			args := map[string]any{}
			for k, v := range body {
				args[k] = v
			}
			if strings.HasPrefix(tc.path, path) {
				args["task_id"] = testID
			}
			if tc.operation == "answer" {
				args["question_id"] = question
			}
			if tc.operation == "artifact_read" {
				args["artifact_id"] = hash
			}
			target := tc.path
			if tc.method == "GET" && len(body) > 0 {
				query := url.Values{}
				for k, v := range body {
					query.Set(k, fmt.Sprint(v))
					delete(body, k)
				}
				target += "?" + query.Encode()
			}
			key, _ := body["request_id"].(string)
			delete(body, "request_id")
			principal := f.cfg.Principals["fixture"]
			principal.Scopes = map[ports.Scope]bool{ports.Scope(tc.scope): true}
			if tc.cluster {
				principal.Authority = ports.ClusterAuthority
			}
			f.cfg.Principals["fixture"] = principal
			denied := principal
			denied.Name, denied.Token, denied.Scopes = "denied", "denied-token", nil
			f.cfg.Principals[denied.Name] = denied
			f.gw.Backend.Health = f.queries
			handler := f.handler()
			if tc.cluster {
				handler = (&rest.Service{Config: f.cfg, Gateway: f.gw, Ops: catalog.LocalOperations}).NewHandler()
			}
			call := func(h http.Handler, token string) (matrixReply, envelope.Result) {
				r := request(f.ctx, tc.method, target, jsonText(t, body), key)
				r.Header.Set("Authorization", "Bearer "+token)
				return matrixHTTP(t, h, r)
			}
			noScope, _ := call(handler, denied.Token)
			if noScope != (matrixReply{403, 1, ports.ErrForbidden}) {
				t.Fatalf("valid input denied at wrong boundary: %+v", noScope)
			}
			got := map[string]any{"scope_denied": noScope}
			if tc.allowedCase {
				code, reply := call(handler, principal.Token)
				got["allowed"] = code
				if code.Code != "" && code.Code != ports.ErrNotFound {
					t.Fatalf("unexpected authorized outcome: %+v", code)
				}
				field := map[string]string{"repositories": "repositories", "list": "tasks",
					"runtime_status": "Draining", "runtime_drain": "Draining"}[tc.operation]
				if field != "" {
					got["projection"] = fieldValue(t, reply, field)
				}
				if tc.operation == "runtime_drain" {
					// Reopen both ledgers and rebuild the public gateway wiring.
					reopened, err := sqlite.OpenLocal(f.ctx, f.path, f.app.Codec, "synthetic", false, f.process)
					must(t, err)
					t.Cleanup(func() { must(t, reopened.Close()) })
					journal, err := sqlite.OpenRequests(f.ctx, sqlite.RequestPath(f.path), f.app.Codec, false)
					must(t, err)
					t.Cleanup(func() { must(t, journal.Close()) })
					f.app.Control, f.app.Journal, f.queries.Store = reopened, journal, reopened
					handler = f.handler()
					_, replay := call(handler, principal.Token)
					_, report := matrixHTTP(t, handler, request(f.ctx, "GET", "/api/v1/runtime", "", ""))
					body["mode"] = "open"
					conflict, _ := call(handler, principal.Token)
					got["drain"] = map[string]any{"replay": reflect.DeepEqual(replay, reply),
						"persisted": fieldValue(t, report, "Draining"), "conflict": conflict}
				}
			}
			comparePython(t, got, map[string]any{"operation": tc.operation, "scope": tc.scope,
				"cluster": tc.cluster, "allowed_case": tc.allowedCase, "arguments": args})
		})
	}
}

type matrixReply struct {
	Status        int             `json:"status"`
	SchemaVersion int             `json:"schema_version"`
	Code          ports.ErrorCode `json:"code"`
}

func matrixHTTP(t *testing.T, h http.Handler, r *http.Request) (matrixReply, envelope.Result) {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	reply := decode[envelope.Result](t, w.Body.Bytes())
	projected := matrixReply{Status: w.Code, SchemaVersion: reply.SchemaVersion}
	if reply.Error != nil {
		projected.Code = reply.Error.Code
	}
	return projected, reply
}

func fieldValue(t *testing.T, reply envelope.Result, field string) any {
	t.Helper()
	requireReply(t, reply, "")
	data := decode[map[string]any](t, reply.Data)
	value, ok := data[field]
	if !ok {
		t.Fatalf("%s missing from public data: %s", field, reply.Data)
	}
	return value
}

func jsonText(t *testing.T, data any) string {
	t.Helper()
	b, err := json.Marshal(data)
	must(t, err)
	return string(b)
}

func pythonMatrix(t *testing.T, input map[string]any) []byte {
	t.Helper()
	python := os.Getenv("ATO_MATRIX_PYTHON")
	if python == "" {
		t.Skip("use scripts/run_operation_matrix.py for the isolated Python reference")
	}
	// Give the reference its own task and request DB independent of the Go fixture.
	root := t.TempDir()
	repo, err := filepath.Abs("../..")
	must(t, err)
	cmd := exec.CommandContext(t.Context(), python, filepath.Join(repo, "tests", "operation_matrix_probe.py"))
	cmd.Env = []string{"PYTHONPATH=" + repo, "PYTHONDONTWRITEBYTECODE=1", "PATH=" + os.Getenv("PATH"),
		"HOME=" + root, "ATO_HOME=" + root, "CODEX_HOME=" + filepath.Join(root, "codex")}
	cmd.Stdin = strings.NewReader(jsonText(t, input))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	result, err := cmd.Output()
	if err != nil {
		t.Fatalf("Python matrix reference: %v\n%s", err, stderr.String())
	}
	return result
}

func comparePython(t *testing.T, got any, input map[string]any) {
	t.Helper()
	observed := decode[any](t, []byte(jsonText(t, got)))
	expected := decode[any](t, pythonMatrix(t, input))
	if !reflect.DeepEqual(observed, expected) {
		t.Fatalf("Go %s\nPython %s", jsonText(t, observed), jsonText(t, expected))
	}
}

func TestOperationMatrixOpenAPI(t *testing.T) {
	f := newLocal(t)
	handler := f.handler()
	noAuth := request(f.ctx, "GET", "/api/v1/openapi.json", "", "")
	noAuth.Header.Del("Authorization")
	denied, _ := matrixHTTP(t, handler, noAuth)
	if denied != (matrixReply{401, 1, ports.ErrAuthRequired}) {
		t.Fatalf("OpenAPI leaked to an unauthenticated principal: %+v", denied)
	}
	status, reply := matrixHTTP(t, handler, request(f.ctx, "GET", "/api/v1/openapi.json", "", ""))
	if status.Status != 200 {
		t.Fatalf("OpenAPI response: %+v", status)
	}
	goDoc := decode[map[string]any](t, reply.Data)
	paths := goDoc["paths"].(map[string]any)
	operation := paths["/api/v1/tasks"].(map[string]any)["get"].(map[string]any)
	python := decode[map[string]any](t, pythonMatrix(t, map[string]any{"operation": "openapi", "cluster": true}))
	if operation["operationId"] != "list" || goDoc["openapi"] != python["version"] || python["has_operation"] != true {
		t.Fatalf("OpenAPI operation/version drift: Go %v, Python %v", operation, python)
	}
	// Documented compatibility gap: Python publishes a bare authenticated schema
	// with bearer security and argument/response contracts; Go wraps a minimal one.
	if _, has := goDoc["security"]; has || python["has_security"] != true || reply.SchemaVersion != 1 {
		t.Fatal("Recheck the reported OpenAPI difference")
	}
}

func TestOperationMatrixHTTP(t *testing.T) {
	for _, operation := range []string{"health", "mcp.http", "mcp.initialize", "mcp.tools_list"} {
		t.Run(operation, func(t *testing.T) {
			f := newLocal(t)
			f.gw.Backend.Health = f.queries
			principal := f.cfg.Principals["fixture"]
			principal.Scopes = map[ports.Scope]bool{ports.ScopeRead: true}
			f.cfg.Principals["fixture"] = principal
			h := f.handler()
			if operation == "health" {
				r := request(f.ctx, "GET", "/health", "", "")
				visible, result := matrixHTTP(t, h, r)
				requireReply(t, result, "")
				if visible.Status != 200 || fieldValue(t, result, "Status") != "ready" {
					t.Fatalf("unexpected local readiness: %s", result.Data)
				}
				r.Header.Del("Authorization")
				denied, _ := matrixHTTP(t, h, r)
				if denied != (matrixReply{401, 1, ports.ErrAuthRequired}) {
					t.Fatalf("unauthenticated health: %+v", denied)
				}
				return
			}
			post := func(body string, anonymous bool) *httptest.ResponseRecorder {
				r := request(f.ctx, "POST", "/mcp", body, "")
				r.Header.Set("Accept", "application/json, text/event-stream")
				r.Header.Set("MCP-Protocol-Version", "2025-06-18")
				if anonymous {
					r.Header.Del("Authorization")
				}
				reply := httptest.NewRecorder()
				h.ServeHTTP(reply, r)
				return reply
			}
			const initialize = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"synthetic","version":"1"}}}`
			const list = `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`
			if operation == "mcp.http" {
				denied := post(initialize, true)
				if denied.Code != 401 {
					t.Fatalf("unauthenticated MCP: %d %s", denied.Code, denied.Body)
				}
			}
			if operation != "mcp.tools_list" {
				response := post(initialize, false)
				doc := decode[struct {
					Result struct {
						ProtocolVersion string `json:"protocolVersion"`
					}
				}](t, response.Body.Bytes())
				if response.Code != 200 || doc.Result.ProtocolVersion != "2025-06-18" ||
					response.Header().Get("Mcp-Session-Id") != "" {
					t.Fatalf("stateless initialize: %d %s", response.Code, response.Body)
				}
				ack := post(`{"jsonrpc":"2.0","method":"notifications/initialized"}`, false)
				if ack.Code != 202 {
					t.Fatalf("initialize acknowledgement: %d %s", ack.Code, ack.Body)
				}
				return
			}
			response := post(list, false)
			doc := decode[struct {
				Result struct {
					Tools []struct {
						Name        string
						InputSchema struct{ Required []string }
					}
				}
			}](t, response.Body.Bytes())
			seen := map[string]bool{}
			var goRequired []string
			for _, tool := range doc.Result.Tools {
				seen[tool.Name] = true
				if tool.Name == "ato_status" {
					goRequired = tool.InputSchema.Required
				}
			}
			if response.Code != 200 || !seen["ato_status"] || !seen["ato_repositories"] ||
				seen["ato_answer"] || seen["ato_submit"] || seen["ato_runtime_drain"] {
				t.Fatalf("read-scoped tools: %d %s", response.Code, response.Body)
			}
			wantRequired := []string{"task_id"}
			if !slices.Equal(goRequired, wantRequired) {
				t.Fatalf("Go MCP status requires %v, want %v", goRequired, wantRequired)
			}
			python := decode[struct {
				Required []string `json:"status_required"`
			}](t, pythonMatrix(t, map[string]any{"operation": operation, "cluster": false}))
			if !slices.Equal(python.Required, goRequired) {
				t.Fatalf("MCP status required fields differ: Go %v, Python %v", goRequired, python.Required)
			}
		})
	}
}

func TestOperationMatrixCLI(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{"serve", []string{"serve"}},
		{"mcp", []string{"mcp"}},
		{"cluster.serve", []string{"cluster", "serve"}},
		{"cluster.mcp", []string{"cluster", "mcp"}},
		{"cluster.init", []string{"cluster", "init"}},
		{"cluster.migrate", []string{"cluster", "migrate"}},
		{"cluster.configure", []string{"cluster", "configure"}},
		{"cluster.scheduler", []string{"cluster", "scheduler"}},
		{"version", []string{"--version"}},
		{"help", []string{"--help"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolated(t)
			var out, stderr bytes.Buffer
			code := cli.Run(t.Context(), cli.Options{Out: &out, Err: &stderr, Host: &host.Services{}}, tc.args)
			if tc.name == "version" {
				reference := decode[struct {
					Display      string `json:"display"`
					Version      string `json:"version"`
					CreatedState bool   `json:"created_state"`
				}](t, pythonMatrix(t, map[string]any{"operation": "version"}))
				if code != 0 || strings.TrimSpace(out.String()) != "ato "+host.Version ||
					reference.Display != "ato "+reference.Version || reference.CreatedState {
					t.Fatalf("unexpected version reports: Go %q, Python %+v", &out, reference)
				}
				if _, err := os.Stat(host.LayoutFromEnv().TasksDB); !os.IsNotExist(err) {
					t.Fatalf("Go version opened its task ledger: %v", err)
				}
				return
			}
			if tc.name == "help" {
				if code != 0 || !strings.Contains(out.String(), "Usage: ato") ||
					!strings.Contains(out.String(), "cluster") || !strings.Contains(out.String(), "guest-test") {
					t.Fatalf("invalid root help: code=%d out=%s err=%s", code, &out, &stderr)
				}
				return
			}
			want := ports.ErrUsage
			if tc.name == "serve" {
				want = ports.ErrInvalidServerConfig
			}
			if code != envelope.ExitCode(want) {
				t.Fatalf("missing configuration was accepted: code=%d out=%s err=%s", code, &out, &stderr)
			}
			if tc.name == "mcp" {
				if out.Len() != 0 {
					t.Fatalf("stdio MCP wrote a startup error to its protocol stream: %s", &out)
				}
				requireReply(t, decode[envelope.Result](t, stderr.Bytes()), want)
				return
			}
			requireReply(t, decode[envelope.Result](t, out.Bytes()), want)
		})
	}
}

func TestOperationMatrixLocalCLI(t *testing.T) {
	for _, action := range []string{"binding", "ask", "status", "notification-policy"} {
		t.Run(action, func(t *testing.T) {
			f := newLocal(t)
			f.seed(t, taskOne, runOne, f.repo)
			layout := host.LayoutFromEnv()
			f.queries.Layout = layout
			services := &host.Services{App: f.app, Layout: layout, Local: f.store, Queries: f.queries}
			run := func(args ...string) envelope.Result {
				t.Helper()
				var out, stderr bytes.Buffer
				code := cli.Run(f.ctx, cli.Options{Out: &out, Err: &stderr, Host: services, Gateway: f.gw}, args)
				result := decode[envelope.Result](t, out.Bytes())
				if (code == 0) != result.OK {
					t.Fatalf("%v returned %d: %s (%s)", args, code, &out, &stderr)
				}
				return result
			}
			switch action {
			case "binding":
				result := run("agent", "binding", string(taskOne))
				requireReply(t, result, "")
				if fieldValue(t, result, "task_id") != string(taskOne) ||
					fieldValue(t, result, "origin").(map[string]any)["kind"] != "codex" {
					t.Fatalf("wrong task origin binding: %s", result.Data)
				}
				worker := fieldValue(t, result, "worker").(map[string]any)
				if worker["kind"] != "codex" || worker["transport"] != "app_server" {
					t.Fatalf("wrong frozen worker binding: %s", result.Data)
				}
				requireReply(t, run("agent", "binding", string(taskTwo)), ports.ErrNotFound)
			case "ask":
				args := []string{"agent", "ask", string(taskOne), "--kind", "synthetic", "--reason", "matrix"}
				requireReply(t, run(args...), ports.ErrUsage)
				result := run(append(args, "--question", "Which synthetic choice?")...)
				id := ports.RequestID(fieldValue(t, result, "request_id").(string))
				reopened, err := sqlite.OpenLocal(f.ctx, f.path, f.app.Codec, "matrix", false, f.process)
				must(t, err)
				t.Cleanup(func() { must(t, reopened.Close()) })
				question, err := reopened.Question(f.ctx, id)
				must(t, err)
				notices, err := reopened.NoticeHistory(f.ctx, taskOne)
				must(t, err)
				if question.TaskID != taskOne || question.RunID == nil || *question.RunID != runOne ||
					question.State != "open" || len(notices) != 1 || notices[0].Kind != ports.NoticeQuestion {
					t.Fatalf("question/outbox reopen: %+v %+v", question, notices)
				}
			case "status":
				result := run("system", "status")
				requireReply(t, result, "")
				if fieldValue(t, result, "state_dir") != layout.StateRoot ||
					fieldValue(t, result, "version") != host.Version {
					t.Fatalf("unexpected system identity: %s", result.Data)
				}
				_ = fieldValue(t, result, "notifications")
			case "notification-policy":
				must(t, os.MkdirAll(layout.StateRoot, 0o700))
				settings := `{"notifications_enabled":false,"muted_repos":["/synthetic/repo"]}`
				must(t, os.WriteFile(filepath.Join(layout.StateRoot, "settings.json"), []byte(settings), 0o600))
				result := run("system", "notification-policy")
				requireReply(t, result, "")
				if fieldValue(t, result, "notifications_enabled") != false ||
					!reflect.DeepEqual(fieldValue(t, result, "muted_repos"), []any{"/synthetic/repo"}) {
					t.Fatalf("persisted policy changed: %s", result.Data)
				}
			}
		})
	}
}

func TestOperationMatrixParentReceipts(t *testing.T) {
	f := newLocal(t)
	p, before := seedParent(t, f)
	path := "/api/v1/tasks/" + string(before.Task.ID) + "/receipts"
	wiring := func(p *sqlite.Parents) http.Handler {
		trust := host.LocalTrust{Parents: p, Rows: f.store, Repos: f.queries.Repos}
		commands := &application.ParentCommands{Service: parent.Service{Authority: p, Auth: trust}}
		f.gw.Backend.Authorizer, f.queries.Auth, f.app.Authorization = trust, trust, trust
		f.queries.Parent, f.app.Parent = commands, commands
		return f.handler()
	}
	h := wiring(p)
	read := func(h http.Handler, consumer string) envelope.Result {
		return replyFrom(t, h, request(f.ctx, "GET", path+"?consumer="+consumer, "", ""))
	}
	type receipt struct {
		ID     string       `json:"receipt_id"`
		Cursor int          `json:"cursor"`
		Child  ports.TaskID `json:"child_task_id"`
		Kind   string       `json:"kind"`
	}
	type page struct {
		Receipts []receipt `json:"receipts"`
	}
	initial := read(h, "matrix")
	requireReply(t, initial, "")
	if len(decode[page](t, initial.Data).Receipts) != 0 {
		t.Fatalf("initial parent has receipts: %s", initial.Data)
	}
	child := before.Children[0].Task
	doc := parentCheckpoint(t, before.Document)
	member := doc["nodes"].(map[string]any)[child.ChildName].(map[string]any)
	member["state"], member["error"] = "blocked", "CHECKS_FAILED"
	after := before
	encoded, err := contract.Encode(doc)
	must(t, err)
	after.Document = encoded
	transition := ports.ParentTransition{Before: before, After: after}
	// An injected checkpoint write rollback must also suppress its receipt.
	db, err := sql.Open("sqlite", sqlite.ParentPath(f.path))
	must(t, err)
	t.Cleanup(func() { must(t, db.Close()) })
	_, err = db.ExecContext(f.ctx, `CREATE TRIGGER matrix_rollback BEFORE UPDATE OF state_json ON workflows
		BEGIN SELECT RAISE(ABORT, 'synthetic checkpoint fault'); END`)
	must(t, err)
	if err := p.SaveTransition(f.ctx, transition); err == nil {
		t.Fatal("injected checkpoint fault unexpectedly committed")
	}
	rolledBack := read(h, "matrix")
	requireReply(t, rolledBack, "")
	if len(decode[page](t, rolledBack.Data).Receipts) != 0 {
		t.Fatalf("checkpoint fault leaked receipt: %s", rolledBack.Data)
	}
	_, err = db.ExecContext(f.ctx, "DROP TRIGGER matrix_rollback")
	must(t, err)
	must(t, p.SaveTransition(f.ctx, transition))
	response := read(h, "matrix")
	requireReply(t, response, "")
	pending := decode[page](t, response.Data)
	legacyFields := decode[map[string]any](t, response.Data)
	if _, found := legacyFields["acknowledged_cursor"]; found {
		t.Fatal("recheck the documented receipt-paging shape difference")
	}
	if len(pending.Receipts) != 1 {
		t.Fatalf("expected one unacknowledged receipt: %s", response.Data)
	}
	event := pending.Receipts[0]
	if event.Cursor != 1 || event.Child != child.ID || event.Kind != "blocked" || !strings.HasPrefix(event.ID, "receipt-") {
		t.Fatalf("wrong receipt binding: %+v", event)
	}
	childPath := "/api/v1/tasks/" + string(child.ID) + "/receipts?consumer=matrix"
	requireReply(t, replyFrom(t, h, request(f.ctx, "GET", childPath, "", "")), ports.ErrParentTaskControl)

	ack := func(h http.Handler, key, id string, cursor int) envelope.Result {
		body := fmt.Sprintf(`{"consumer":"matrix","cursor":%d,"receipt_id":%q}`, cursor, id)
		return replyFrom(t, h, request(f.ctx, "POST", path+"/ack", body, key))
	}
	requireReply(t, ack(h, "wrong-cursor", event.ID, 2), ports.ErrStaleRequest)
	requireReply(t, ack(h, "wrong-receipt", "receipt-"+strings.Repeat("a", 64), 1), ports.ErrStaleRequest)
	accepted := ack(h, "valid", event.ID, 1)
	requireReply(t, accepted, "")
	reopened, err := sqlite.OpenParents(f.ctx, f.path, contract.Codec{}, false)
	must(t, err)
	t.Cleanup(func() { must(t, reopened.Close()) })
	h = wiring(reopened)
	replayed := ack(h, "valid", event.ID, 1)
	requireReply(t, replayed, "")
	if !reflect.DeepEqual(accepted, replayed) {
		t.Fatalf("acknowledgement replay changed: %s -> %s", accepted.Data, replayed.Data)
	}
	acknowledged := read(h, "matrix")
	requireReply(t, acknowledged, "")
	stored, err := reopened.ReadReceipts(f.ctx, "fixture", ports.ReceiptsRequest{ParentID: before.Task.ID, Consumer: "matrix"})
	must(t, err)
	if got := decode[page](t, acknowledged.Data); stored.AcknowledgedCursor != 1 || len(got.Receipts) != 0 {
		t.Fatalf("reopen lost consumer checkpoint: %s", acknowledged.Data)
	}
	other := read(h, "another")
	requireReply(t, other, "")
	if got := decode[page](t, other.Data); !reflect.DeepEqual(got.Receipts, pending.Receipts) {
		t.Fatalf("acknowledgement advanced another consumer: %s", other.Data)
	}
	// Unlike the Python journal, the Go local parent path currently accepts
	// this changed intent under the same request key.
	body := fmt.Sprintf(`{"consumer":"another","cursor":1,"receipt_id":%q}`, event.ID)
	changed := replyFrom(t, h, request(f.ctx, "POST", path+"/ack", body, "valid"))
	if !changed.OK {
		t.Fatalf("recheck the documented ACK replay difference: %+v", changed)
	}
	another, err := reopened.ReadReceipts(f.ctx, "fixture", ports.ReceiptsRequest{ParentID: before.Task.ID, Consumer: "another"})
	must(t, err)
	if another.AcknowledgedCursor != 1 {
		t.Fatal("successful changed ACK did not persist its consumer checkpoint")
	}
}

func TestOperationMatrixClusterAuthority(t *testing.T) {
	clusterOps := catalog.NetworkOperations(ports.ClusterAuthority)
	routes := catalog.RoutesFor(clusterOps)
	for _, tc := range []struct {
		operation ports.Operation
		path      string
		scope     ports.Scope
		body      string
	}{
		{ports.OpRecheck, "recheck", ports.ScopeMaintain, `{"checks_only":true}`},
		{ports.OpCleanup, "cleanup", ports.ScopeMaintain, `{"confirm":true}`},
		{ports.OpAsk, "ask", ports.ScopeControl, `{"kind":"confirm","question":"Proceed?"}`},
		{ports.OpSetReviewer, "reviewer", ports.ScopeMaintain, `{"kind":"codex"}`},
	} {
		t.Run(string(tc.operation), func(t *testing.T) {
			f := newLocal(t)
			var out, stderr bytes.Buffer
			opts := cli.Options{Out: &out, Err: &stderr}
			code := cli.Run(f.ctx, opts, []string{"cluster", strings.ReplaceAll(string(tc.operation), "_", "-")})
			if code != 2 {
				t.Fatalf("Go CLI accepted cluster maintenance without a config: %s", out.String())
			}
			requireReply(t, decode[envelope.Result](t, out.Bytes()), ports.ErrUsage)
			if meta := clusterOps[tc.operation]; meta.Scope != tc.scope || !meta.Mutation || meta.MCPTool != "ato_"+string(tc.operation) {
				t.Fatalf("wrong cluster maintenance tool: %+v", meta)
			}
			if !slices.Contains(routes, catalog.Route{Method: http.MethodPost, Path: "/api/v1/tasks/{task_id}/" + tc.path, Operation: tc.operation}) {
				t.Fatalf("missing cluster REST route for %s", tc.operation)
			}
			typed := cluster.Service{Auth: cluster.Grants{Principals: map[ports.PrincipalID]cluster.PrincipalGrant{
				"reader": {Scopes: map[ports.Scope]bool{ports.ScopeRead: true}},
			}}}
			caller := ports.Caller{Authority: ports.ClusterAuthority, Principal: "reader", Origin: ports.OriginREST}
			var err error
			switch tc.operation {
			case ports.OpRecheck:
				_, err = typed.Recheck(f.ctx, caller, ports.RecheckRequest{TaskID: taskOne})
			case ports.OpCleanup:
				_, err = typed.Cleanup(f.ctx, caller, ports.CleanupRequest{TaskID: taskOne, Confirm: true})
			case ports.OpAsk:
				_, err = typed.Ask(f.ctx, caller, ports.AskRequest{TaskID: taskOne, Kind: "confirm", Question: "Proceed?"})
			case ports.OpSetReviewer:
				_, err = typed.SetReviewer(f.ctx, caller, ports.ReviewerRequest{TaskID: taskOne})
			}
			requireCode(t, err, ports.ErrForbidden)
			reader := auth.Principal{Name: "reader", Token: fixturePrincipalToken, Authority: ports.ClusterAuthority,
				Scopes: map[ports.Scope]bool{ports.ScopeRead: true}}
			gw := &gateway.Gateway{Backend: gateway.Backend{Commands: typed, Authorizer: typed.Auth}}
			cfg := auth.Config{Principals: map[ports.PrincipalID]auth.Principal{reader.Name: reader},
				AllowedHosts: map[string]bool{"fixture.invalid": true}, MaxBodyBytes: 1 << 20}
			post := func(authority ports.Authority) envelope.Result {
				t.Helper()
				h := (&rest.Service{Gateway: gw, Config: cfg, Ops: catalog.NetworkOperations(authority)}).NewHandler()
				path := "/api/v1/tasks/" + string(taskOne) + "/" + tc.path
				req := request(f.ctx, http.MethodPost, path, tc.body, "matrix")
				req.Header.Set("Authorization", "Bearer "+reader.Token)
				return replyFrom(t, h, req)
			}
			requireReply(t, post(ports.ClusterAuthority), ports.ErrForbidden)
			requireReply(t, post(ports.LocalAuthority), ports.ErrNotFound)
			python := decode[matrixReply](t, pythonMatrix(t, map[string]any{"operation": "authority", "cluster": true,
				"arguments": map[string]any{"operation": tc.operation}}))
			if python != (matrixReply{404, 1, ports.ErrNotFound}) {
				t.Fatalf("Python cluster facade rejection changed: %+v", python)
			}
		})
	}
}
