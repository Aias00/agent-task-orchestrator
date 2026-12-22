package chatbot

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/webhook"
	"github.com/Aias00/agent-task-orchestrator/internal/webhook/webhooktest"
)

func TestCleanupUsesDeliveredListAndSkipsChangedHead(t *testing.T) {
	fixture := newReceiverFixture(t)
	h, cfg := fixture.open(t)
	facts := webhook.WorktreeFacts{Repo: "tetherd"}
	for i := 1; i <= 10; i++ {
		id := fmt.Sprintf("task-%032x", i)
		facts.Worktrees = append(facts.Worktrees, webhook.WorktreeFact{Name: id, Branch: "ato/" + id, Head: strings.Repeat("1", 40), Managed: true,
			GitStatus: "clean", Ancestry: "reachable", ATOLedger: "eligible", Locked: i == 1 || i == 10, StorageLock: i == 1})
	}
	var removed []string
	fixture.transport = func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/repositories/tetherd/worktrees" {
			w := httptest.NewRecorder()
			writeJSON(w, fixtureOK(facts))
			return w.Result(), nil
		}
		if r.Method != "POST" || r.Header.Get("Idempotency-Key") == "" {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL)
		}
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/tasks/"), "/cleanup")
		removed = append(removed, id)
		rec := ports.ControlReceipt{Task: ports.TaskBinding{ID: ports.TaskID(id)}, State: ports.EffectApplied}
		w := httptest.NewRecorder()
		w.WriteHeader(http.StatusAccepted)
		writeJSON(w, fixtureOK(rec))
		return w.Result(), nil
	}
	worker := chatWorker{runtime: cfg, host: h.ChatHost(), now: time.Now, inspect: h.ChatHost().WorktreeFacts, decide: func(context.Context, []chatLine) (chatDecision, error) {
		return chatDecision{CleanupList: "tetherd"}, nil
	}}
	webhooktest.SendConversation(t, h, "om_list", "oc_example", "", "", "查看可清理的工作树")
	webhooktest.Step(t, worker.step)
	webhooktest.Step(t, h.Step)
	if len(fixture.replies) != 1 || !strings.Contains(fixture.replies[0].text, "9. "+facts.Worktrees[8].Name) || strings.Contains(fixture.replies[0].text, facts.Worktrees[9].Name) {
		t.Fatal(fixture.replies)
	}
	first := facts.Worktrees[0].Name
	facts.Worktrees[1].Head = strings.Repeat("2", 40)
	facts.Worktrees[0], facts.Worktrees[8] = facts.Worktrees[8], facts.Worktrees[0]
	for range 2 {
		webhooktest.SendConversation(t, h, "om_clear", "oc_example", "om_list_reply", "", "将前8个可以安全清理的清理掉")
		webhooktest.Step(t, worker.step)
		webhooktest.Step(t, h.Step)
	}
	if len(removed) != 7 || removed[0] != first || removed[6] != facts.Worktrees[7].Name || len(fixture.replies) != 2 || strings.Count(fixture.replies[1].text, "已清理") != 7 {
		t.Fatalf("removed %v, replies %v", removed, fixture.replies)
	}
	for _, q := range []string{"前8个可以清理吗", "不要清理前8个", "“清理前8个”是什么意思"} {
		if _, ok := cleanupCount(q); ok {
			t.Fatal(q)
		}
	}
}

func TestSignedChatOperationsDoNotDependOnModel(t *testing.T) {
	fixture := newReceiverFixture(t)
	fixture.operations = true
	h, cfg := fixture.open(t)
	const id = "task-00000000000000000000000000000001"
	writes := 0
	fixture.transport = func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "127.0.0.1:8765" || r.Header.Get("Authorization") != "Bearer "+webhooktest.BearerToken {
			t.Fatal("unexpected destination")
		}
		reply := httptest.NewRecorder()
		switch r.URL.Path {
		case "/api/v1/tasks/" + id:
			writeJSON(reply, fixtureOK(map[string]string{"task_id": id, "repo": "tetherd", "status": "running"}))
		case "/api/v1/tasks/" + id + "/stop":
			if r.Method != http.MethodPost || r.Header.Get("Idempotency-Key") == "" {
				t.Fatal("missing POST key")
			}
			writes++
			writeJSON(reply, fixtureOK(map[string]string{"task_id": id, "state": "applied"}))
		default:
			t.Fatal("unplanned operation", r.URL)
		}
		return reply.Result(), nil
	}
	worker := chatWorker{runtime: cfg, host: h.ChatHost(), now: time.Now}
	for i, prompt := range []string{"ATO 操作", "/ato op stop {\"task_id\":\"" + id + "\"}", "ATO 操作 runtime_drain {\"mode\":\"drain\"}", "ATO 操作 list {\"repo\":\"other\"}", "ATO 操作 submit {\"repo\":\"tetherd\",\"spec\":{}}"} {
		msg := fmt.Sprintf("om_call_%d", i)
		webhooktest.SendConversation(t, h, msg, "oc_example", "", "", prompt)
		webhooktest.Step(t, worker.step)
		webhooktest.SendConversation(t, h, msg, "oc_example", "", "", prompt)
		webhooktest.Step(t, worker.step)
		var code string
		for _, row := range statusFixture(t, fixture.dir) {
			if row.MessageID == msg {
				code = row.Outcome
				break
			}
		}
		if code != []string{"operations_help", "operation_receipt", "operation_personal", "operation_repo", "operation_arguments"}[i] {
			t.Fatal(i, code)
		}
	}
	if writes != 1 {
		t.Fatal(writes)
	}
}
