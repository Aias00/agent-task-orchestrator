package webhook

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	rest "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
	"github.com/Aias00/agent-task-orchestrator/internal/webhook/webhooktest"
)

func followupSettings(t *testing.T) settings {
	cfg := conversationSettings(t)
	cfg.feishu.acceptGroupText = true
	cfg.endpoint = "http://127.0.0.1:8765" + submitPath
	cfg.token = webhooktest.BearerToken
	cfg.taskWebURL = "https://fixture.example.invalid"
	return cfg
}

func postAssociation(t *testing.T, h http.Handler, token string, req associationRequest, status int) association {
	t.Helper()
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, associationPath, strings.NewReader(string(raw)))
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != status {
		t.Fatalf("association %s status %d, want %d: %s", req.Action, w.Code, status, w.Body)
	}
	var receipt association
	if status == http.StatusOK && json.Unmarshal(w.Body.Bytes(), &receipt) != nil {
		t.Fatalf("bad association receipt %s", w.Body)
	}
	return receipt
}

func TestFeishuAuthorizedFollowupOutbox(t *testing.T) {
	f := webhooktest.NewFollowup(t)
	const basePath = "/cluster"
	f.Handler = (&rest.Service{ConfigSource: f.Config.Current, Gateway: f.Core.Gateway, BasePath: basePath,
		Ops: catalog.ServerOperations(ports.LocalAuthority, false)}).NewHandler()
	dir := filepath.Join(t.TempDir(), "state")
	t.Setenv("OUTBOX_ATO_TOKEN", webhooktest.BearerToken)
	t.Setenv("OUTBOX_ENCRYPT_KEY", webhooktest.EncryptKey)
	t.Setenv("OUTBOX_VERIFY_TOKEN", webhooktest.VerificationToken)
	t.Setenv("OUTBOX_APP_SECRET", "fixture-app-secret")
	cfg, err := compileSettings(config{StateDir: dir, ATOTokenEnv: "OUTBOX_ATO_TOKEN",
		ATOURL: "http://127.0.0.1:8765" + basePath + "/", TaskWebURL: "https://fixture.example.invalid" + basePath,
		Feishu: feishuConfig{TenantKey: "tenant_example", AppID: "cli_example", BotOpenID: "ou_bot", NotificationOutbox: true,
			EncryptKeyEnv: "OUTBOX_ENCRYPT_KEY", VerificationTokenEnv: "OUTBOX_VERIFY_TOKEN", AppSecretEnv: "OUTBOX_APP_SECRET"},
		Routes: map[string]routeConfig{"oc_example": {SenderOpenIDs: []string{"ou_sender"}, Repo: "demo", Spec: json.RawMessage(fixtureSpec)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	db := openFixtureStore(t, dir, cfg.endpoint)
	ato := newSubmitter(cfg.endpoint, cfg.token)
	ato.client.Transport = staticTransport(f.RoundTrip)
	q, err := f.Core.Local.OpenQuestion(t.Context(), ports.Question{TaskID: webhooktest.TaskID, Kind: "question", Text: "FIXTURE_PRIVATE_QUESTION"}, nil)
	if err != nil || q.Occurrence == nil {
		t.Fatalf("open question: %+v %v", q, err)
	}
	subscribe := func(requestID string) ports.NotificationRoute {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"task_id": webhooktest.TaskID, "channel": "feishu", "target": webhooktest.ChatTarget, "events": []string{"question", "stopped"}})
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765"+basePath+routeAPI, strings.NewReader(string(body)))
		r.Header.Set("Authorization", "Bearer "+webhooktest.BearerToken)
		r.Header.Set("Idempotency-Key", requestID)
		result := httptest.NewRecorder()
		f.Handler.ServeHTTP(result, r)
		var reply ports.Envelope[ports.NotificationRoute]
		if err := json.Unmarshal(result.Body.Bytes(), &reply); err != nil || result.Code != 200 && result.Code != 404 {
			t.Fatalf("bad route receipt %d: %s", result.Code, result.Body)
		}
		if reply.Data != nil {
			return *reply.Data
		}
		return ports.NotificationRoute{}
	}
	if subscribe("no-notify-permission").ID != "" {
		t.Fatal("followup enrollment granted a subscription")
	}
	enrolled := f.Config.Current()
	for _, name := range []ports.PrincipalID{"owner", "receiver"} {
		p := enrolled.Principals[name]
		p.NotificationTargets = map[ports.NotificationChannel][]string{ports.ChannelFeishu: {webhooktest.ChatTarget}}
		enrolled.Principals[name] = p
	}
	f.Config.Swap(enrolled)
	route := subscribe("explicit-question-subscribe")
	if route.ID == "" {
		t.Fatal("explicit subscription failed")
	}

	var sent int
	var ambiguous bool
	var lastText string
	feishu := &feishuReplies{app: cfg.feishu.app, secret: "test-secret", client: &http.Client{Transport: staticTransport(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		switch r.URL.Path {
		case "/open-apis/auth/v3/tenant_access_token/internal":
			writeJSON(w, map[string]any{"code": 0, "tenant_access_token": "fixture-tenant-token", "expire": 3600})
		case "/open-apis/im/v1/messages":
			sent++
			var body map[string]string
			var content map[string]string
			if r.Header.Get("Authorization") != "Bearer fixture-tenant-token" || r.URL.Query().Get("receive_id_type") != "chat_id" ||
				json.NewDecoder(r.Body).Decode(&body) != nil || json.Unmarshal([]byte(body["content"]), &content) != nil ||
				body["receive_id"] != "oc_example" || len(body["uuid"]) != 32 {
				t.Fatalf("invalid provider send %s %+v", r.URL, body)
			}
			lastText = content["text"]
			if ambiguous {
				return nil, errors.New("mock provider lost response after receiving the request")
			}
			writeJSON(w, map[string]any{"code": 0, "data": map[string]string{"message_id": fmt.Sprintf("om_notice_%d", sent), "chat_id": "oc_example"}})
		default:
			t.Fatalf("unexpected Feishu path %s", r.URL.Path)
		}
		return w.Result(), nil
	})}}
	w := feishuNoticeWorker{store: db, cfg: cfg, ato: ato, client: feishu}
	poll := func() {
		t.Helper()
		if err := w.poll(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	var interrupted bool
	ato.client.Transport = staticTransport(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/confirm") && !interrupted {
			interrupted = true
			return nil, errors.New("mock lost confirm call")
		}
		return f.RoundTrip(r)
	})
	poll()
	if sent != 1 || !interrupted || !strings.Contains(lastText, "https://fixture.example.invalid/cluster/workbench/board?") ||
		!strings.Contains(lastText, q.Occurrence.ID) || strings.Contains(lastText, "FIXTURE_PRIVATE") {
		t.Fatalf("wrong question delivery: sends=%d text=%s", sent, lastText)
	}
	reopen := func() {
		t.Helper()
		if err := db.close(); err != nil {
			t.Fatal(err)
		}
		db = openFixtureStore(t, dir, cfg.endpoint)
		w.store = db
	}
	reopen()
	poll()
	poll()
	var deliveryState string
	if err := db.db.QueryRow("SELECT state FROM feishu_notice_receipts WHERE route_id=?", route.ID).Scan(&deliveryState); err != nil ||
		deliveryState != "sent" || sent != 1 {
		t.Fatalf("confirmation did not recover without a second send: %s %d %v", deliveryState, sent, err)
	}

	answer := func(q ports.Question) {
		t.Helper()
		_, err := f.Core.Local.RecordAnswer(t.Context(), q.TaskID, ports.AnswerRequest{
			QuestionID: q.ID, OccurrenceID: q.Occurrence.ID, Answer: "fixture answer",
			Actor: ports.Caller{Principal: "owner", Origin: ports.OriginREST},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	answer(q)
	q, err = f.Core.Local.OpenQuestion(t.Context(), ports.Question{TaskID: webhooktest.TaskID, Kind: "question", Text: "second synthetic question"}, nil)
	if err != nil || q.Occurrence == nil {
		t.Fatalf("open second question: %+v %v", q, err)
	}
	ato.client.Transport = staticTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Query().Get("attempt_id") != "" {
			answer(q)
		}
		return f.RoundTrip(r)
	})
	poll()
	if sent != 1 {
		t.Fatalf("stale occurrence was sent after Begin: %d", sent)
	}
	ato.client.Transport = staticTransport(f.RoundTrip)
	stop := ports.StopRequest{TaskID: webhooktest.TaskID}
	if _, err := f.Core.Local.RequestStop(t.Context(), stop); err != nil {
		t.Fatal(err)
	}
	if err := f.Core.Local.SettleStop(t.Context(), stop, ports.ProcessAbsent); err != nil {
		t.Fatal(err)
	}
	ambiguous = true
	poll()
	reopen()
	poll()
	if sent != 2 || !strings.Contains(lastText, "已停止") {
		t.Fatalf("ambiguous delivery retried: sends=%d text=%s", sent, lastText)
	}
	if err := db.db.QueryRow("SELECT state FROM feishu_notice_receipts WHERE kind='stopped'").Scan(&deliveryState); err != nil ||
		deliveryState != uncertain {
		t.Fatalf("missing uncertain receipt %s %v", deliveryState, err)
	}
}
