package webhook

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type staticTransport func(*http.Request) (*http.Response, error)

func (f staticTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestFeishuReplyWireContract(t *testing.T) {
	const appSecret = "fixture-app-secret"
	var calls int
	client := directClient(time.Second, time.Second)
	client.Transport = staticTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Scheme != "https" || r.URL.Host != "open.feishu.cn" || r.Method != http.MethodPost ||
			r.Header.Get("Content-Type") != "application/json" || r.GetBody != nil {
			t.Fatalf("unsafe or incorrect provider request: %s %s", r.Method, r.URL)
		}
		if _, ok := r.Context().Deadline(); !ok {
			t.Fatal("missing provider request deadline")
		}
		defer r.Body.Close()
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		switch calls {
		case 1:
			if r.URL.Path != "/open-apis/auth/v3/tenant_access_token/internal" || r.Header.Get("Authorization") != "" ||
				len(body) != 2 || body["app_id"] != "cli_example" || body["app_secret"] != appSecret {
				t.Fatal("incorrect tenant token exchange")
			}
			writeJSON(w, map[string]any{"code": 0, "tenant_access_token": "fixture-tenant-token", "expire": 7200})
		case 2, 3:
			var content map[string]string
			if r.URL.Path != "/open-apis/im/v1/messages/om_example/reply" || r.Header.Get("Authorization") != "Bearer fixture-tenant-token" ||
				len(body) != 3 || body["msg_type"] != "text" || body["uuid"] != strings.Repeat("a", 32) ||
				json.Unmarshal([]byte(body["content"]), &content) != nil || content["text"] != "任务已受理" {
				t.Fatal("incorrect Feishu reply body or destination")
			}
			if calls == 3 {
				w.Header().Set("Location", "https://other.example.invalid/collect")
				w.WriteHeader(http.StatusTemporaryRedirect)
			} else {
				writeJSON(w, map[string]any{"code": 0, "data": map[string]string{"message_id": "om_receipt", "chat_id": "oc_example"}})
			}
		default:
			t.Fatal("unexpected provider request")
		}
		response := w.Result()
		response.Request = r
		return response, nil
	})
	f := feishuReplies{app: "cli_example", secret: appSecret, client: client}
	r := replyIntent{message: message{app: "cli_example", id: "om_example", chat: "oc_example"},
		key: webhookKeyPrefix + strings.Repeat("a", 64), text: "任务已受理"}
	if id, state := f.send(context.Background(), r); id != "om_receipt" || state != "sent" {
		t.Fatalf("valid Feishu reply not confirmed: %q, %q", id, state)
	}
	if id, state := f.send(context.Background(), r); id != "" || state != uncertain || calls != 3 {
		t.Fatalf("redirect was not treated as uncertain: %q, %q, %d calls", id, state, calls)
	}
}
