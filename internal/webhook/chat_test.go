package webhook

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

func chatFixture(t *testing.T) settings {
	t.Helper()
	t.Setenv("ATO_HOME", t.TempDir())
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("ATO_MODEL_TOKEN_TEST", "fixture-model-key")
	model, err := compileChat(&chatConfig{
		BaseURL: "https://inference.example.invalid", TokenEnv: "ATO_MODEL_TOKEN_TEST",
		Model: "fixture", WorktreeRepos: []string{"tetherd"}, AllowActions: true,
	}, "fixture-app-secret")
	if err != nil {
		t.Fatal(err)
	}
	spec := strings.ReplaceAll(fixtureSpec, "demo", "tetherd")
	r, err := compileTaskRoute(routeConfig{Repo: "tetherd", Spec: json.RawMessage(spec)}, true)
	if err != nil {
		t.Fatal(err)
	}
	cfg := settings{feishu: fixtureFeishu(), feishuSecret: "fixture-app-secret", chat: model,
		token: fixtureBearer, endpoint: "http://127.0.0.1:8765" + submitPath, openGroup: projectGroup{"tetherd": r}}
	cfg.feishu.tenant = ""
	cfg.feishu.openPrivate, cfg.feishu.openChats, cfg.feishu.acceptGroupText = true, true, true
	return cfg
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
	ctx := context.Background()
	cfg := chatFixture(t)
	dir := filepath.Join(t.TempDir(), "state")
	db := openFixtureStore(t, dir, cfg.endpoint)
	h := newIngress(db, cfg)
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
	ato := newSubmitter(cfg.endpoint, cfg.token)
	ato.client.Transport = staticTransport(func(r *http.Request) (*http.Response, error) {
		inspections++
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/repositories/tetherd/worktrees" ||
			r.Header.Get("Authorization") != "Bearer "+fixtureBearer {
			t.Fatalf("unexpected ATO call: %s %s", r.Method, r.URL)
		}
		w := httptest.NewRecorder()
		writeJSON(w, envelope.OK(gitops.WorktreeFacts{Repo: "tetherd", Reference: "refs/remotes/origin/HEAD",
			Worktrees: []gitops.WorktreeFact{
				{Name: "clean-one", GitStatus: "clean", Ancestry: "reachable"},
				{Name: "clean-two", GitStatus: "clean", Ancestry: "reachable"},
				{Name: "clean-three", GitStatus: "clean", Ancestry: "reachable"},
				{Name: "locked-one", Locked: true, GitStatus: "clean", Ancestry: "reachable"},
			}}))
		return w.Result(), nil
	})
	chat := chatWorker{store: db, cfg: cfg, ato: ato, decide: model.decide, inspect: ato.worktreeFacts, now: time.Now}
	var replies []replyIntent
	messaging := conversationWorker{store: db, cfg: cfg, now: time.Now, send: func(_ context.Context, r replyIntent) (string, string) {
		replies = append(replies, r)
		return r.id + "_reply", "sent"
	}}
	if !stepFixture(t, chat.step) || !stepFixture(t, messaging.step) || inspections != 1 ||
		len(replies) != 1 || replies[0].id != "om_question" || replies[0].text != response {
		t.Fatalf("wrong evidence or original reply: %+v", replies)
	}
	if j, err := db.due(ctx, time.Now()); err != nil || j.key != "" {
		t.Fatalf("a question queued an ATO task: %+v, %v", j, err)
	}
	if err := db.close(); err != nil {
		t.Fatal(err)
	}
	db = openFixtureStore(t, dir, cfg.endpoint)
	chat.store, messaging.store = db, db
	h = newIngress(db, cfg)
	sendConversation(t, h, "om_question", "oc_example", "", "", question)
	if stepFixture(t, chat.step) || stepFixture(t, messaging.step) {
		t.Fatal("restart replayed an answered question")
	}
	sendConversation(t, h, "om_follow", "oc_example", "", "", "那这三个呢")
	if !stepFixture(t, chat.step) || !stepFixture(t, messaging.step) {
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
	cfg := chatFixture(t)
	dir := filepath.Join(t.TempDir(), "state")
	db := openFixtureStore(t, dir, cfg.endpoint)
	h := newIngress(db, cfg)
	sendConversation(t, h, "om_action", "oc_example", "", "", "替我整理 tetherd 的 README，按模板执行。")
	model := modelFixture(t, cfg.chat, func([]chatLine) string {
		return `{"action":{"repo":"tetherd","request":"整理 README 内容"}}`
	})
	var requestKey string
	ato := newSubmitter(cfg.endpoint, cfg.token)
	ato.client.Transport = staticTransport(func(r *http.Request) (*http.Response, error) {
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
			writeJSON(w, envelope.OK(map[string]any{"task_id": fixtureTaskID}))
		case r.Method == http.MethodGet && r.URL.Path == submitPath+"/"+fixtureTaskID && r.URL.Query().Get("result_key") == requestKey:
			writeJSON(w, envelope.OK(map[string]any{"repo": "tetherd", "task_id": fixtureTaskID, "status": "completed",
				"final_summary": "提取了三条启动条件。", "worker_trace": "this must never be sent"}))
		default:
			t.Fatalf("unexpected task call: %s %s", r.Method, r.URL)
		}
		return w.Result(), nil
	})
	now := func() time.Time { return time.Now().Add(time.Minute) }
	chat := chatWorker{store: db, cfg: cfg, ato: ato, decide: model.decide, now: now}
	var replies []replyIntent
	msg := conversationWorker{store: db, cfg: cfg, now: now, send: func(_ context.Context, r replyIntent) (string, string) {
		replies = append(replies, r)
		return r.id + "_reply_" + string(rune('a'+len(replies))), "sent"
	}}
	submit := worker{db, ato.submit, now}
	if !stepFixture(t, chat.step) || !stepFixture(t, submit.step) || !stepFixture(t, msg.step) {
		t.Fatal("explicit natural request failed to submit")
	}
	if err := db.close(); err != nil {
		t.Fatal(err)
	}
	db = openFixtureStore(t, dir, cfg.endpoint)
	chat.store, msg.store = db, db
	if !stepFixture(t, chat.stepCompletion) || !stepFixture(t, msg.step) ||
		len(replies) != 2 || replies[0].id != "om_action" || replies[1].id != "om_action" || replies[0].key == replies[1].key ||
		!strings.Contains(replies[1].text, "提取了三条启动条件。") || strings.Contains(replies[1].text, "worker_trace") {
		t.Fatalf("completed action did not deliver the approved field once: %+v", replies)
	}
	if stepFixture(t, chat.stepCompletion) || stepFixture(t, msg.step) {
		t.Fatal("delivered completion was replayed")
	}
}

func TestEvidenceTurnCannotBecomeAction(t *testing.T) {
	cfg := chatFixture(t)
	db := openFixtureStore(t, filepath.Join(t.TempDir(), "state"), cfg.endpoint)
	h := newIngress(db, cfg)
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
	chat := chatWorker{store: db, cfg: cfg, decide: model.decide, now: time.Now,
		inspect: func(context.Context, string) (gitops.WorktreeFacts, bool) {
			t.Fatal("sent an ungranted alias to ATO")
			return gitops.WorktreeFacts{}, false
		}}
	if !stepFixture(t, chat.step) {
		t.Fatal("question not processed")
	}
	j, err := db.due(context.Background(), time.Now())
	if err != nil || j.key != "" {
		t.Fatalf("an evidence turn became a task: %+v, %v", j, err)
	}
	sendConversation(t, h, "om_legacy", "oc_example", "", "", "/ato run --repo tetherd 总结 README")
	j, err = db.due(context.Background(), time.Now())
	if err != nil || j.key == "" || j.natural || j.chatScope == "" {
		t.Fatalf("explicit command failed to keep its submission and completion path: %+v, %v", j, err)
	}
}
