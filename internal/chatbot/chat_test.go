package chatbot

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/webhook"
)

func TestCodexProviderUsesWebhookModel(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".codex")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	const config = `model = "cli-model"
model_provider = "fixture"
[model_providers.fixture]
base_url = "https://inference.example.invalid/v1"
wire_api = "responses"
experimental_bearer_token = "fixture-token"
`
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	chat := chatConfig{CodexProvider: "fixture", BaseURL: "https://inference.example.invalid", Model: "webhook-model"}
	settings, err := compileChat(&chat, true)
	if err != nil {
		t.Fatal(err)
	}
	model := newChatModel(settings)
	model.client.Transport = staticTransport(func(r *http.Request) (*http.Response, error) {
		var body struct{ Model string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body.Model != chat.Model || r.URL.String() != chat.BaseURL+"/v1/responses" || r.Header.Get("Authorization") != "Bearer fixture-token" {
			t.Fatal("unexpected Responses model, destination, or credential")
		}
		w := httptest.NewRecorder()
		w.Header().Set("Content-Type", "application/json")
		w.WriteString(`{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"{\"reply\":\"ok\"}"}]}]}`)
		return w.Result(), nil
	})
	result, err := model.decide(t.Context(), []chatLine{{Role: "system", Content: "test"}, {Role: "user", Content: "hello"}})
	if err != nil || result.Reply != "ok" {
		t.Fatalf("unexpected response: %+v, %v", result, err)
	}
	chat.BaseURL = "https://other.example.invalid"
	if _, err := compileChat(&chat, true); err == nil {
		t.Fatal("accepted a different provider origin")
	}
}

func modelFixture(t *testing.T, cfg *chatSettings, fn func([]chatLine) string) chatModel {
	t.Helper()
	m := newChatModel(cfg)
	m.client.Transport = staticTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodPost || r.URL.String() != "https://inference.example.invalid/v1/chat/completions" ||
			r.Header.Get("Authorization") != "Bearer fixture-model-key" {
			t.Fatalf("inference destination or credentials changed: %s", r.URL)
		}
		var req struct {
			Messages []chatLine
			Model    string
			Tools    json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Model != "fixture" || len(req.Tools) != 0 {
			t.Fatalf("invalid tool-free inference request: %v", err)
		}
		answer := fn(req.Messages)
		w := httptest.NewRecorder()
		writeJSON(w, map[string]any{"choices": []any{map[string]any{
			"finish_reason": "stop", "message": map[string]string{"role": "assistant", "content": answer},
		}}})
		return w.Result(), nil
	})
	return m
}

func TestFeishuQuestionGetsWorktreeEvidenceAndKeepsScopedContext(t *testing.T) {
	fixture := newReceiverFixture(t)
	h, cfg := fixture.open(t)
	const question = "检查一下 tetherd 的工作树，哪些可以清理"
	const response = "候选是 clean-one、clean-two、clean-three。locked-one 有锁，先保留。"
	sendConversation(t, h, "om_question", "oc_example", "", "", question)
	sendConversation(t, h, "om_question", "oc_example", "", "", question)

	inferences, inspections := 0, 0
	model := modelFixture(t, cfg.chat, func(lines []chatLine) string {
		inferences++
		last := lines[len(lines)-1].Content
		switch inferences {
		case 1:
			if last != question {
				t.Fatal(last)
			}
			return `{"inspect":"tetherd"}`
		case 2:
			if !strings.Contains(last, `"name":"locked-one"`) || !strings.Contains(last, `"reference":"refs/remotes/origin/HEAD"`) {
				t.Fatalf("model was not given the observed data: %s", last)
			}
			raw, _ := json.Marshal(map[string]string{"reply": response})
			return string(raw)
		case 3:
			if len(lines) != 4 || lines[1].Content != question || lines[2].Content != response || last != "那这三个呢" {
				t.Fatalf("missing original turn after restart: %+v", lines)
			}
			return `{"reply":"这三个是清理候选，需要现场复核。"}`
		default:
			if len(lines) != 2 || last != "你好" {
				t.Fatalf("foreign conversation inherited context: %+v", lines)
			}
			return `{"reply":"你好！"}`
		}
	})
	fixture.transport = func(r *http.Request) (*http.Response, error) {
		inspections++
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/repositories/tetherd/worktrees" ||
			r.Header.Get("Authorization") != "Bearer "+fixtureBearer {
			t.Fatalf("unexpected ATO call: %s %s", r.Method, r.URL)
		}
		w := httptest.NewRecorder()
		writeJSON(w, fixtureOK(webhook.WorktreeFacts{Repo: "tetherd", Reference: "refs/remotes/origin/HEAD",
			Worktrees: []webhook.WorktreeFact{
				{Name: "clean-one", GitStatus: "clean", Ancestry: "reachable"},
				{Name: "clean-two", GitStatus: "clean", Ancestry: "reachable"},
				{Name: "clean-three", GitStatus: "clean", Ancestry: "reachable"},
				{Name: "locked-one", Locked: true, GitStatus: "clean", Ancestry: "reachable"},
			}}))
		return w.Result(), nil
	}
	chat := chatWorker{runtime: cfg, host: h.ChatHost(), decide: model.decide, inspect: h.ChatHost().WorktreeFacts, now: time.Now}
	if !stepFixture(t, chat.step) || !stepFixture(t, h.Step) || inspections != 1 ||
		len(fixture.replies) != 1 || fixture.replies[0].id != "om_question" || fixture.replies[0].text != response {
		t.Fatalf("wrong evidence or original reply: %+v", fixture.replies)
	}
	assertNoTask(t, fixture.dir)
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	h, cfg = fixture.open(t)
	chat.runtime, chat.host = cfg, h.ChatHost()
	chat.inspect = h.ChatHost().WorktreeFacts
	sendConversation(t, h, "om_question", "oc_example", "", "", question)
	if stepFixture(t, chat.step) || stepFixture(t, h.Step) {
		t.Fatal("restart replayed an answered question")
	}
	sendConversation(t, h, "om_follow", "oc_example", "", "", "那这三个呢")
	if !stepFixture(t, chat.step) || !stepFixture(t, h.Step) {
		t.Fatal("unquoted follow-up was ignored")
	}
	for i, change := range [][2]string{
		{"ou_sender", "ou_other"}, {"oc_example", "oc_other"}, {"tenant_example", "tenant_other"}, {quotedGroup, quotedPrivate},
	} {
		id := "om_greeting_" + string(rune('a'+i))
		raw := strings.NewReplacer("om_example", id, change[0], change[1]).Replace(fixtureEvent(t, id, "你好"))
		if got := sendFixture(h, encryptFixture(t, raw), true); got.Code != http.StatusOK || !stepFixture(t, chat.step) {
			t.Fatalf("an authorized greeting was not admitted: %d", got.Code)
		}
	}
	if inferences != 7 || inspections != 1 {
		t.Fatalf("unexpected calls: %d model, %d evidence", inferences, inspections)
	}
}

const (
	quotedGroup   = `"chat_type": "group"`
	quotedPrivate = `"chat_type": "p2p"`
)

func TestFeishuActionUsesFrozenTemplateAndRepliesWithFinalSummary(t *testing.T) {
	fixture := newReceiverFixture(t)
	h, cfg := fixture.open(t)
	sendConversation(t, h, "om_action", "oc_example", "", "", "替我整理 tetherd 的 README，按模板执行。")
	model := modelFixture(t, cfg.chat, func([]chatLine) string {
		return `{"action":{"repo":"tetherd","request":"整理 README 内容"}}`
	})
	var requestKey string
	fixture.transport = func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == submitPath:
			requestKey = r.Header.Get("Idempotency-Key")
			if !contract.ValidFeishuResultKey(requestKey) {
				t.Fatal("submission has no stable Feishu result binding")
			}
			var body struct {
				Repo string `json:"repo"`
				Spec struct {
					Base     string                                                    `json:"base_ref"`
					Contract struct{ Scope, Authorization, Sandbox, Objective string } `json:"worker_contract"`
				} `json:"spec"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Repo != "tetherd" ||
				body.Spec.Base != "0000000000000000000000000000000000000001" ||
				body.Spec.Contract.Scope != "Read README.md" || body.Spec.Contract.Authorization != "Read only" ||
				body.Spec.Contract.Sandbox != "read-only" || !strings.Contains(body.Spec.Contract.Objective, "整理 README 内容") {
				t.Fatalf("action altered the frozen authority: %+v, %v", body, err)
			}
			w.WriteHeader(http.StatusAccepted)
			writeJSON(w, fixtureOK(map[string]any{"task_id": fixtureTaskID}))
		case r.Method == http.MethodGet && r.URL.Path == submitPath+"/"+fixtureTaskID && r.URL.Query().Get("result_key") == requestKey:
			writeJSON(w, fixtureOK(map[string]any{"repo": "tetherd", "task_id": fixtureTaskID, "status": "completed",
				"final_summary": "提取了三条启动条件。", "worker_trace": "this must never be sent"}))
		default:
			t.Fatalf("unexpected task call: %s %s", r.Method, r.URL)
		}
		return w.Result(), nil
	}
	now := func() time.Time { return time.Now().Add(time.Minute) }
	chat := chatWorker{runtime: cfg, host: h.ChatHost(), decide: model.decide, now: now}
	if !stepFixture(t, chat.step) || !stepFixture(t, h.Step) {
		t.Fatal("explicit natural request failed to submit")
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	h, cfg = fixture.open(t)
	chat.runtime, chat.host = cfg, h.ChatHost()
	if !stepFixture(t, chat.stepCompletion) || !stepFixture(t, h.Step) {
		t.Fatal("completion was not delivered")
	}
	replies := fixture.replies
	if len(replies) != 2 || replies[0].id != "om_action" || replies[1].id != "om_action" || replies[0].key == replies[1].key ||
		!strings.Contains(replies[1].text, "提取了三条启动条件。") || strings.Contains(replies[1].text, "worker_trace") {
		t.Fatalf("completed action did not deliver the approved field once: %+v", replies)
	}
	if stepFixture(t, chat.stepCompletion) || stepFixture(t, h.Step) {
		t.Fatal("delivered completion was replayed")
	}
}

func TestBaseVersionQueuedHandoffChecksFrozenPlacement(t *testing.T) {
	for _, tc := range []struct {
		name, node, state, outcome string
		wantPosts                  int
	}{
		{"unchanged node", "node-a", "submitted", "", 1},
		{"changed node", "node-b", "rejected", "route_changed", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newReceiverFixture(t)
			fixture.tenant, fixture.node, fixture.legacyScope = true, "node-a", true
			var posts int
			fixture.transport = func(req *http.Request) (*http.Response, error) {
				posts++
				var body struct{ Repo, Node string }
				if req.Method != http.MethodPost || req.URL.Path != submitPath ||
					!contract.ValidFeishuResultKey(req.Header.Get("Idempotency-Key")) ||
					json.NewDecoder(req.Body).Decode(&body) != nil || body.Repo != "demo" || body.Node != "node-a" {
					t.Fatalf("unexpected handoff request: %s %s, %+v", req.Method, req.URL, body)
				}
				w := httptest.NewRecorder()
				w.WriteHeader(http.StatusAccepted)
				writeJSON(w, fixtureOK(map[string]string{"task_id": fixtureTaskID}))
				return w.Result(), nil
			}
			ctx := t.Context()
			h, bot := fixture.open(t)
			const messageID = "om_legacy_handoff"
			sendConversation(t, h, messageID, "oc_example", "", "", "替我整理 README")
			host := h.ChatHost()
			turn, err := host.NextTurn(ctx)
			if err != nil || turn.ID != messageID || turn.Scope == bot.chatScope(turn.ChatMessage, host.Routes(turn.ChatMessage)) {
				t.Fatalf("missing turn under the base scope: %+v %v", turn, err)
			}
			if err := host.HandoffTask(ctx, turn.Key, "demo", "整理 README", "", "等待 ATO 受理", time.Now()); err != nil {
				t.Fatal(err)
			}
			if err := h.Close(); err != nil {
				t.Fatal(err)
			}

			fixture.legacyScope, fixture.node = false, tc.node
			h, _ = fixture.open(t)
			if !stepFixture(t, h.Step) || stepFixture(t, h.Step) {
				t.Fatal("handoff did not settle exactly once")
			}
			rows := statusFixture(t, fixture.dir)
			if len(rows) != 1 || rows[0].State != tc.state || tc.outcome != "" && rows[0].Outcome != tc.outcome || posts != tc.wantPosts {
				t.Fatalf("handoff state %+v, POSTs %d", rows, posts)
			}
			if len(fixture.replies) != tc.wantPosts || tc.wantPosts == 1 &&
				(fixture.replies[0].id != messageID || !strings.Contains(fixture.replies[0].text, fixtureTaskID)) {
				t.Fatalf("unexpected handoff receipts: %+v", fixture.replies)
			}
		})
	}
}

func TestBaseVersionCompletionWatchSurvivesUnchangedPlacement(t *testing.T) {
	for _, tc := range []struct {
		name, node string
		wantReply  bool
	}{
		{"unchanged node", "node-a", true},
		{"changed node", "node-b", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newReceiverFixture(t)
			fixture.tenant, fixture.node, fixture.legacyScope = true, "node-a", true
			var requestKey string
			var polls int
			fixture.transport = func(req *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				switch {
				case req.Method == http.MethodPost && req.URL.Path == submitPath:
					requestKey = req.Header.Get("Idempotency-Key")
					var body struct{ Node string }
					if json.NewDecoder(req.Body).Decode(&body) != nil || body.Node != "node-a" || !contract.ValidFeishuResultKey(requestKey) {
						t.Fatalf("missing frozen placement or result binding: %+v", body)
					}
					w.WriteHeader(http.StatusAccepted)
					writeJSON(w, fixtureOK(map[string]string{"task_id": fixtureTaskID}))
				case req.Method == http.MethodGet && req.URL.Path == submitPath+"/"+fixtureTaskID && req.URL.Query().Get("result_key") == requestKey:
					polls++
					writeJSON(w, fixtureOK(map[string]string{"task_id": fixtureTaskID, "repo": "demo", "status": "completed", "final_summary": "fixture completion"}))
				default:
					t.Fatalf("unexpected completion fixture call: %s %s", req.Method, req.URL)
				}
				return w.Result(), nil
			}
			h, _ := fixture.open(t)
			sendConversation(t, h, "om_legacy_node", "oc_example", "", "", "/ato run synthetic work")
			if !stepFixture(t, h.Step) || len(fixture.replies) != 1 {
				t.Fatal("base-version submission did not reply")
			}
			if err := h.Close(); err != nil {
				t.Fatal(err)
			}

			fixture.legacyScope, fixture.node = false, tc.node
			h, bot := fixture.open(t)
			host := h.ChatHost()
			watch, err := host.DueCompletion(t.Context(), time.Now())
			if err != nil || watch.Key == "" || watch.Scope == "" || watch.Scope == bot.chatScope(watch.ChatMessage, host.Routes(watch.ChatMessage)) {
				t.Fatalf("missing watch under the base scope: %+v %v", watch, err)
			}
			worker := chatWorker{runtime: bot, host: host, now: time.Now}
			if !stepFixture(t, worker.stepCompletion) {
				t.Fatal("pending watch was not settled after upgrade")
			}
			delivered := stepFixture(t, h.Step)
			if tc.wantReply {
				if !delivered || polls != 1 || len(fixture.replies) != 2 || fixture.replies[1].id != "om_legacy_node" ||
					!strings.Contains(fixture.replies[1].text, "fixture completion") {
					t.Fatalf("legacy watch did not deliver once to its source: %d polls, replies %+v", polls, fixture.replies)
				}
			} else if delivered || polls != 0 || len(fixture.replies) != 1 {
				t.Fatalf("changed placement disclosed completion: %d polls, replies %+v", polls, fixture.replies)
			}
			if stepFixture(t, worker.stepCompletion) || stepFixture(t, h.Step) {
				t.Fatal("settled legacy watch was replayed")
			}
		})
	}
}

func TestEvidenceTurnCannotBecomeAction(t *testing.T) {
	fixture := newReceiverFixture(t)
	h, cfg := fixture.open(t)
	sendConversation(t, h, "om_bad", "oc_example", "", "", "检查一下其他工程的工作树")
	model := modelFixture(t, cfg.chat, func(lines []chatLine) string {
		if len(lines) == 2 {
			return `{"inspect":"ungranted"}`
		}
		if !strings.Contains(lines[len(lines)-1].Content, `"worktree_facts":null`) {
			t.Fatal("ungranted evidence wasn't denied")
		}
		return `{"action":{"repo":"tetherd","request":"修改文件"}}`
	})
	chat := chatWorker{runtime: cfg, host: h.ChatHost(), decide: model.decide, now: time.Now,
		inspect: func(context.Context, string, string) (webhook.WorktreeFacts, bool) {
			t.Fatal("sent an ungranted alias to ATO")
			return webhook.WorktreeFacts{}, false
		}}
	if !stepFixture(t, chat.step) {
		t.Fatal("question not processed")
	}
	assertNoTask(t, fixture.dir)
	sendConversation(t, h, "om_legacy", "oc_example", "", "", "/ato run --repo tetherd 总结 README")
	fixture.transport = func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodPost || r.URL.Path != submitPath || !contract.ValidFeishuResultKey(r.Header.Get("Idempotency-Key")) {
			t.Fatalf("unexpected explicit submission: %s %s", r.Method, r.URL)
		}
		w := httptest.NewRecorder()
		w.WriteHeader(http.StatusAccepted)
		writeJSON(w, fixtureOK(map[string]string{"task_id": fixtureTaskID}))
		return w.Result(), nil
	}
	if stepFixture(t, chat.step) || !stepFixture(t, h.Step) || !stepFixture(t, h.Step) {
		t.Fatal("explicit command failed to use the core submission queue")
	}
	watch, err := h.ChatHost().DueCompletion(t.Context(), time.Now())
	if err != nil || watch.ID != "om_legacy" || watch.Scope == "" {
		t.Fatalf("explicit submission lost its completion watch: %+v, %v", watch, err)
	}
}

func assertNoTask(t *testing.T, dir string) {
	t.Helper()
	for _, row := range statusFixture(t, dir) {
		if row.Kind == "" && row.State == "pending" {
			t.Fatalf("a question queued an ATO task: %+v", row)
		}
	}
}
