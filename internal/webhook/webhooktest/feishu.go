// Package webhooktest provides reusable Feishu fixtures for tests.
package webhooktest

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
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	EncryptKey        = "fixture-encrypt-key"
	VerificationToken = "fixture-verification"
	BearerToken       = "local-webhook-fixture-token"
	TaskID            = "task-00000000000000000000000000000001"
)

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

func Event(t *testing.T, eventID, text string) string {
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

func Encrypt(t *testing.T, plain string) []byte {
	t.Helper()
	key := sha256.Sum256([]byte(EncryptKey))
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

var signCounter atomic.Uint64

func SignNonce(raw []byte, at time.Time, nonce string) http.Header {
	timestamp := fmt.Sprint(at.Unix())
	sum := sha256.Sum256([]byte(timestamp + nonce + EncryptKey + string(raw)))
	h := http.Header{}
	h.Set("X-Lark-Request-Timestamp", timestamp)
	h.Set("X-Lark-Request-Nonce", nonce)
	h.Set("X-Lark-Signature", hex.EncodeToString(sum[:]))
	return h
}

func Sign(raw []byte, at time.Time) http.Header {
	return SignNonce(raw, at, fmt.Sprintf("fixture-nonce-%d", signCounter.Add(1)))
}

func Send(handler http.Handler, raw []byte, signed bool) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/webhooks/feishu", bytes.NewReader(raw))
	if signed {
		req.Header = Sign(raw, time.Now())
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func SendConversation(t *testing.T, h http.Handler, id, chat, parent, root, text string) {
	t.Helper()
	plain := strings.NewReplacer("om_example", id, "oc_example", chat, `"message_type":`,
		fmt.Sprintf(`"parent_id":%q,"root_id":%q,"message_type":`, parent, root)).Replace(Event(t, "event-"+id, text))
	if got := Send(h, Encrypt(t, plain), true); got.Code != 200 {
		t.Fatalf("callback %s returned %d", id, got.Code)
	}
}

func Step(t *testing.T, step func(context.Context) (bool, error)) bool {
	t.Helper()
	worked, err := step(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return worked
}

type Transport func(*http.Request) (*http.Response, error)

func (f Transport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func ReceiverPaths(t *testing.T) (state, config string) {
	t.Helper()
	t.Setenv("ATO_WEBHOOK_TEST_TOKEN", BearerToken)
	t.Setenv("ATO_WEBHOOK_TEST_KEY", EncryptKey)
	t.Setenv("ATO_WEBHOOK_TEST_VERIFY", VerificationToken)
	t.Setenv("ATO_WEBHOOK_TEST_SECRET", "fixture-app-secret")
	dir := t.TempDir()
	return filepath.Join(dir, "state"), filepath.Join(dir, "webhook.json")
}

type Reply struct {
	ID, Text, Key string
}

func ReplyTransport(t *testing.T, fallback Transport, capture func(Reply) string) Transport {
	t.Helper()
	return func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "open.feishu.cn" {
			if fallback == nil {
				t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
			}
			return fallback(req)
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
		replyID := capture(Reply{ID: id, Text: content["text"], Key: body["uuid"]})
		_ = json.NewEncoder(rec).Encode(map[string]any{"code": 0, "data": map[string]string{"message_id": replyID}})
		return rec.Result(), nil
	}
}
