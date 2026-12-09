package main

import (
	"bytes"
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

	"github.com/Aias00/agent-task-orchestrator/internal/chatbot"
	"github.com/Aias00/agent-task-orchestrator/internal/webhook"
)

const (
	fixtureKey    = "fixture-encrypt-key"
	fixtureToken  = "fixture-verification"
	fixtureTaskID = "task-00000000000000000000000000000001"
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

func sendFixture(handler http.Handler, raw []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/webhooks/feishu", bytes.NewReader(raw))
	req.Header = signFixture(raw, time.Now())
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
                "message_type": "text", "content": %s}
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
	return fmt.Sprintf(messageShape, eventID, encoded)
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
	if got := sendFixture(h, encryptFixture(t, plain)); got.Code != 200 {
		t.Fatalf("callback %s returned %d", id, got.Code)
	}
}

type receiverFixture struct {
	dir, file string
	transport staticTransport
	replies   []string
}

func newReceiverFixture(t *testing.T, transport staticTransport) *receiverFixture {
	t.Helper()
	t.Setenv("ATO_WEBHOOK_TEST_TOKEN", fixtureBearer)
	t.Setenv("ATO_WEBHOOK_TEST_KEY", fixtureKey)
	t.Setenv("ATO_WEBHOOK_TEST_VERIFY", fixtureToken)
	t.Setenv("ATO_WEBHOOK_TEST_SECRET", "fixture-app-secret")
	dir := t.TempDir()
	return &receiverFixture{dir: filepath.Join(dir, "state"), file: filepath.Join(dir, "webhook.json"), transport: transport}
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
	h, err := webhook.OpenReceiver(t.Context(), f.file, webhook.ServeOptions{Chat: chat, Transport: staticTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "open.feishu.cn" {
			return f.transport(req)
		}
		rec := httptest.NewRecorder()
		if req.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
			_ = json.NewEncoder(rec).Encode(map[string]any{"code": 0, "tenant_access_token": "fixture-tenant-token", "expire": 7200})
			return rec.Result(), nil
		}
		id := strings.TrimSuffix(strings.TrimPrefix(req.URL.Path, "/open-apis/im/v1/messages/"), "/reply")
		var body, content map[string]string
		if req.Method != http.MethodPost || !strings.HasPrefix(id, "om_") ||
			json.NewDecoder(req.Body).Decode(&body) != nil || json.Unmarshal([]byte(body["content"]), &content) != nil {
			t.Fatalf("unexpected reply request: %s", req.URL)
		}
		f.replies = append(f.replies, content["text"])
		_ = json.NewEncoder(rec).Encode(map[string]any{"code": 0, "data": map[string]string{"message_id": id + "_reply"}})
		return rec.Result(), nil
	})})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h
}

type staticTransport func(*http.Request) (*http.Response, error)

func (f staticTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func statusFixture(t *testing.T, dir string) []webhook.Status {
	t.Helper()
	rows, err := webhook.ReadStatus(t.Context(), dir, "")
	if err != nil {
		t.Fatal(err)
	}
	return rows
}
