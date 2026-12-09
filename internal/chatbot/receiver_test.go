package chatbot

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/webhook"
)

const (
	fixtureKey    = "fixture-encrypt-key"
	fixtureToken  = "fixture-verification"
	fixtureTaskID = "task-00000000000000000000000000000001"
	submitPath    = "/api/v1/tasks"
)

const fixtureSpec = `{
  "schema_version": 1, "repo": "demo", "base_ref": "0000000000000000000000000000000000000001",
  "worker_contract": {
    "objective": "Analyze the request", "scope": "Read README.md",
    "authorization": "Read only", "sandbox": "read-only",
    "acceptance": [{"id": "check", "kind": "command", "description": "Read README", "checks": [["cat","README.md"]]}]
  }
}`

const fixtureBearer = "local-webhook-fixture-token"

func sendFixture(handler http.Handler, raw []byte, signed bool) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/webhooks/feishu", bytes.NewReader(raw))
	if signed {
		req.Header = signFixture(raw, time.Now())
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

// Events API 2.0 uses a JSON string in message.content and mention key references
// in the text. These are synthetic IDs using the published receive-event shape.
const messageShape = `{
  "schema": "2.0",
  "header": {
    "event_id": "%s", "event_type": "im.message.receive_v1",
    "create_time": "1760000000000", "token": "", "app_id": "cli_example", "tenant_key": "tenant_example"
  },
  "event": {
    "sender": {"sender_id": {"union_id": "on_example", "open_id": "ou_sender"},
               "sender_type": "user", "tenant_key": "tenant_example"},
    "message": {"message_id": "om_example", "chat_id": "oc_example", "chat_type": "group",
                "message_type": "text", "content": %s%s}
  }
}`

func fixtureEvent(t *testing.T, eventID, text string) string {
	t.Helper()
	content, err := json.Marshal(map[string]string{"text": text})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(string(content))
	if err != nil {
		t.Fatal(err)
	}
	mentions := ""
	if strings.HasPrefix(text, "@_user_1 ") {
		mentions = `,"mentions":[{"key":"@_user_1","id":{"open_id":"ou_bot"},"name":"ATO","tenant_key":"tenant_example"}]`
	}
	return fmt.Sprintf(messageShape, eventID, encoded, mentions)
}

func encryptFixture(t *testing.T, plain string) []byte {
	t.Helper()
	key := sha256.Sum256([]byte(fixtureKey))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		t.Fatal(err)
	}
	iv := bytes.Repeat([]byte{7}, aes.BlockSize)
	pad := aes.BlockSize - len(plain)%aes.BlockSize
	padded := append([]byte(plain), bytes.Repeat([]byte{byte(pad)}, pad)...)
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(padded, padded)
	return []byte(`{"encrypt":"` + base64.StdEncoding.EncodeToString(append(iv, padded...)) + `"}`)
}

func signFixture(raw []byte, at time.Time) http.Header {
	timestamp := fmt.Sprint(at.Unix())
	sum := sha256.Sum256([]byte(timestamp + "fixture-nonce" + fixtureKey + string(raw)))
	h := http.Header{}
	h.Set("X-Lark-Request-Timestamp", timestamp)
	h.Set("X-Lark-Request-Nonce", "fixture-nonce")
	h.Set("X-Lark-Signature", hex.EncodeToString(sum[:]))
	return h
}

func sendConversation(t *testing.T, h http.Handler, id, chat, parent, root, text string) {
	t.Helper()
	plain := strings.NewReplacer("om_example", id, "oc_example", chat, `"message_type":`,
		fmt.Sprintf(`"parent_id":%q,"root_id":%q,"message_type":`, parent, root)).Replace(fixtureEvent(t, "event-"+id, text))
	if got := sendFixture(h, encryptFixture(t, plain), true); got.Code != 200 {
		t.Fatalf("callback %s returned %d", id, got.Code)
	}
}

func stepFixture(t *testing.T, step func(context.Context) (bool, error)) bool {
	t.Helper()
	worked, err := step(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return worked
}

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
	t.Setenv("ATO_WEBHOOK_TEST_TOKEN", fixtureBearer)
	t.Setenv("ATO_WEBHOOK_TEST_KEY", fixtureKey)
	t.Setenv("ATO_WEBHOOK_TEST_VERIFY", fixtureToken)
	t.Setenv("ATO_WEBHOOK_TEST_SECRET", "fixture-app-secret")
	dir := t.TempDir()
	return &receiverFixture{dir: filepath.Join(dir, "state"), file: filepath.Join(dir, "webhook.json")}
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
		Transport: staticTransport(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host != "open.feishu.cn" {
				if f.transport == nil {
					t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
				}
				return f.transport(req)
			}
			rec := httptest.NewRecorder()
			if req.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
				writeJSON(rec, map[string]any{"code": 0, "tenant_access_token": "fixture-tenant-token", "expire": 7200})
				return rec.Result(), nil
			}
			id := strings.TrimSuffix(strings.TrimPrefix(req.URL.Path, "/open-apis/im/v1/messages/"), "/reply")
			var body map[string]string
			var content map[string]string
			if req.Method != http.MethodPost || !strings.HasPrefix(id, "om_") ||
				json.NewDecoder(req.Body).Decode(&body) != nil || json.Unmarshal([]byte(body["content"]), &content) != nil {
				t.Fatalf("unexpected reply request: %s", req.URL)
			}
			f.replies = append(f.replies, fixtureReply{id: id, text: content["text"], key: body["uuid"]})
			replyID := id + "_reply"
			if len(f.replies) > 1 && f.replies[len(f.replies)-2].id == id {
				replyID += "_followup"
			}
			writeJSON(rec, map[string]any{"code": 0, "data": map[string]string{"message_id": replyID}})
			return rec.Result(), nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = receiver.Close() })
	return receiver, bot
}

type staticTransport func(*http.Request) (*http.Response, error)

func (f staticTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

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
