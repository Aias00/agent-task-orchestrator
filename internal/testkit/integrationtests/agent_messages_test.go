package integrationtests

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/provider"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

// Use the batch adapter all the way to its subprocess boundary. Only the
// model response is synthetic. Git, review packaging, checks and SQLite
// settlement run through the ordinary executor.
func agentFixture(t *testing.T, r *reviewRegression, reply func(ports.ExecRequest, string, json.RawMessage) string) {
	t.Helper()
	binary := filepath.Join(r.root, "codex-json-fixture")
	must(t, os.WriteFile(binary, []byte("#!/bin/sh\nexit 1\n"), 0700))
	a := provider.Adapter{
		Config: provider.Config{AgentProtocolVersion: ports.AgentProtocolV2, Executables: map[ports.ProviderKind]string{ports.ProviderCodex: binary}, Env: []string{"PATH=/usr/bin:/bin", "HOME=" + r.root}},
		Exec: fixtureExec(func(_ context.Context, req ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
			if req.Role == ports.ProcessProbe {
				return fixtureCodexBatchHelp(), nil
			}
			var msg struct {
				Version int
				Type    string
				Payload json.RawMessage
			}
			must(t, json.Unmarshal(req.Stdin, &msg))
			if msg.Version != 2 || len(msg.Payload) == 0 {
				t.Fatalf("invalid v2 prompt %s", req.Stdin)
			}
			schemaIndex, output := slices.Index(req.Argv, "--output-schema"), slices.Index(req.Argv, "-o")
			if schemaIndex < 0 || output < 0 {
				t.Fatal("missing schema or result file")
			}
			schema, err := os.ReadFile(req.Argv[schemaIndex+1])
			must(t, err)
			body := reply(req, msg.Type, msg.Payload)
			var result struct{ Type string }
			must(t, json.Unmarshal([]byte(body), &result))
			if !strings.Contains(string(schema), result.Type) {
				t.Fatal("unexpected result schema")
			}
			must(t, os.WriteFile(req.Argv[output+1], []byte(body), 0600))
			return ports.ProcessResult{Code: platform.OK, ExitCode: pointer(0), Cleanup: ports.ProcessExited}, nil
		}),
	}
	r.engine.Workers[ports.ProviderCodex], r.engine.Reviewers[ports.ProviderCodex] = a, a
}

const agentDone = `{"version":2,"type":"worker.result","payload":{"self_checks":[{"criterion_id":"fixture","outcome":"passed"}],"status":"completed","summary":"已完成","acceptance_suggestions":[]}}`

func TestAgentMessagesRepairAndReview(t *testing.T) {
	requireGitIntegration(t)
	r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "codex"}, "max_review_rounds": 2}, nil)
	reviews, workers := 0, 0
	agentFixture(t, r, func(req ports.ExecRequest, kind string, body json.RawMessage) string {
		switch kind {
		case "worker.dispatch":
			workers++
			var p struct {
				Contract json.RawMessage
				Repair   struct {
					Items []struct {
						ItemID string `json:"item_id"`
						Target *ports.RepairTarget
					}
					First []json.RawMessage `json:"first_review"`
				}
			}
			must(t, json.Unmarshal(body, &p))
			if !strings.Contains(string(p.Contract), "fixture-check") {
				t.Fatal("missing frozen criteria")
			}
			must(t, os.WriteFile(filepath.Join(req.Directory, "app.py"), []byte(strings.Repeat("# changed\n", workers)), 0600))
			if workers == 1 {
				return agentDone
			}
			if len(p.Repair.Items) != 3 || p.Repair.Items[0].ItemID != "R1:1" || p.Repair.Items[0].Target == nil || p.Repair.Items[0].Target.Operation != "handle" || len(p.Repair.First) != 1 || !strings.Contains(string(p.Repair.First[0]), `"criterion_id":"fixture"`) {
				t.Fatalf("missing structured repair %s", body)
			}
			return `{"version":2,"type":"worker.result","payload":{"self_checks":[{"criterion_id":"fixture","outcome":"passed"}],"status":"completed","summary":"done","acceptance_suggestions":[],"repair_checks":[
                {"item_id":"R1:1","verified":true,"target":{"file":"app.py","operation":"handle"},"path":"app.py","lines":"L1","observation":"空输入 | 正确拒绝"},
                {"item_id":"R1:original","verified":true,"target":null,"path":"app.py","lines":"L1","observation":"original verified"},
                {"item_id":"R1:variant","verified":true,"target":null,"path":"app.py","lines":"L2","observation":"variant verified"}]}}`
		case "review.request":
			reviews++
			var p struct {
				Context struct {
					Criteria []json.RawMessage
					Evidence struct {
						Files []json.RawMessage `json:"changed_files"`
					}
					Checks []ports.WorkerRepairCheck `json:"worker_checks"`
					Schema json.RawMessage           `json:"result_schema"`
				}
				Error string          `json:"validation_error"`
				Draft json.RawMessage `json:"rejected_draft"`
			}
			must(t, json.Unmarshal(body, &p))
			if len(p.Context.Criteria) != 1 || len(p.Context.Evidence.Files) == 0 || !json.Valid(p.Context.Schema) {
				t.Fatal("review context lost criteria, diff or schema")
			}
			const start = `{"version":2,"type":"review.verdict","payload":{"residual_risks":[],"summary":"review",`
			const passed = `"assessments":{"requirements":{"conclusion":"pass","summary":"ok"},"code_quality":{"conclusion":"pass","summary":"ok"},"missing_evidence":[]},"verdict":"approve","findings":[],`
			if reviews == 1 {
				return start + passed + `"checked_items":[]}}`
			}
			if reviews == 2 {
				if p.Error == "" || !strings.Contains(string(p.Draft), "review.verdict") {
					t.Fatal("correction lost the structured draft")
				}
				return start + `"assessments":{"requirements":{"conclusion":"fail","summary":"failed"},"code_quality":{"conclusion":"pass","summary":"ok"},"missing_evidence":[]},"verdict":"request_changes",
                    "findings":[{"id":"R1","severity":"blocker","category":"correctness","file":"app.py","lines":"L1","title":"empty","evidence":"observed failure","required_fix":{"items":[{"condition":"empty","file":"app.py","operation":"handle","expected":"reject"}],"original":"empty","variant":"absent"}}],
                    "checked_items":[{"criterion_id":"fixture","rule":"handle inputs","original":[{"outcome":"fail","item_id":"R1:1","observation":"accepted"}],"variants":[{"outcome":"pass","condition":"absent","path":"app.py","observation":"rejected"}]}]}}`
			}
			if len(p.Context.Checks) != 3 || p.Context.Checks[0].Target == nil || p.Error != "" {
				t.Fatalf("lost repair checks or failed recheck %s", p.Error)
			}
			return start + passed + `"checked_items":[{"finding_id":"R1","disposition":"resolved","results":[{"item_id":"R1:1","outcome":"pass","observation":"correct","exception_id":null}],"original":"fixed","variant":"still passes"}]}}`
		}
		t.Fatalf("unexpected %s", kind)
		return ""
	})
	r.run(t, "completed", "")
	if workers != 2 || reviews != 3 {
		t.Fatalf("workers=%d reviews=%d", workers, reviews)
	}
}

func TestAgentMessagesQuestionAndResume(t *testing.T) {
	requireGitIntegration(t)
	r := newReviewRegression(t, nil, nil)
	calls := 0
	agentFixture(t, r, func(req ports.ExecRequest, _ string, body json.RawMessage) string {
		calls++
		if calls == 1 {
			return `{"version":2,"type":"worker.result","payload":{"self_checks":[],"status":"needs_input","summary":"这里不是问题","gaps":[{"id":"style","category":"other","reason":"unknown","subject":{"kind":"task","ref":"style"},"evidence":[],"suggested_action":"provide_input"}],"question":{"gap_id":"style","text":"选择缩进","prompt":{"version":1,"mode":"single_choice","options":[{"id":"spaces","label":"空格"}],"allow_free_text":false}}}}`
		}
		var p struct {
			Answers []struct {
				QuestionID string `json:"question_id"`
				Answer     struct {
					Kind     string
					Selected []string
					Note     string
				}
			}
		}
		must(t, json.Unmarshal(body, &p))
		if len(p.Answers) != 1 || p.Answers[0].QuestionID == "" || p.Answers[0].Answer.Kind != "selection" || !slices.Equal(p.Answers[0].Answer.Selected, []string{"spaces"}) || p.Answers[0].Answer.Note != "四个" {
			t.Fatalf("lost selected answer: %+v", p)
		}
		must(t, os.WriteFile(filepath.Join(req.Directory, "app.py"), []byte("# spaces\n"), 0600))
		return agentDone
	})
	must(t, r.engine.Execute(r.ctx, r.prep))
	q, err := r.store.Questions(r.ctx, pointer(taskOne), pointer("open"))
	must(t, err)
	if len(q) != 1 || q[0].Text != "选择缩进" || q[0].Clarification == nil {
		t.Fatalf("question %+v", q)
	}
	got, err := r.store.WorkerBlocker(r.ctx, taskOne, r.prep.RunID)
	must(t, err)
	if got == nil || got.Details.Version != 2 || len(got.Details.Gaps) != 1 || got.Details.Gaps[0].ID != "style" || got.Details.QuestionGapID != "style" {
		t.Fatalf("gap %+v", got)
	}
	status := r.gw.Call(r.ctx, auth.LocalCaller(), ports.OpStatus, map[string]any{"task_id": string(taskOne)})
	requireReply(t, status, "")
	view := decode[struct {
		Blocker *ports.WorkerBlockerReceipt `json:"worker_blocker"`
	}](t, status.Data)
	if view.Blocker == nil || view.Blocker.Details.QuestionGapID != "style" {
		t.Fatalf("gap not available via status: %+v", view.Blocker)
	}
	mutation := ports.Mutation{Target: ports.TaskTarget{TaskID: taskOne}}
	_, err = r.app.Answer(r.ctx, auth.LocalCaller(), ports.AnswerRequest{Mutation: mutation, QuestionID: q[0].ID, Answer: `{"selected":["spaces"],"note":"四个"}`})
	must(t, err)
	retryPrepareKind(t, r, ports.RunResume)
	r.run(t, "completed", "")
	if calls != 2 {
		t.Fatal("unexpected worker replay")
	}
}
