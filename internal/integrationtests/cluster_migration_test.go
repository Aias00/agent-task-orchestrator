package integrationtests

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/gateway"
	"github.com/Aias00/agent-task-orchestrator/internal/verification"
)

type clusterTestJSON = map[string]json.RawMessage

func clusterMCP(t *testing.T, f *localFixture, body string) clusterTestJSON {
	t.Helper()
	r := request(f.ctx, "POST", "/mcp", body, "")
	r.Header.Set("Accept", "application/json, text/event-stream")
	w := httptest.NewRecorder()
	f.handler().ServeHTTP(w, r)
	reply := decode[clusterTestJSON](t, w.Body.Bytes())
	if w.Code != 200 || reply["error"] != nil || reply["result"] == nil {
		t.Fatalf("MCP response: %d %s", w.Code, w.Body.String())
	}
	return decode[clusterTestJSON](t, reply["result"])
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
		api := decode[struct {
			Paths map[string]map[string]struct {
				Operation string `json:"operationId"`
				Params    []struct {
					Name     string
					Required bool
				} `json:"parameters"`
				Body struct {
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
				!strings.Contains(string(base["pattern"]), "[0-9a-f]{40}") ||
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

type clusterPagingQueries struct {
	ports.TaskQueries
	request  ports.StatusRequest
	evidence ports.EvidenceRequest
}

func (q *clusterPagingQueries) Status(_ context.Context, _ ports.Caller, req ports.StatusRequest) (ports.StatusView, error) {
	q.request = req
	return ports.StatusView{Task: ports.TaskSummary{Task: ports.TaskBinding{ID: req.Target.TaskID}}}, nil
}

func (q *clusterPagingQueries) Evidence(_ context.Context, _ ports.Caller, req ports.EvidenceRequest) (ports.EvidenceView, error) {
	q.evidence = req
	return ports.EvidenceView{Target: ports.TaskBinding{ID: req.Target.TaskID}}, nil
}

func TestClusterQueryPaginatesCommandsAndForwardsReviewSelectors(t *testing.T) {
	q := &clusterPagingQueries{}
	g := gateway.Gateway{Backend: gateway.Backend{Queries: q}}
	c := ports.Caller{Authority: ports.ClusterAuthority, Origin: ports.OriginCLI}
	status := map[string]any{"task_id": string(taskOne), "command_cursor": "12", "command_limit": "3"}
	requireReply(t, g.Call(t.Context(), c, ports.OpStatus, status), "")
	if q.request.Commands.Cursor == nil || *q.request.Commands.Cursor != 12 || q.request.Commands.Limit == nil || *q.request.Commands.Limit != 3 {
		t.Fatalf("paging flags lost: %+v", q.request.Commands)
	}
	status["command_limit"] = "0"
	requireReply(t, g.Call(t.Context(), c, ports.OpStatus, status), ports.ErrUsage)
	status["command_limit"] = "3"
	requireReply(t, g.Call(t.Context(), auth.LocalCaller(), ports.OpStatus, status), ports.ErrUsage)
	args := map[string]any{"task_id": string(taskOne), "child_task_id": string(taskTwo), "section": "reviews", "review_section": "findings", "group_id": "3", "stat": "true"}
	requireReply(t, g.Call(t.Context(), c, ports.OpEvidence, args), "")
	if q.evidence.Target.ChildTaskID == nil || *q.evidence.Target.ChildTaskID != taskTwo ||
		q.evidence.GroupID == nil || *q.evidence.GroupID != 3 || q.evidence.ReviewSection == nil || *q.evidence.ReviewSection != "findings" || !q.evidence.Stat {
		t.Fatalf("review selectors lost: %+v", q.evidence)
	}
}

func TestClusterControllerBundleExamplesAndInlineValidation(t *testing.T) {
	f := newLocal(t)
	file, err := os.ReadFile(filepath.Join("..", "..", "skills", "ato", "templates", "controller-calls.example.json"))
	must(t, err)
	examples := decode[clusterTestJSON](t, file)
	parent := decode[clusterTestJSON](t, examples["parent_task_examples"])
	delete(examples, "parent_task_examples")
	file, err = os.ReadFile(filepath.Join("..", "..", "skills", "ato", "templates", "go-controller-calls.example.json"))
	must(t, err)
	goExamples := decode[clusterTestJSON](t, file)
	ops, err := contract.Operations(false, true)
	must(t, err)
	seen := map[ports.Operation]bool{}
	for _, calls := range []clusterTestJSON{examples, parent, goExamples} {
		for name, args := range calls {
			op := ports.Operation(name)
			seen[op] = true
			if _, err := contract.ValidateArguments(op, args, false); err != nil {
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
	must(t, os.Mkdir(f.repo.Root, 0700))
	git := fixtureGit(t, f)
	git(f.repo.Root, "init", "--object-format=sha1")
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
		} else if len(preview) != 12 || string(preview["timeout_seconds"]) != "null" ||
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

type clusterRetryBackend struct {
	ports.ChildBackend
	stopError    ports.ErrorCode
	stops, reads int
}

func (b *clusterRetryBackend) StopChild(context.Context, ports.ChildExecution) error {
	b.stops++
	if b.stopError != "" {
		return contract.Error(b.stopError, nil)
	}
	return nil
}

func (b *clusterRetryBackend) QueryChild(context.Context, ports.ChildExecution) (ports.ChildReport, error) {
	b.reads++
	return ports.ChildReport{State: "absent"}, nil
}

func TestClusterParentStopNodeErrorsRemainRetryable(t *testing.T) {
	for _, code := range []ports.ErrorCode{ports.ErrNodeUnavailable, ports.ErrForbidden} {
		t.Run(string(code), func(t *testing.T) {
			f := newLocal(t)
			p, before := seedParent(t, f)
			before = updateWorkflowFixture(t, p, before, func(doc map[string]any) {
				doc["status"] = "running"
				doc["nodes"].(map[string]any)["child"].(map[string]any)["state"] = "reserved"
			})
			b := &clusterRetryBackend{stopError: code}
			e := parent.Engine{Authority: p, Backend: b, LocalLeases: p}
			must(t, e.RequestStop(f.ctx, before.Task.ID))
			must(t, e.TickLocal(f.ctx, before.Task.ID))
			after, err := p.Parent(f.ctx, before.Task.ID)
			must(t, err)
			doc := parentCheckpoint(t, after.Children[0].Document)
			if !after.Stop || after.Status != "stopping" || after.Children[0].State != "unknown" || doc["error"] != string(code) || b.stops != 1 || b.reads != 0 {
				t.Fatalf("STOP lost retry witness: %+v / %s, calls=%d/%d", after, after.Children[0].Document, b.stops, b.reads)
			}
			b.stopError = ""
			must(t, e.TickLocal(f.ctx, before.Task.ID))
			after, err = p.Parent(f.ctx, before.Task.ID)
			must(t, err)
			if !after.Stop || after.Status != "stopped" || b.stops != 2 || b.reads != 1 {
				t.Fatalf("STOP was not retried: %+v, calls=%d/%d", after, b.stops, b.reads)
			}
		})
	}
}

func TestClusterReviewPackageFitsByteBudgetAndScrubsPriorEvidence(t *testing.T) {
	f := newLocal(t)
	must(t, os.Mkdir(f.repo.Root, 0700))
	git := fixtureGit(t, f)
	git(f.repo.Root, "init", "--object-format=sha1")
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
	prior := ports.Finding{Evidence: private + wt.Path + "/fixture " + secret + " " + endpoints}
	p := verification.Packages{Git: g, Env: []string{"FIXTURE_API_KEY=" + secret}}
	pkg := ports.ReviewPackage{Binding: ports.ReviewerRequestBinding{Run: ports.RunBinding{Task: binding, RunID: runOne}, Round: 1, Product: product.ID,
		InputSHA: digest, ConfigSHA: cfg.Digest}, Worktree: wt, Contract: spec, Inputs: ports.InputSnapshot{Digest: digest}, Previous: []ports.Finding{prior}}
	req, _, err := p.PrepareReview(f.ctx, pkg)
	must(t, err)
	if len(req.Prompt) >= 128<<10 || !strings.Contains(req.Prompt, "changed_file_list_limited") ||
		!strings.Contains(req.Prompt, "patch_exceeds_inline_budget") || !strings.Contains(req.Prompt, endpoints) ||
		strings.Count(req.Prompt, "[host-path]") != 8 || strings.Contains(req.Prompt, secret) || strings.Contains(req.Prompt, wt.Path) {
		t.Fatalf("unexpected review prompt (%d bytes), changed marker=%v, patch marker=%v, redaction count=%d", len(req.Prompt),
			strings.Contains(req.Prompt, "changed_file_list_limited"), strings.Contains(req.Prompt, "patch_exceeds_inline_budget"), strings.Count(req.Prompt, "[host-path]"))
	}
}
