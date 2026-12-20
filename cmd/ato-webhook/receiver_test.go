package main

import (
	"encoding/json"
	"net/http"
	"os"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/chatbot"
	"github.com/Aias00/agent-task-orchestrator/internal/webhook"
	"github.com/Aias00/agent-task-orchestrator/internal/webhook/webhooktest"
)

const ()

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
	dir, file string
	transport staticTransport
	replies   []string
}

func newReceiverFixture(t *testing.T, transport staticTransport) *receiverFixture {
	t.Helper()
	dir, file := webhooktest.ReceiverPaths(t)
	return &receiverFixture{dir: dir, file: file, transport: transport}
}

func (f *receiverFixture) open(t *testing.T) *webhook.Receiver {
	t.Helper()
	return f.openWithChat(t, chatbot.New)
}

func (f *receiverFixture) openWithChat(t *testing.T, chat webhook.ChatFactory) *webhook.Receiver {
	t.Helper()
	feishu := map[string]any{
		"tenant_key": "tenant_example", "app_id": "cli_example", "bot_open_id": "ou_bot",
		"encrypt_key_env": "ATO_WEBHOOK_TEST_KEY", "verification_token_env": "ATO_WEBHOOK_TEST_VERIFY",
		"app_secret_env": "ATO_WEBHOOK_TEST_SECRET", "accept_group_text": true,
	}
	r := map[string]any{"repo": "demo", "sender_open_ids": []string{"ou_sender"}, "spec": json.RawMessage(fixtureSpec)}
	raw, err := json.Marshal(map[string]any{
		"feishu": feishu, "state_dir": f.dir, "ato_url": "http://127.0.0.1:8765",
		"ato_token_env": "ATO_WEBHOOK_TEST_TOKEN", "task_web_url": "https://fixture.example.invalid",
		"routes": map[string]any{"oc_example": r, "oc_other": r}, "direct_routes": []any{r},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.file, raw, 0600); err != nil {
		t.Fatal(err)
	}
	h, err := webhook.OpenReceiver(t.Context(), f.file, webhook.ServeOptions{Chat: chat, Transport: webhooktest.ReplyTransport(t, func(req *http.Request) (*http.Response, error) {
		if f.transport == nil {
			t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
		}
		return f.transport(req)
	}, func(reply webhooktest.Reply) string {
		f.replies = append(f.replies, reply.Text)
		return reply.ID + "_reply"
	})})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h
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
