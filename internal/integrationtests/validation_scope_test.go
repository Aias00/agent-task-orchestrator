package integrationtests

import (
	"bytes"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestValidationScopeDispatch(t *testing.T) {
	t.Run("parent_preview", func(t *testing.T) {
		f := newLocal(t)
		authority := workflowService(t, f)
		spec := decode[map[string]any](t, []byte(workflowServiceSpec))
		parent := spec["worker_contract"].(map[string]any)
		parent["validation_scope"] = "full"
		focused := spec["children"].([]any)[0].(map[string]any)
		first := focused["worker_contract"].(map[string]any)
		first["validation_scope"] = "focused"
		checks := [][]string{{"pnpm", "test", "--", "name with spaces"}}
		first["acceptance"] = []map[string]any{{"id": "fixture", "kind": "command", "description": "fixture check", "checks": checks}}
		spec["children"] = []any{focused, map[string]any{"child_key": "second", "depends_on": []string{}, "worker_contract": map[string]any{
			"objective": "second", "scope": "fixture", "authorization": "fixture", "acceptance": parent["acceptance"],
		}}}
		h := f.handler()
		args := map[string]any{"repo": "demo", "spec": spec}
		doc, err := json.Marshal(spec)
		must(t, err)
		rest := replyFrom(t, h, request(f.ctx, "POST", "/api/v1/validate", submitBody(t, doc), ""))
		mcp := workflowMCP(t, f, h, "ato_validate", args)
		requireReply(t, rest, "")
		requireReply(t, mcp, "")
		if !bytes.Equal(rest.Data, mcp.Data) {
			t.Fatalf("REST and MCP previews differ: %s, %s", rest.Data, mcp.Data)
		}
		type validation struct {
			ChildKey   string                `json:"child_key"`
			Scope      ports.ValidationScope `json:"validation_scope"`
			Acceptance []struct {
				ID     string
				Checks [][]string
			}
		}
		preview := decode[struct {
			validation
			Children []validation
		}](t, rest.Data)
		if preview.Scope != ports.ValidationFull || len(preview.Acceptance) != 1 || preview.Acceptance[0].ID != "inspect" ||
			len(preview.Children) != 2 || preview.Children[0].ChildKey != "first" || preview.Children[0].Scope != ports.ValidationFocused ||
			len(preview.Children[0].Acceptance) != 1 || !reflect.DeepEqual(preview.Children[0].Acceptance[0].Checks, checks) ||
			preview.Children[1].ChildKey != "second" || preview.Children[1].Scope != "" || len(preview.Children[1].Acceptance) != 1 {
			t.Fatalf("unexpected validation plan: %s", rest.Data)
		}

		first["validation_scope"] = "automatic"
		requireReply(t, workflowMCP(t, f, h, "ato_submit", map[string]any{"repo": "demo", "spec": spec, "request_id": "bad-validation-scope"}), ports.ErrInvalidSpec)
		ids, err := authority.LocalParentIDs(f.ctx)
		must(t, err)
		if len(ids) != 0 {
			t.Fatalf("validation or invalid submit admitted tasks: %v", ids)
		}
	})

	t.Run("frozen_child_worker_and_final_checks", func(t *testing.T) {
		f := newGitGraph(t, 1, "test -f child.txt", graphChild{name: "child", validationScope: ports.ValidationFull})
		adapter := fixtureWorkerFunc(func(req ports.WorkerRequest) ports.WorkerResult {
			if req.Dispatch.Run.Task.Kind != ports.ChildTask || !strings.Contains(req.Prompt, `"validation_scope":"full"`) ||
				!strings.Contains(req.Prompt, "Worker validation scope is full.") {
				t.Fatalf("actual child dispatch lost validation scope: %s", req.Prompt)
			}
			result, err := f.worker.RunWorker(f.ctx, req)
			must(t, err)
			return result
		})
		fixtureExecutorFields(f.executor).Workers[ports.ProviderCodex] = adapter
		start := f.tick(t)
		if len(f.launched) != 1 || start.Definition.Children[0].Spec.Contract.ValidationScope != ports.ValidationFull {
			t.Fatalf("frozen child was not launched: %+v", f.launched)
		}
		must(t, f.executor.Execute(f.ctx, f.launched[0]))
		f.tick(t)
		if len(f.launched) != 2 || !f.launched[1].VerificationOnly {
			t.Fatalf("expected independent final verification: %+v", f.launched)
		}
		must(t, f.executor.Execute(f.ctx, f.launched[1]))
		done := f.tick(t)
		if done.Status != "completed" || !slices.Equal(f.worker.calls, []string{"child"}) {
			t.Fatalf("expected a completed workflow with one worker: %s, %v", done.Status, f.worker.calls)
		}
		for _, run := range f.launched {
			receipts, err := f.store.CurrentChecks(f.ctx, run.Task.ID, &run.RunID)
			must(t, err)
			if len(receipts) != 1 || receipts[0].State != "passed" || receipts[0].Proof.Source != ports.ProofHostCheck {
				t.Fatalf("missing host receipt for %s: %+v", run.Task.Kind, receipts)
			}
		}
	})

	t.Run("resume_and_retry_preserve_explicit_full_host_command", func(t *testing.T) {
		checks := [][]string{{"fixture-check", "name with spaces"}, {"go", "test", "-race", "./..."}}
		r := newReviewRegression(t, nil, nil, func(worker map[string]any) {
			worker["validation_scope"] = "focused"
			worker["acceptance"] = []map[string]any{{"id": "fixture", "kind": "command", "description": "fixture check", "checks": checks}}
		})
		frozen := r.prep.Frozen
		var firstDispatch ports.DispatchIntent
		edit := r.onWorker
		r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
			if !strings.Contains(req.Prompt, `"validation_scope":"focused"`) || !strings.Contains(req.Prompt, `["go","test","-race","./..."]`) {
				t.Fatalf("worker prompt changed the frozen validation plan: %s", req.Prompt)
			}
			if r.workerCalls == 1 {
				firstDispatch = req.Dispatch
				return ports.WorkerResult{Reported: true, Status: ports.WorkerBlocked}
			}
			if req.Dispatch.SpecSHA != frozen.Digest || req.Dispatch.ContractViewSHA != firstDispatch.ContractViewSHA ||
				req.Dispatch.CriteriaSHA != firstDispatch.CriteriaSHA || !strings.Contains(req.Prompt, "ATO handoff") {
				t.Fatalf("resume or retry changed frozen dispatch metadata: %+v", req.Dispatch)
			}
			return edit(req)
		}
		var hostCommands [][]string
		r.onCheck = func(req ports.ExecRequest) int {
			hostCommands = append(hostCommands, req.Argv)
			if req.Role != ports.ProcessCheck || r.prep.Worktree == nil || req.Directory != r.prep.Worktree.Path {
				t.Fatalf("unexpected host execution: %+v", req)
			}
			if len(hostCommands) == 2 {
				return 1 // The declared full suite fails once, forcing a verification retry.
			}
			return 0
		}
		r.run(t, "blocked", "WORKER_BLOCKED")
		retryPrepareKind(t, r, ports.RunResume)
		row := r.run(t, "completed", "")
		if row.Spec.Digest != frozen.Digest || !bytes.Equal(row.Spec.Document, frozen.Document) ||
			row.Spec.Contract.ValidationScope != ports.ValidationFocused {
			t.Fatalf("SQLite reload lost the frozen scope: %+v", row.Spec)
		}
		if r.workerCalls != 3 || !reflect.DeepEqual(hostCommands, slices.Concat(checks, checks)) {
			t.Fatalf("expected two ordered host rounds after resume: workers=%d commands=%v", r.workerCalls, hostCommands)
		}
		receipts, err := r.store.CurrentChecks(r.ctx, taskOne, &r.prep.RunID)
		must(t, err)
		if len(receipts) != 1 || receipts[0].State != "passed" || receipts[0].Proof.Source != ports.ProofHostCheck ||
			len(receipts[0].Invocations) != len(checks) || !slices.Equal(receipts[0].Invocations[1].Argv, checks[1]) {
			t.Fatalf("independent host evidence lost explicit full suite: %+v", receipts)
		}
	})
}
