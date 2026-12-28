package integrationtests

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	"github.com/Aias00/agent-task-orchestrator/internal/core/verification"
)

type clusterTestJSON = map[string]json.RawMessage

func clusterMCP(t *testing.T, f *localFixture, body string) clusterTestJSON {
	t.Helper()
	return decode[clusterTestJSON](t, rawMCPResult(t, f.ctx, f.handler(), "", "", body))
}

func TestClusterRESTAndMCPDiscoverFixedPlacement(t *testing.T) {
	f := newLocal(t)
	answerPath := "/api/v1/tasks/{task_id}/questions/{question_id}/answer"
	for _, cluster := range []bool{false, true} {
		p := f.cfg.Principals["fixture"]
		if cluster {
			p.Authority = ports.ClusterAuthority
		}
		f.cfg.Principals["fixture"] = p
		r := replyFrom(t, f.handler(), request(f.ctx, "GET", "/api/v1/openapi.json", "", ""))
		requireReply(t, r, "")
		type parameter struct {
			Name     string
			Required bool
		}
		api := decode[struct {
			Paths map[string]map[string]struct {
				Operation string      `json:"operationId"`
				Params    []parameter `json:"parameters"`
				Body      struct {
					Content map[string]struct{ Schema json.RawMessage }
				} `json:"requestBody"`
			}
		}](t, r.Data)
		answer := api.Paths[answerPath]["post"]
		var names []string
		for _, param := range answer.Params {
			if !param.Required {
				t.Fatalf("optional answer parameter: %s", param.Name)
			}
			names = append(names, param.Name)
		}
		if answer.Operation != "answer" || !slices.Equal(names, []string{"task_id", "question_id", "Idempotency-Key"}) {
			t.Fatalf("answer discovery = %+v", answer)
		}
		for path, fields := range map[string][]string{
			"/api/v1/tasks":                    {"history_view"},
			"/api/v1/tasks/{task_id}/trace":    {"event_kinds"},
			"/api/v1/tasks/{task_id}/evidence": {"event_kinds", "section", "review_section"},
			"/api/v1/tasks/{task_id}/activity": {"after_cursor"},
		} {
			for _, field := range fields {
				if !slices.ContainsFunc(api.Paths[path]["get"].Params, func(param parameter) bool { return param.Name == field }) {
					t.Errorf("OpenAPI missing %s for %s", field, path)
				}
			}
		}
		for operation, field := range map[string]string{"stop": "child_task_id", "resume": "expected_binding"} {
			body := api.Paths["/api/v1/tasks/{task_id}/"+operation]["post"].Body.Content["application/json"].Schema
			if decode[clusterTestJSON](t, decode[clusterTestJSON](t, body)["properties"])[field] == nil {
				t.Errorf("OpenAPI missing %s for %s", field, operation)
			}
		}
		mcp := clusterMCP(t, f, `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)
		tools := decode[[]struct {
			Name        string
			InputSchema json.RawMessage
		}](t, mcp["tools"])
		var submit, accept json.RawMessage
		for _, tool := range tools {
			if tool.Name == "ato_submit" {
				submit = tool.InputSchema
			}
			if tool.Name == "ato_accept" {
				accept = tool.InputSchema
			}
		}
		if decode[clusterTestJSON](t, decode[clusterTestJSON](t, accept)["properties"])["run_id"] == nil {
			t.Fatal("MCP acceptance lost its run binding")
		}
		for _, raw := range []json.RawMessage{api.Paths["/api/v1/tasks"]["post"].Body.Content["application/json"].Schema, submit} {
			shape := decode[clusterTestJSON](t, raw)
			properties := decode[clusterTestJSON](t, shape["properties"])
			spec := decode[clusterTestJSON](t, properties["spec"])
			variants := decode[[]clusterTestJSON](t, spec["oneOf"])
			parentProps := decode[clusterTestJSON](t, variants[1]["properties"])
			children := decode[clusterTestJSON](t, parentProps["children"])
			child := decode[clusterTestJSON](t, children["items"])
			childProps := decode[clusterTestJSON](t, child["properties"])
			worker := decode[clusterTestJSON](t, parentProps["worker_contract"])
			if slices.Contains(decode[[]string](t, worker["required"]), "timeout_seconds") {
				t.Fatal("legacy timeout became a required parent field")
			}
			if !cluster {
				if properties["node"] != nil || childProps["execution_node_id"] != nil {
					t.Fatal("local discovery exposes cluster placement")
				}
				continue
			}
			opVariants := decode[[]clusterTestJSON](t, shape["oneOf"])
			base := decode[clusterTestJSON](t, decode[clusterTestJSON](t, variants[0]["properties"])["base_ref"])
			required := decode[[]string](t, variants[1]["required"])
			if !slices.Contains(decode[[]string](t, opVariants[0]["required"]), "node") ||
				decode[int](t, base["maxLength"]) != 255 ||
				!slices.Contains(required, "integration_node_id") || !slices.Contains(required, "final_node_id") ||
				!slices.Contains(decode[[]string](t, child["required"]), "execution_node_id") {
				t.Fatalf("cluster placement missing from schema %s", raw)
			}
		}
		requireReply(t, replyFrom(t, f.handler(), request(f.ctx, "GET", "/api/v1/tasks/"+string(taskOne)+"/artifacts/..%2F..%2Fsecret", "", "")), ports.ErrNotFound)
		g := &gateway.Gateway{}
		requireReply(t, g.Call(f.ctx, auth.NetworkCaller(p, ports.OriginMCP, p.Authority), ports.OpArtifactRead,
			map[string]any{"task_id": string(taskOne), "artifact_id": "../../secret"}), ports.ErrUsage)
		allScopes := p.Scopes
		for _, scope := range []ports.Scope{ports.ScopeControl, ports.ScopeHuman} {
			p.Scopes = map[ports.Scope]bool{scope: true}
			f.cfg.Principals["fixture"] = p
			mcp := clusterMCP(t, f, `{"jsonrpc":"2.0","id":3,"method":"tools/list","params":{}}`)
			discovered := decode[[]struct{ Name string }](t, mcp["tools"])
			answer := slices.ContainsFunc(discovered, func(tool struct{ Name string }) bool {
				return tool.Name == "ato_answer"
			})
			if answer != (scope == ports.ScopeHuman) {
				t.Fatalf("unexpected answer tool visibility for %s", scope)
			}
		}
		p.Scopes = allScopes
		f.cfg.Principals["fixture"] = p
	}
}

func TestClusterControllerBundleExamplesAndInlineValidation(t *testing.T) {
	f := newLocal(t)
	file, err := os.ReadFile(filepath.Join("..", "..", "..", "skills", "ato", "templates", "controller-calls.example.json"))
	must(t, err)
	examples := decode[clusterTestJSON](t, file)
	parent := decode[clusterTestJSON](t, examples["parent_task_examples"])
	delete(examples, "parent_task_examples")
	file, err = os.ReadFile(filepath.Join("..", "..", "..", "skills", "ato", "templates", "go-controller-calls.example.json"))
	must(t, err)
	goExamples := decode[clusterTestJSON](t, file)
	ops, err := contract.Operations(false, true)
	must(t, err)
	seen := map[ports.Operation]bool{}
	for _, calls := range []clusterTestJSON{examples, parent, goExamples} {
		for name, args := range calls {
			op := ports.Operation(name)
			seen[op] = true
			fields, err := contract.ParseObject(args, ports.ErrInvalidJSON)
			must(t, err)
			if err := contract.CheckArguments(op, fields, contract.ArgumentSurface{MCP: true}); err != nil {
				t.Fatalf("example %s rejected by shared contract: %s", name, err)
			}
		}
	}
	if len(ops) != len(seen) {
		t.Fatalf("examples cover %d operations, expected %d", len(seen), len(ops))
	}
	for _, op := range ops {
		if !seen[op.Operation] {
			t.Fatalf("missing %s example", op.Operation)
		}
	}
	submit := decode[clusterTestJSON](t, examples["submit"])
	delete(submit, "request_id")
	want, err := contract.Encode(submit)
	must(t, err)
	got, err := contract.CanonicalJSON(examples["validate"])
	must(t, err)
	if !bytes.Equal(want, got) {
		t.Fatal("validation and submission use different example specs")
	}
	git := initGitFixture(t, f)
	git(f.repo.Root, "commit", "--allow-empty", "-m", "base")
	codec := contract.Codec{Exec: platform.Executor{}, ATOHome: os.Getenv("ATO_HOME")}
	f.app.Codec, f.gw.Backend.Codec, f.app.ResolveRepository = codec, codec, codec.ResolveRepository
	f.app.Launcher = launchFunc{launch: func(context.Context, ports.RunPreparation) (ports.LaunchReceipt, error) {
		t.Fatal("validate launched a worker")
		return ports.LaunchReceipt{}, nil
	}}
	for _, args := range []json.RawMessage{parent["validate"], examples["validate"]} {
		wire := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"ato_validate","arguments":` + string(args) + `}}`
		mcp := clusterMCP(t, f, wire)
		content := decode[[]struct{ Text string }](t, mcp["content"])
		if len(content) != 1 {
			t.Fatalf("expected one response: %+v", mcp)
		}
		reply := decode[envelope.Result](t, []byte(content[0].Text))
		requireReply(t, reply, "")
		preview := decode[clusterTestJSON](t, reply.Data)
		if string(preview["repo"]) != `"demo"` || string(preview["valid"]) != "true" ||
			string(preview["execution_policy"]) != `"observer_only"` || string(preview["execution_deadline"]) != "null" {
			t.Fatalf("invalid preview: %s", reply.Data)
		}
		if bytes.Equal(args, parent["validate"]) {
			if string(preview["role"]) != `"parent"` {
				t.Fatalf("parent reply: %s", reply.Data)
			}
		} else if len(preview["timeout_seconds"]) != 0 ||
			string(preview["commit_on_completion"]) != "true" || string(preview["push_on_completion"]) != "false" {
			t.Fatalf("standalone reply: %s", reply.Data)
		}
	}
	tasks, err := f.store.Tasks(f.ctx, nil)
	must(t, err)
	if len(tasks) != 0 {
		t.Fatalf("validation wrote %d tasks", len(tasks))
	}
}

func TestClusterReviewPackageFitsByteBudgetAndScrubsPriorEvidence(t *testing.T) {
	f := newLocal(t)
	git := initGitFixture(t, f)
	git(f.repo.Root, "commit", "--allow-empty", "-m", "base")
	base := ports.GitOID(git(f.repo.Root, "rev-parse", "HEAD"))
	cfg := &ports.ReviewerConfig{Digest: contract.SHA256([]byte("fixture-review")), Agent: ports.AgentSelection{Kind: ports.ProviderCodex}, SessionMode: "fresh_only"}
	binding := ports.TaskBinding{ID: taskOne, Kind: ports.StandaloneTask, Repository: f.repo}
	spec := ports.FrozenSpec{Repo: f.repo, Base: base, Reviewer: cfg, Contract: ports.WorkerContract{Objective: "Review", Scope: "Fixture", Authorization: "Read"}}
	g := &gitops.Repository{WorktreesDir: filepath.Join(f.root, "worktrees"), FrozenSpec: func(context.Context, ports.TaskBinding) (ports.FrozenSpec, error) { return spec, nil }}
	wt, err := g.Create(f.ctx, binding, spec)
	must(t, err)
	// A large path list and a patch large enough to trim independently.
	for i := 0; i < 128; i++ {
		name := fmt.Sprintf("%03d%s", i, strings.Repeat("é", 115))
		must(t, os.WriteFile(filepath.Join(wt.Path, name), []byte(strings.Repeat("a", 220)+"\n"), 0600))
	}
	must(t, os.WriteFile(filepath.Join(wt.Path, "long-fixture"), []byte(strings.Repeat("z", 119<<10)+"\n"), 0600))
	product, err := g.Snapshot(f.ctx, wt)
	must(t, err)
	digest := contract.SHA256([]byte("[]"))
	secret := "local-review-fixture-key"
	endpoints := "/api/v1/tasks /tasks/{id} /health /dev/null"
	private := "/Users/fixture/work /home/fixture/work /var/lib/ato.db /private/cache /tmp/log /Volumes/host file:///run/secret "
	prior := ports.Finding{Severity: "blocker", Evidence: private + wt.Path + "/fixture " + secret + " " + endpoints}
	p := verification.Packages{Git: g, Env: []string{"FIXTURE_API_KEY=" + secret}}
	pkg := ports.ReviewPackage{Binding: ports.ReviewerRequestBinding{Run: ports.RunBinding{Task: binding, RunID: runOne}, Round: 1, Product: product.ID,
		InputSHA: digest, ConfigSHA: cfg.Digest}, Worktree: wt, Contract: spec, Inputs: ports.InputSnapshot{Digest: digest}, Previous: []ports.Finding{
			prior, {Severity: "major", Evidence: "advisory fixture outside the repair"},
		}}
	req, _, err := p.PrepareReview(f.ctx, pkg)
	must(t, err)
	if !strings.Contains(req.Prompt, "Targeted re-review") || strings.Contains(req.Prompt, "advisory fixture outside the repair") {
		t.Fatal("re-review did not isolate the previous blocker")
	}
	if len(req.Prompt) >= 128<<10 || !strings.Contains(req.Prompt, "changed_file_list_limited") ||
		!strings.Contains(req.Prompt, "patch_exceeds_inline_budget") || !strings.Contains(req.Prompt, endpoints) ||
		strings.Count(req.Prompt, "[host-path]") != 8 || strings.Contains(req.Prompt, secret) || strings.Contains(req.Prompt, wt.Path) {
		t.Fatalf("unexpected review prompt (%d bytes), changed marker=%v, patch marker=%v, redaction count=%d", len(req.Prompt),
			strings.Contains(req.Prompt, "changed_file_list_limited"), strings.Contains(req.Prompt, "patch_exceeds_inline_budget"), strings.Count(req.Prompt, "[host-path]"))
	}
}
