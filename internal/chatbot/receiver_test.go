package chatbot

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/webhook"
	"github.com/Aias00/agent-task-orchestrator/internal/webhook/webhooktest"
)

const (
	submitPath = "/api/v1/tasks"
)

const fixtureSpec = `{
  "schema_version": 1, "repo": "demo", "base_ref": "0000000000000000000000000000000000000001",
  "worker_contract": {
    "objective": "Analyze the request", "scope": "Read README.md",
    "authorization": "Read only", "sandbox": "read-only",
    "acceptance": [{"id": "check", "kind": "command", "description": "Read README", "checks": [["cat","README.md"]]}]
  }
}`

// Events API 2.0 uses a JSON string in message.content and mention key references
// in the text. These are synthetic IDs using the published receive-event shape.

type receiverFixture struct {
	dir         string
	file        string
	tenant      bool
	outbox      bool
	operations  bool
	project     ports.ProjectID
	node        string
	taskIDs     []string
	legacyScope bool
	transport   func(*http.Request) (*http.Response, error)
	replies     []fixtureReply
}

type fixtureReply struct{ id, text, key string }

type legacyScopeRuntime struct{ *runtime }

func (r legacyScopeRuntime) Scope(m webhook.ChatMessage, routes webhook.ChatRoutes) (string, error) {
	for alias, route := range routes {
		route.Node = ""
		route.TaskIDs = nil
		routes[alias] = route
	}
	return r.runtime.Scope(m, routes)
}

func (r legacyScopeRuntime) Admit(ctx context.Context, host webhook.ChatHost, m webhook.ChatMessage, routes webhook.ChatRoutes, now time.Time) (bool, error) {
	scope, err := r.Scope(m, routes)
	if err != nil {
		return false, err
	}
	return host.AdmitTurn(ctx, webhook.ChatTurnAdmission{Scope: scope, FollowSince: now.Add(-chatHistoryAge)})
}

func newReceiverFixture(t *testing.T) *receiverFixture {
	t.Helper()
	t.Setenv("ATO_HOME", t.TempDir())
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("ATO_MODEL_TOKEN_TEST", "fixture-model-key")
	dir, file := webhooktest.ReceiverPaths(t)
	return &receiverFixture{dir: dir, file: file}
}

func (f *receiverFixture) open(t *testing.T) (*webhook.Receiver, *runtime) {
	t.Helper()
	feishu := map[string]any{
		"app_id": "cli_example", "bot_open_id": "ou_bot", "encrypt_key_env": "ATO_WEBHOOK_TEST_KEY",
		"verification_token_env": "ATO_WEBHOOK_TEST_VERIFY", "app_secret_env": "ATO_WEBHOOK_TEST_SECRET",
		"accept_group_text": true, "notification_outbox": f.outbox,
	}
	cfg := map[string]any{"feishu": feishu, "state_dir": f.dir,
		"ato_url": "http://127.0.0.1:8765", "ato_token_env": "ATO_WEBHOOK_TEST_TOKEN",
		"task_web_url": "https://fixture.example.invalid",
	}
	if f.tenant {
		feishu["tenant_key"] = "tenant_example"
		r := map[string]any{"repo": "demo", "sender_open_ids": []string{"ou_sender"}, "spec": json.RawMessage(fixtureSpec)}
		if f.project != "" {
			r["project_id"] = f.project
		}
		if f.node != "" {
			r["node"] = f.node
		}
		if len(f.taskIDs) != 0 {
			r["task_ids"] = f.taskIDs
		}
		cfg["routes"] = map[string]any{"oc_example": r, "oc_other": r}
		cfg["direct_routes"] = []any{r}
	} else {
		feishu["allow_unlisted_group_chats"] = true
		spec := json.RawMessage(strings.ReplaceAll(fixtureSpec, "demo", "tetherd"))
		cfg["project_groups"] = map[string]any{"fixture": map[string]any{"allow_any_sender": true, "projects": map[string]any{"tetherd": spec}}}
	}
	cfg["conversation"] = chatConfig{BaseURL: "https://inference.example.invalid", TokenEnv: "ATO_MODEL_TOKEN_TEST",
		Model: "fixture", WorktreeRepos: []string{"tetherd"}, AllowActions: true, ATOOperations: f.operations,
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.file, raw, 0600); err != nil {
		t.Fatal(err)
	}
	var bot *runtime
	receiver, err := webhook.OpenReceiver(t.Context(), f.file, webhook.ServeOptions{
		Chat: func(config webhook.ChatConfig) (webhook.ChatRuntime, error) {
			ext, err := New(config)
			if err == nil {
				bot = ext.(*runtime)
				if f.legacyScope {
					return legacyScopeRuntime{bot}, nil
				}
			}
			return ext, err
		},
		Transport: webhooktest.ReplyTransport(t, func(req *http.Request) (*http.Response, error) {
			if f.transport == nil {
				t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
			}
			return f.transport(req)
		}, func(reply webhooktest.Reply) string {
			f.replies = append(f.replies, fixtureReply{id: reply.ID, text: reply.Text, key: reply.Key})
			replyID := reply.ID + "_reply"
			if len(f.replies) > 1 && f.replies[len(f.replies)-2].id == reply.ID {
				replyID += "_followup"
			}
			return replyID
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = receiver.Close() })
	return receiver, bot
}

type staticTransport = webhooktest.Transport

func statusFixture(t *testing.T, dir string) []webhook.Status {
	t.Helper()
	rows, err := webhook.ReadStatus(t.Context(), dir, "")
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func fixtureOK[T any](data T) ports.Envelope[T] {
	return ports.Envelope[T]{SchemaVersion: ports.EnvelopeVersion, OK: true, Data: &data}
}

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}
