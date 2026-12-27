package webhook

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/webhook/webhooktest"
)

func TestInsightsChannelsTelegramReceiptReplayAndRevocation(t *testing.T) {
	const botToken = "123456789:synthetic_bot_token_fixture"
	const secret = "synthetic_webhook_secret"
	const chat = "-1000000123456"
	t.Setenv("ATO_WEBHOOK_BEARER", webhooktest.BearerToken)
	t.Setenv("ATO_TELEGRAM_BOT_TOKEN", botToken)
	t.Setenv("ATO_TELEGRAM_WEBHOOK_SECRET", secret)
	dir := filepath.Join(t.TempDir(), "state")
	cfg, err := compileSettings(config{StateDir: dir, ATOURL: "http://127.0.0.1:8765", ATOTokenEnv: "ATO_WEBHOOK_BEARER",
		Telegram: &telegramConfig{TokenEnv: "ATO_TELEGRAM_BOT_TOKEN", WebhookSecretEnv: "ATO_TELEGRAM_WEBHOOK_SECRET", Username: "example_atobot",
			Routes: map[string]telegramRouteConfig{chat: {SenderIDs: []string{"321"}, Repo: "demo", Node: "fixture-node", Spec: json.RawMessage(fixtureSpec)}}}})
	if err != nil {
		t.Fatal(err)
	}
	db := openFixtureStore(t, dir, cfg.endpoint)
	ingress := newIngress(db, cfg)
	admit := func(id, sender, parent int, text, verification string) int {
		t.Helper()
		var reply string
		if parent != 0 {
			reply = `,"reply_to_message":{"message_id":` + strconv.Itoa(parent) + `,"chat":{"id":` + chat + `}}`
		}
		message, _ := json.Marshal(text)
		raw := `{"update_id":` + strconv.Itoa(id) + `,"message":{"message_id":` + strconv.Itoa(id) +
			`,"chat":{"id":` + chat + `,"type":"supergroup"},"from":{"id":` + strconv.Itoa(sender) + `,"is_bot":false},"text":` + string(message) + reply + `}}`
		req := httptest.NewRequest("POST", telegramPath, strings.NewReader(raw))
		req.Header.Set(telegramSecretHeader, verification)
		w := httptest.NewRecorder()
		ingress.ServeHTTP(w, req)
		return w.Code
	}
	if got := admit(10, 321, 0, "/ato run allowed", "bad-signature"); got != http.StatusUnauthorized {
		t.Fatalf("forged request: %d", got)
	}
	for _, input := range []struct {
		id, sender int
		text       string
	}{
		{10, 321, "/ato@example_atobot run allowed"}, {10, 321, "/ato@example_atobot run allowed"},
		{11, 555, "/ato run unrelated sender"}, {12, 321, "/ato@another_bot run other bot"},
	} {
		if got := admit(input.id, input.sender, 0, input.text, secret); got != http.StatusOK {
			t.Fatalf("delivery %d: %d", input.id, got)
		}
	}

	ato := newSubmitter(cfg.endpoint, cfg.token)
	var submissions, inputs int
	ato.client.Transport = staticTransport(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		if r.Header.Get("Authorization") != "Bearer "+webhooktest.BearerToken {
			t.Fatal("bad ATO token")
		}
		switch {
		case r.Method == "POST" && r.URL.Path == submitPath:
			submissions++
			var body struct {
				Repo, Node string
				Spec       json.RawMessage
			}
			if json.NewDecoder(r.Body).Decode(&body) != nil || body.Repo != "demo" || body.Node != "fixture-node" ||
				!strings.Contains(string(body.Spec), "allowed") || !contract.ValidRequestKey(r.Header.Get("Idempotency-Key")) {
				t.Fatalf("invalid frozen ATO request: %+v", body)
			}
			w.WriteHeader(http.StatusAccepted)
			writeJSON(w, envelope.OK(map[string]string{"task_id": webhooktest.TaskID}))
		case r.Method == "GET" && r.URL.Path == submitPath+"/"+webhooktest.TaskID:
			writeJSON(w, envelope.OK(map[string]string{"task_id": webhooktest.TaskID, "repo": "demo", "status": "running"}))
		case r.Method == "POST" && r.URL.Path == submitPath+"/"+webhooktest.TaskID+"/inputs":
			inputs++
			var body map[string]string
			if json.NewDecoder(r.Body).Decode(&body) != nil || body["text"] != "new details" ||
				!contract.ValidRequestKey(r.Header.Get("Idempotency-Key")) {
				t.Fatalf("invalid input: %v", body)
			}
			writeJSON(w, envelope.OK(ports.InputRecord{TaskID: webhooktest.TaskID, Revision: 3}))
		default:
			t.Fatalf("unexpected ATO request: %s %s", r.Method, r.URL.Path)
		}
		return w.Result(), nil
	})
	var replies []string
	sender := telegramReplies{bot: cfg.telegram.bot, token: cfg.telegram.token, client: directClient(time.Second, time.Second)}
	sender.client.Transport = staticTransport(func(r *http.Request) (*http.Response, error) {
		var body struct {
			Chat  int64  `json:"chat_id"`
			Text  string `json:"text"`
			Reply struct {
				ID int64 `json:"message_id"`
			} `json:"reply_parameters"`
		}
		id, _ := strconv.ParseInt(chat, 10, 64)
		if r.Method != "POST" || r.URL.String() != telegramAPI+"/bot"+botToken+"/sendMessage" ||
			json.NewDecoder(r.Body).Decode(&body) != nil || body.Chat != id || body.Reply.ID <= 0 {
			t.Fatalf("invalid Telegram reply request body: %+v", body)
		}
		replies = append(replies, body.Text)
		w := httptest.NewRecorder()
		writeJSON(w, map[string]any{"ok": true, "result": map[string]any{"message_id": body.Reply.ID + 10, "chat": map[string]int64{"id": id}}})
		return w.Result(), nil
	})
	now := func() time.Time { return time.Now().Add(time.Second) }
	taskWorker := worker{db, func(ctx context.Context, j job) outcome { return cfg.submitOnRoute(ctx, ato, j) }, now}
	conversation := controlWorker{store: db, cfg: cfg, ato: ato, send: sender.send, now: now}
	if !webhooktest.Step(t, taskWorker.step) || webhooktest.Step(t, taskWorker.step) || !webhooktest.Step(t, conversation.step) || submissions != 1 ||
		len(replies) != 1 || !strings.Contains(replies[0], webhooktest.TaskID) {
		t.Fatalf("submission or Telegram acceptance reply: %d %v", submissions, replies)
	}
	if got := admit(21, 321, 20, "new details", secret); got != 200 {
		t.Fatal(got)
	}
	for range 2 {
		webhooktest.Step(t, conversation.step)
	}
	if inputs != 1 || len(replies) != 2 || !strings.Contains(replies[1], "修订 3") {
		t.Fatalf("input or Telegram durable receipt: %d %v", inputs, replies)
	}
	if got := admit(32, 321, 20, "/ato@example_atobot status", secret); got != 200 {
		t.Fatal(got)
	}
	if !webhooktest.Step(t, conversation.step) {
		t.Fatal("Telegram status did not reach the task surface")
	}
	attempted := 0
	sender.client.Transport = staticTransport(func(_ *http.Request) (*http.Response, error) {
		attempted++
		w := httptest.NewRecorder()
		// A reply without a receipt for the original chat cannot become a
		// future source binding.
		writeJSON(w, map[string]any{"ok": true, "result": map[string]any{"message_id": 42, "chat": map[string]int64{"id": -123}}})
		return w.Result(), nil
	})
	if !webhooktest.Step(t, conversation.step) || webhooktest.Step(t, conversation.step) || attempted != 1 {
		t.Fatal("Telegram retried an ambiguous reply")
	}
	if got := admit(35, 321, 0, "/ato status", secret); got != 200 {
		t.Fatal(got)
	}
	if queued, err := db.dueControl(t.Context(), now()); err != nil || queued.id != "35" || queued.target != "" {
		t.Fatalf("Telegram status inherited Feishu's standalone binding: %+v, %v", queued, err)
	}
	if got := admit(40, 321, 0, "/ato run queued before revocation", secret); got != 200 {
		t.Fatal(got)
	}
	delete(cfg.telegram.routes, chat)
	if !webhooktest.Step(t, taskWorker.step) || submissions != 1 {
		t.Fatal("revoked route submitted queued work")
	}
	rows := statusFixture(t, dir)
	var revoked, ambiguous bool
	for _, row := range rows {
		if row.MessageID == "40" && row.State == rejected && row.Outcome == "route_changed" {
			revoked = true
		}
		if row.MessageID == "32" && row.Outcome == "status_read" && row.ReplyState == uncertain && row.ReplyID == "" {
			ambiguous = true
		}
	}
	if !revoked || !ambiguous {
		t.Fatalf("revocation or ambiguous delivery receipt not stored: %+v", rows)
	}
}

func TestCollaborationDeliveryTelegramExistingTaskRoute(t *testing.T) {
	const chat = "-1000000123456"
	const botToken = "123456789:synthetic_bot_token_fixture"
	const secret = "synthetic_webhook_secret"
	t.Setenv("ATO_WEBHOOK_BEARER", webhooktest.BearerToken)
	t.Setenv("ATO_TELEGRAM_BOT_TOKEN", botToken)
	t.Setenv("ATO_TELEGRAM_WEBHOOK_SECRET", secret)
	dir := filepath.Join(t.TempDir(), "state")
	cfg, err := compileSettings(config{StateDir: dir, ATOURL: "http://127.0.0.1:8765",
		TaskWebURL: "https://tasks.example.invalid", ATOTokenEnv: "ATO_WEBHOOK_BEARER",
		Telegram: &telegramConfig{TokenEnv: "ATO_TELEGRAM_BOT_TOKEN", WebhookSecretEnv: "ATO_TELEGRAM_WEBHOOK_SECRET",
			Routes: map[string]telegramRouteConfig{chat: {SenderIDs: []string{"321"}, TaskIDs: []string{webhooktest.TaskID}, Repo: "demo", Spec: json.RawMessage(fixtureSpec)}}}})
	if err != nil {
		t.Fatal(err)
	}
	db := openFixtureStore(t, dir, cfg.endpoint)
	h := newIngress(db, cfg)
	status := func(id int, target string) {
		t.Helper()
		raw := fmt.Sprintf(`{"update_id":%d,"message":{"message_id":%d,"chat":{"id":%s,"type":"supergroup"},"from":{"id":321,"is_bot":false},"text":%q}}`,
			id, id, chat, "/ato status "+target)
		r := httptest.NewRequest(http.MethodPost, telegramPath, strings.NewReader(raw))
		r.Header.Set(telegramSecretHeader, secret)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != http.StatusOK {
			t.Fatalf("Telegram callback: %d", rec.Code)
		}
	}
	ato := newSubmitter(cfg.endpoint, cfg.token)
	reads := 0
	ato.client.Transport = staticTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != submitPath+"/"+webhooktest.TaskID+"/surface" {
			t.Fatalf("wrong Telegram status target: %s", r.URL.Path)
		}
		reads++
		w := httptest.NewRecorder()
		writeJSON(w, envelope.OK(presentation.TaskSurface{Version: 1,
			Task: presentation.TaskSurfaceRow{ID: webhooktest.TaskID, Repo: "demo", Status: "blocked"}}))
		return w.Result(), nil
	})
	var replies []string
	w := controlWorker{store: db, cfg: cfg, ato: ato, now: func() time.Time { return time.Now().Add(time.Minute) },
		send: func(_ context.Context, r replyIntent) (string, string) {
			replies = append(replies, r.text)
			return strconv.Itoa(50 + len(replies)), "sent"
		}}
	status(10, webhooktest.TaskID)
	webhooktest.Step(t, w.step)
	webhooktest.Step(t, w.step)
	status(11, otherTaskID)
	webhooktest.Step(t, w.step)
	webhooktest.Step(t, w.step)
	if reads != 1 || len(replies) != 2 || !strings.Contains(replies[0], cfg.taskWebURL+"/tasks/"+webhooktest.TaskID) || replies[1] != conversationHelp {
		t.Fatalf("Telegram grant and missing binding: %d %+v", reads, replies)
	}
	status(12, webhooktest.TaskID)
	webhooktest.Step(t, w.step)
	delete(cfg.telegram.routes[chat].taskIDs, webhooktest.TaskID)
	webhooktest.Step(t, w.step)
	if reads != 1 || len(replies) != 2 {
		t.Fatalf("Telegram sent a queued status after route grant removal: %d %+v", reads, replies)
	}
}
