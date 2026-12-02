package webhook

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

func TestCleanupUsesDeliveredListAndSkipsChangedHead(t *testing.T) {
	cfg := chatFixture(t)
	db := openFixtureStore(t, filepath.Join(t.TempDir(), "state"), cfg.endpoint)
	defer db.close()
	h := newIngress(db, cfg)
	facts := gitops.WorktreeFacts{Repo: "tetherd"}
	for i := 1; i <= 9; i++ {
		id := fmt.Sprintf("task-%032x", i)
		facts.Worktrees = append(facts.Worktrees, gitops.WorktreeFact{Name: id, Branch: "ato/" + id, Head: strings.Repeat("1", 40), Managed: true, GitStatus: "clean", Ancestry: "reachable", ATOLedger: "eligible"})
	}
	var removed []string
	ato := newSubmitter(cfg.endpoint, cfg.token)
	ato.client.Transport = staticTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != "POST" || r.Header.Get("Idempotency-Key") == "" {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL)
		}
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/tasks/"), "/cleanup")
		removed = append(removed, id)
		rec := ports.ControlReceipt{Task: ports.TaskBinding{ID: ports.TaskID(id)}, State: ports.EffectApplied}
		w := httptest.NewRecorder()
		writeJSON(w, envelope.OK(rec))
		return w.Result(), nil
	})
	worker := chatWorker{store: db, cfg: cfg, ato: ato, now: time.Now, inspect: func(context.Context, string) (gitops.WorktreeFacts, bool) { return facts, true }, decide: func(context.Context, []chatLine) (chatDecision, error) {
		return chatDecision{CleanupList: "tetherd"}, nil
	}}
	var replies []string
	messaging := conversationWorker{store: db, cfg: cfg, ato: ato, now: time.Now, send: func(_ context.Context, r replyIntent) (string, string) {
		replies = append(replies, r.text)
		return r.id + "_reply", "sent"
	}}
	sendConversation(t, h, "om_list", "oc_example", "", "", "查看可清理的工作树")
	stepFixture(t, worker.step)
	stepFixture(t, messaging.step)
	if len(replies) != 1 || !strings.Contains(replies[0], "9. "+facts.Worktrees[8].Name) {
		t.Fatal(replies)
	}
	first := facts.Worktrees[0].Name
	facts.Worktrees[1].Head = strings.Repeat("2", 40)
	facts.Worktrees[0], facts.Worktrees[8] = facts.Worktrees[8], facts.Worktrees[0]
	for range 2 {
		sendConversation(t, h, "om_clear", "oc_example", "om_list_reply", "", "将前8个可以安全清理的清理掉")
		stepFixture(t, worker.step)
		stepFixture(t, messaging.step)
	}
	if len(removed) != 7 || removed[0] != first || removed[6] != facts.Worktrees[7].Name || len(replies) != 2 || strings.Count(replies[1], "已清理") != 7 {
		t.Fatalf("removed %v, replies %v", removed, replies)
	}
	for _, q := range []string{"前8个可以清理吗", "不要清理前8个", "“清理前8个”是什么意思"} {
		if _, ok := cleanupCount(q); ok {
			t.Fatal(q)
		}
	}
}
