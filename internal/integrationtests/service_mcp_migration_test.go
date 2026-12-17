package integrationtests

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"net/http/httptest"
	"reflect"
	"regexp"
	"slices"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

func serviceTool(t *testing.T, f *localFixture, method string, params any) []byte {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": method, "params": params,
	})
	must(t, err)
	r := request(f.ctx, "POST", "/mcp", string(body), "")
	r.Header.Set("Accept", "application/json, text/event-stream")
	r.Header.Set("MCP-Protocol-Version", "2025-06-18")
	rec := httptest.NewRecorder()
	f.handler().ServeHTTP(rec, r)
	if rec.Code != 200 {
		t.Fatalf("MCP %s: HTTP %d %s", method, rec.Code, rec.Body.String())
	}
	result := decode[struct {
		Result json.RawMessage
		Error  json.RawMessage
	}](t, rec.Body.Bytes())
	if len(result.Result) == 0 {
		t.Fatalf("MCP %s failed: %s", method, result.Error)
	}
	return result.Result
}

func serviceMCPCall(t *testing.T, f *localFixture, tool string, args map[string]any) envelope.Result {
	t.Helper()
	result := decode[struct {
		Content []struct{ Text string }
		IsError bool `json:"isError"`
	}](t, serviceTool(t, f, "tools/call", map[string]any{"name": "ato_" + tool, "arguments": args}))
	if len(result.Content) != 1 {
		t.Fatalf("missing MCP result for %s: %+v", tool, result)
	}
	reply := decode[envelope.Result](t, []byte(result.Content[0].Text))
	if reply.OK == result.IsError {
		t.Fatalf("inconsistent MCP result for %s: %+v", tool, result)
	}
	return reply
}

type serviceSchema map[string]json.RawMessage

func (s serviceSchema) object(t *testing.T, key string) serviceSchema {
	t.Helper()
	return decode[serviceSchema](t, s[key])
}
func (s serviceSchema) values(t *testing.T, key string) []serviceSchema {
	t.Helper()
	return decode[[]serviceSchema](t, s[key])
}
func (s serviceSchema) expects(t *testing.T, key, want string) {
	t.Helper()
	if string(s[key]) != want {
		t.Errorf("schema %s = %s, want %s", key, s[key], want)
	}
}
func (s serviceSchema) keys(t *testing.T, want ...string) {
	t.Helper()
	if len(s) != len(want) {
		t.Errorf("schema keys = %v, want %v", s, want)
	}
	for _, key := range want {
		if s[key] == nil {
			t.Errorf("schema missing %s", key)
		}
	}
}

func TestServiceNestedRequestSchema(t *testing.T) {
	f := newLocal(t)
	list := decode[struct {
		Tools []struct {
			Name  string
			Input serviceSchema `json:"inputSchema"`
		}
	}](t, serviceTool(t, f, "tools/list", map[string]any{}))
	tool := map[string]serviceSchema{}
	for _, entry := range list.Tools {
		tool[entry.Name] = entry.Input
	}
	for _, op := range []string{"ato_validate", "ato_submit"} {
		t.Run(op, func(t *testing.T) {
			spec := tool[op].object(t, "properties").object(t, "spec").values(t, "oneOf")
			if len(spec) != 3 {
				t.Fatalf("submission variants = %d, want Git standalone, Git parent, and workspace", len(spec))
			}
			spec[2].expects(t, "required", `["schema_version","worker_contract"]`)
			workspace := spec[2].object(t, "properties")
			workspace.keys(t, "schema_version", "worker_contract", "reviewer", "guardrails", "materials")
			workspace.object(t, "materials").expects(t, "maxItems", "8")
			required := decode[[]string](t, spec[0]["required"])
			slices.Sort(required)
			if !slices.Equal(required, []string{"base_ref", "repo", "schema_version", "worker_contract"}) {
				t.Fatalf("standalone required = %v", required)
			}
			spec[0].expects(t, "additionalProperties", "false")
			p := spec[0].object(t, "properties")
			p.keys(t, "schema_version", "repo", "base_ref", "worker_contract", "reviewer", "worktree", "guardrails", "check_files")
			p.object(t, "check_files").expects(t, "maxItems", "64")
			p.object(t, "check_files").expects(t, "uniqueItems", "true")
			p.object(t, "schema_version").expects(t, "const", "1")
			repoRule := p.object(t, "repo")
			if pattern := decode[string](t, repoRule["pattern"]); !regexp.MustCompile(pattern).MatchString("demo") || regexp.MustCompile(pattern).MatchString("/tmp/repo") {
				t.Errorf("spec repository pattern = %q", pattern)
			}
			worker := p.object(t, "worker_contract")
			worker.expects(t, "additionalProperties", "false")
			required = decode[[]string](t, worker["required"])
			slices.Sort(required)
			if !slices.Equal(required, []string{"acceptance", "authorization", "objective", "scope"}) {
				t.Errorf("worker required = %v", required)
			}
			fields := worker.object(t, "properties")
			fields.keys(t, "objective", "scope", "authorization", "acceptance", "agent", "model", "sandbox",
				"permissions", "max_attempts", "max_no_progress_rounds", "timeout_seconds", "memory", "commit_on_completion", "push_on_completion",
				"validation_scope", "verification_policy", "quota_recovery")
			fields.object(t, "validation_scope").expects(t, "enum", `["focused","full"]`)
			fields.object(t, "agent").object(t, "properties").object(t, "kind").expects(t, "enum", `["codex","claude","cursor","pi","dsh"]`)
			sandbox := fields.object(t, "sandbox")
			sandbox.expects(t, "enum", `["workspace-write","read-only"]`)
			sandbox.expects(t, "default", `"workspace-write"`)
			fields.object(t, "commit_on_completion").expects(t, "default", "false")
			fields.object(t, "commit_on_completion").expects(t, "type", `"boolean"`)
			fields.object(t, "permissions").object(t, "properties").object(t, "writable_roots").expects(t, "maxItems", "16")
			fields.object(t, "push_on_completion").expects(t, "default", "false")
			accept := fields.object(t, "acceptance")
			accept.expects(t, "minItems", "1")
			accept.expects(t, "maxItems", "64")
			criterion := accept.object(t, "items")
			criterion.values(t, "allOf")[0].object(t, "then").expects(t, "required", `["checks"]`)
			checks := criterion.object(t, "properties").object(t, "checks").values(t, "anyOf")[0]
			checks.expects(t, "maxItems", "32")
			checks.object(t, "items").expects(t, "maxItems", "128")
			review := p.object(t, "reviewer").values(t, "oneOf")[0]
			review.expects(t, "required", `["agent"]`)
			review.expects(t, "type", `["object","null"]`)
			reviewer := review.object(t, "properties")
			reviewer.object(t, "agent").object(t, "properties").object(t, "kind").expects(t, "enum", `["codex","claude","agy","codex_acpx"]`)
			p.object(t, "worktree").object(t, "properties").object(t, "shared_env_links").object(t, "items").expects(t, "enum", `[".venv","node_modules","venv"]`)
			p.object(t, "guardrails").object(t, "properties").keys(t, "protected_paths", "forbid_delete_paths")
			parent := spec[1].object(t, "properties")
			child := parent.object(t, "children").object(t, "items").object(t, "properties")
			for _, dag := range []serviceSchema{parent, child} {
				dag.object(t, "worker_contract").object(t, "properties").object(t, "commit_on_completion").expects(t, "const", "false")
				if !reflect.DeepEqual(dag["check_files"], p["check_files"]) {
					t.Error("DAG check_files differs from the standalone schema")
				}
			}

			reply := replyFrom(t, f.handler(), request(f.ctx, "GET", "/api/v1/openapi.json", "", ""))
			requireReply(t, reply, "")
			path := "/api/v1/validate"
			if op == "ato_submit" {
				path = "/api/v1/tasks"
			}
			restSpec := decode[serviceSchema](t, reply.Data).object(t, "paths").object(t, path).object(t, "post").
				object(t, "requestBody").object(t, "content").object(t, "application/json").object(t, "schema").
				object(t, "properties").object(t, "spec").values(t, "oneOf")[0].object(t, "properties")
			restWorker := restSpec.object(t, "worker_contract")
			if !reflect.DeepEqual(restSpec["check_files"], p["check_files"]) {
				t.Error("REST check_files differs from MCP")
			}
			for _, contract := range []serviceSchema{worker, restWorker} {
				contract.object(t, "properties").object(t, "quota_recovery").expects(t, "type", `"boolean"`)
				contract.object(t, "properties").object(t, "verification_policy").expects(t, "enum", `["observe_v1","fingerprint_v1"]`)
				if slices.Contains(decode[[]string](t, contract["required"]), "quota_recovery") {
					t.Error("quota_recovery must remain optional")
				}
				if slices.Contains(decode[[]string](t, contract["required"]), "verification_policy") {
					t.Error("verification_policy must remain optional")
				}
			}
			restReview := restSpec.object(t, "reviewer").values(t, "oneOf")[0]
			for _, pair := range [][2]serviceSchema{{fields, restWorker.object(t, "properties")}, {reviewer, restReview.object(t, "properties")}} {
				timeout := pair[0].object(t, "timeout_seconds")
				timeout.expects(t, "type", `"integer"`)
				timeout.expects(t, "minimum", "0")
				timeout.expects(t, "maximum", fmt.Sprint(math.MaxInt64))
				timeout.expects(t, "deprecated", "true")
				timeout.expects(t, "default", "")
				if !reflect.DeepEqual(pair[0]["timeout_seconds"], pair[1]["timeout_seconds"]) {
					t.Error("REST timeout metadata differs from MCP")
				}
			}
			for _, s := range []serviceSchema{restWorker, restReview, tool["ato_resume"]} {
				if slices.Contains(decode[[]string](t, s["required"]), "timeout_seconds") {
					t.Error("legacy timeout became required")
				}
			}
		})
	}
}

func TestServiceMCPValidationBeforeEffects(t *testing.T) {
	f := newLocal(t)
	_, raw := configureAdmission(t, f)
	f.app.Worktrees = &fixtureWorktrees{root: f.root}
	f.app.Launcher = launchFunc{launch: func(context.Context, ports.RunPreparation) (ports.LaunchReceipt, error) {
		t.Error("validation reached launch")
		return ports.LaunchReceipt{}, nil
	}}
	spec := func() map[string]any { return decode[map[string]any](t, raw) }
	validate := func(s map[string]any) envelope.Result {
		return serviceMCPCall(t, f, "validate", map[string]any{"repo": "demo", "spec": s})
	}
	t.Run("offline_dsh", func(t *testing.T) {
		s := spec()
		w := s["worker_contract"].(map[string]any)
		w["agent"], w["permissions"] = map[string]any{"kind": "dsh"}, map[string]any{"network_access": false}
		requireReply(t, validate(s), ports.ErrUnsupportedCapability)
	})
	t.Run("public_arguments", func(t *testing.T) {
		for _, tc := range []struct {
			key   string
			value any
			code  ports.ErrorCode
		}{
			{"repo", f.repo.Root, ports.ErrInvalidRepo},
			{"repo", "../other", ports.ErrInvalidRepo},
			{"unexpected", true, ports.ErrInvalidSpec},
		} {
			s := spec()
			s[tc.key] = tc.value
			requireReply(t, validate(s), tc.code)
		}
		s := spec()
		s["worker_contract"].(map[string]any)["permissions"] = map[string]any{"writable_roots": []string{f.root}}
		requireReply(t, validate(s), "")
		requireReply(t, serviceMCPCall(t, f, "submit", map[string]any{"repo": "demo", "spec": spec()}), ports.ErrUsage)
		requireReply(t, serviceMCPCall(t, f, "submit", map[string]any{"repo": "demo", "spec": spec(), "request_id": "never", "foreground": true}), ports.ErrUsage)
		requireReply(t, serviceMCPCall(t, f, "resume", map[string]any{"task_id": taskOne, "request_id": "never", "timeout_seconds": true}), ports.ErrUsage)
		requireReply(t, serviceMCPCall(t, f, "resume", map[string]any{"task_id": taskOne, "request_id": "never", "foreground": true}), ports.ErrUsage)
	})
	assertServiceAdmissionCounts(t, f, 0, 0)
	if f.app.Worktrees.(*fixtureWorktrees).creates != 0 {
		t.Fatal("validation created a worktree")
	}
}

func assertServiceAdmissionCounts(t *testing.T, f *localFixture, wantTasks, wantRequests int) {
	t.Helper()
	db, err := sql.Open("sqlite", sqlite.RequestPath(f.path))
	must(t, err)
	defer db.Close()
	var requests int
	must(t, db.QueryRowContext(f.ctx, "SELECT count(*) FROM requests").Scan(&requests))
	tasks, err := f.store.Tasks(f.ctx, nil)
	must(t, err)
	if len(tasks) != wantTasks || requests != wantRequests {
		t.Fatalf("tasks = %d, requests = %d, want %d, %d", len(tasks), requests, wantTasks, wantRequests)
	}
}

func TestServiceMCPValidationEffectiveSettings(t *testing.T) {
	f := newLocal(t)
	_, raw := configureAdmission(t, f)
	worktrees := &fixtureWorktrees{root: f.root}
	f.app.Worktrees = worktrees
	f.app.Launcher = launchFunc{launch: func(context.Context, ports.RunPreparation) (ports.LaunchReceipt, error) {
		t.Fatal("validate reached launch")
		return ports.LaunchReceipt{}, nil
	}}
	spec := func() map[string]any { return decode[map[string]any](t, raw) }
	check := func(t *testing.T, s map[string]any) serviceSchema {
		t.Helper()
		before, err := json.Marshal(s)
		must(t, err)
		reply := serviceMCPCall(t, f, "validate", map[string]any{"repo": "demo", "spec": s})
		requireReply(t, reply, "")
		after, err := json.Marshal(s)
		must(t, err)
		if !bytes.Equal(before, after) || bytes.Contains(reply.Data, []byte(f.root)) {
			t.Fatal("validate changed its input or disclosed the repository path")
		}
		result := decode[serviceSchema](t, reply.Data)
		result.expects(t, "repo", `"demo"`)
		result.expects(t, "execution_deadline", "null")
		result.expects(t, "execution_policy", `"observer_only"`)
		return result
	}
	t.Run("explicit_timeouts", func(t *testing.T) {
		for _, seconds := range []int{0, 7201, 86400} {
			for _, reviewer := range []map[string]any{
				nil,
				{"agent": map[string]any{"kind": "codex"}, "timeout_seconds": 0},
				{"agent": map[string]any{"kind": "codex_acpx"}, "timeout_seconds": 86400},
			} {
				s := spec()
				worker := s["worker_contract"].(map[string]any)
				worker["agent"], worker["sandbox"], worker["timeout_seconds"] = map[string]any{"kind": "pi"}, "read-only", seconds
				s["reviewer"] = reviewer
				data := check(t, s)
				data.expects(t, "worker_kind", `"pi"`)
				data.expects(t, "sandbox", `"read-only"`)
				data.expects(t, "timeout_seconds", fmt.Sprint(seconds))
				data.expects(t, "timeout_source", `"spec"`)
				if reviewer == nil {
					data.expects(t, "reviewer_timeout_seconds", "")
					data.expects(t, "reviewer_timeout_source", "")
				} else {
					data.expects(t, "reviewer_timeout_seconds", fmt.Sprint(reviewer["timeout_seconds"]))
					data.expects(t, "reviewer_timeout_source", `"spec"`)
				}
			}
		}
	})
	t.Run("manual_defaults_and_full_inline", func(t *testing.T) {
		s := spec()
		delete(s, "reviewer")
		w := s["worker_contract"].(map[string]any)
		delete(w, "agent")
		w["acceptance"] = []map[string]any{{"id": "review", "kind": "manual", "description": "Human review"}}
		data := check(t, s)
		data.expects(t, "worker_kind", `"codex"`)
		data.expects(t, "sandbox", `"workspace-write"`)
		for _, kind := range []string{"codex", "claude", "cursor", "pi"} {
			w["agent"], w["model"], w["sandbox"] = map[string]any{"kind": kind, "model": "fixture/model"}, "fallback-model", "read-only"
			w["permissions"], w["max_attempts"], w["max_no_progress_rounds"] = map[string]any{"network_access": false, "writable_roots": []string{}}, 2, 2
			w["memory"] = map[string]any{"legacy": "ignored"}
			s["reviewer"] = map[string]any{
				"agent":         map[string]any{"kind": "claude", "model": "fixture/model", "effort": "high"},
				"allowed_kinds": []string{"claude", "codex"}, "session_mode": "resume_if_supported", "timeout_seconds": 300,
				"max_review_rounds": 2, "checklist": []string{"Inspect changes"}, "design_docs": []string{"docs/规则.md"},
			}
			data = check(t, s)
			data.expects(t, "worker_kind", fmt.Sprintf("%q", kind))
			data.expects(t, "sandbox", `"read-only"`)
			data.expects(t, "reviewer_timeout_source", `"spec"`)
		}
	})
	assertServiceAdmissionCounts(t, f, 0, 0)
	if worktrees.creates > 0 {
		t.Fatal("validate created worktrees")
	}
}
