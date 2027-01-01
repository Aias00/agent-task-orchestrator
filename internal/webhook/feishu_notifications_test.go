package webhook

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/webhook/webhooktest"
)

func TestFeishuOutboxDeduplicatesPollingReceipts(t *testing.T) {
	const endpoint = "http://127.0.0.1:8765" + submitPath
	for _, tc := range []struct {
		state, target string
		wantSend      bool
	}{
		{"sent", "oc_example", false},
		{"in_flight", "oc_example", false},
		{"uncertain", "oc_example", false},
		{"sent", "oc_other", true},
	} {
		t.Run(tc.state+"/"+tc.target, func(t *testing.T) {
			ctx := t.Context()
			cfg := conversationSettings(t)
			cfg.taskWebURL = "https://fixture.example.invalid"
			cfg.notificationOutbox = true
			db := openFixtureStore(t, filepath.Join(t.TempDir(), "state"), endpoint)
			_, err := db.db.ExecContext(ctx, `INSERT INTO jobs
				(key,fingerprint,provider,tenant,app,message_id,chat_id,sender_id,request,state,next_at,admitted_at,updated_at,task_id,kind,reply_state)
				VALUES('polling','fixture','feishu',?,?,'om_polling','oc_example','ou_fixture',X'','done',0,0,0,?,'chat_completion',?)`,
				cfg.feishu.tenant, cfg.feishu.app, webhooktest.TaskID, tc.state)
			if err != nil {
				t.Fatal(err)
			}
			route := ports.NotificationRoute{ID: strings.Repeat("a", 64), Root: webhooktest.TaskID, Task: webhooktest.TaskID,
				Target: cfg.feishu.tenant + "/" + cfg.feishu.app + "/" + tc.target, Channel: ports.ChannelFeishu,
				Events: []ports.BoardNoticeKind{ports.BoardNoticeCompleted}}
			notice := ports.BoardNotice{ID: strings.Repeat("b", 64), RouteID: route.ID, Kind: ports.BoardNoticeCompleted,
				ExecutionBinding: ports.ExecutionBinding{TaskID: webhooktest.TaskID}, State: ports.BoardNoticePending}
			intent := notice
			intent.State, intent.Attempt = ports.BoardNoticeUncertain, "claim-"+strings.Repeat("c", 32)
			delivered := intent
			delivered.State, delivered.Receipt = ports.BoardNoticeSent, "om_outbox"
			path := routeAPI + "/" + route.ID + "/outbox/" + notice.ID
			begin, sent := 0, 0
			ato := newSubmitter(endpoint, webhooktest.BearerToken)
			ato.client.Transport = staticTransport(func(req *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				switch req.Method + " " + req.URL.Path {
				case "POST " + path + "/begin":
					begin++
					writeJSON(w, envelope.OK(intent))
				case "GET " + path:
					writeJSON(w, envelope.OK(intent))
				case "POST " + path + "/confirm":
					writeJSON(w, envelope.OK(delivered))
				default:
					t.Fatalf("unexpected outbox request: %s %s", req.Method, req.URL.Path)
				}
				return w.Result(), nil
			})
			provider := &feishuReplies{app: cfg.feishu.app, token: "fixture-token", refreshAt: time.Now().Add(time.Hour),
				client: &http.Client{Transport: staticTransport(func(req *http.Request) (*http.Response, error) {
					var body map[string]string
					if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body["receive_id"] != tc.target {
						t.Fatalf("unexpected provider destination: %v, %v", body, err)
					}
					sent++
					w := httptest.NewRecorder()
					writeJSON(w, map[string]any{"code": 0, "data": map[string]string{"message_id": delivered.Receipt}})
					return w.Result(), nil
				})}}
			worker := feishuNoticeWorker{store: db, cfg: cfg, ato: ato, client: provider}
			if err := worker.deliver(ctx, route, notice, "chat_id", tc.target); err != nil {
				t.Fatal(err)
			}
			want := 0
			if tc.wantSend {
				want = 1
			}
			if begin != want || sent != want {
				t.Fatalf("outbox begin=%d, provider sends=%d, want %d each", begin, sent, want)
			}
			if tc.wantSend {
				// A different delivery for the same terminal task is also already covered.
				for _, id := range []string{notice.ID, strings.Repeat("d", 64)} {
					notice.ID = id
					if err := worker.deliver(ctx, route, notice, "chat_id", tc.target); err != nil {
						t.Fatal(err)
					}
				}
				if begin != 1 || sent != 1 {
					t.Fatalf("prior Feishu receipt allowed another begin or send: %d, %d", begin, sent)
				}
			} else if tc.state == "sent" {
				// The polling receipt covers the base notification. A separately
				// bound delivery update remains eligible and confirms only once.
				notice.ID = strings.Repeat("e", 64)
				notice.OutcomeChanged = true
				notice.Outcome = &ports.NoticeOutcome{Stage: ports.NoticeRunFinished, Update: 17, RemoteTargets: 1, RemoteVerified: 1}
				path = routeAPI + "/" + route.ID + "/outbox/" + notice.ID
				intent = notice
				intent.State, intent.Attempt = ports.BoardNoticeUncertain, "claim-"+strings.Repeat("f", 32)
				delivered = intent
				delivered.State, delivered.Receipt = ports.BoardNoticeSent, "om_update"
				for range 2 {
					if err := worker.deliver(ctx, route, notice, "chat_id", tc.target); err != nil {
						t.Fatal(err)
					}
				}
				if begin != 1 || sent != 1 {
					t.Fatalf("polling receipt suppressed the delivery revision or allowed a replay: %d, %d", begin, sent)
				}
			}
		})
	}
}

func TestFeishuOutboxPrivateSummaryUsesFrozenSubmissionPlacement(t *testing.T) {
	const (
		endpoint  = "http://127.0.0.1:8765" + submitPath
		summary   = "private task result"
		receiptID = "om_notice"
	)
	for _, tc := range []struct {
		node        string
		wantSummary bool
	}{
		{"node-a", true},
		{"node-b", false},
	} {
		t.Run(tc.node, func(t *testing.T) {
			ctx, now := t.Context(), time.Now()
			cfg := conversationSettings(t)
			cfg.chat = &chatSettings{}
			cfg.taskWebURL = "https://fixture.example.invalid"
			cfg.notificationOutbox = true
			db := openFixtureStore(t, filepath.Join(t.TempDir(), "state"), endpoint)
			m := message{provider: "feishu", tenant: "tenant_example", app: "cli_example", id: "om_legacy_direct",
				chat: "oc_direct", sender: "ou_sender", direct: true, material: "fixture task"}
			r := cfg.routes["oc_example"]
			r.node = "node-a"
			source, err := r.freezeWithChatResult(m)
			if err != nil {
				t.Fatal(err)
			}
			source.chatScope, err = cfg.chat.scope(m, projectGroup{r.repo: r})
			if err != nil {
				t.Fatal(err)
			}
			if err := db.admit(ctx, source, now); err != nil {
				t.Fatal(err)
			}
			if err := expectOne(db.db.ExecContext(ctx, `UPDATE jobs SET state='submitted',task_id=? WHERE key=?`, webhooktest.TaskID, source.key)); err != nil {
				t.Fatal(err)
			}
			r.node = tc.node
			cfg.directRoutes = map[string]route{m.sender: r}

			route := ports.NotificationRoute{ID: strings.Repeat("a", 64), Root: webhooktest.TaskID, Task: webhooktest.TaskID,
				Target: feishuTarget(m), Channel: ports.ChannelFeishu, Events: []ports.BoardNoticeKind{ports.BoardNoticeCompleted}}
			notice := ports.BoardNotice{ID: strings.Repeat("b", 64), RouteID: route.ID, Kind: ports.BoardNoticeCompleted,
				ExecutionBinding: ports.ExecutionBinding{TaskID: webhooktest.TaskID}, State: ports.BoardNoticePending,
				ProductID: ports.ProductID("product-" + strings.Repeat("c", 64))}
			intent := notice
			intent.State, intent.Attempt = ports.BoardNoticeUncertain, "claim-"+strings.Repeat("d", 32)
			delivered := intent
			delivered.State, delivered.Receipt = ports.BoardNoticeSent, receiptID
			path := routeAPI + "/" + route.ID + "/outbox/" + notice.ID
			resultLookups := 0
			ato := newSubmitter(endpoint, webhooktest.BearerToken)
			ato.client.Transport = staticTransport(func(req *http.Request) (*http.Response, error) {
				call := req.Method + " " + req.URL.Path
				w := httptest.NewRecorder()
				switch call {
				case "GET " + submitPath + "/" + webhooktest.TaskID:
					resultLookups++
					if req.URL.Query().Get("result_key") != chatResultKey(source.key) {
						t.Fatal("private result lookup lost the submission key")
					}
					writeJSON(w, envelope.OK(map[string]any{"task_id": webhooktest.TaskID, "repo": r.repo, "status": "completed",
						"final_summary": summary, "product": map[string]ports.ProductID{"product_id": notice.ProductID}}))
				case "POST " + path + "/begin", "GET " + path:
					writeJSON(w, envelope.OK(intent))
				case "POST " + path + "/confirm":
					writeJSON(w, envelope.OK(delivered))
				default:
					t.Fatalf("unexpected request: %s", call)
				}
				return w.Result(), nil
			})
			var texts []string
			provider := &feishuReplies{app: m.app, token: "fixture-token", refreshAt: now.Add(time.Hour),
				client: &http.Client{Transport: staticTransport(func(req *http.Request) (*http.Response, error) {
					var body, content map[string]string
					if req.Method != http.MethodPost || req.URL.Path != "/open-apis/im/v1/messages" ||
						req.URL.Query().Get("receive_id_type") != "open_id" ||
						json.NewDecoder(req.Body).Decode(&body) != nil || body["receive_id"] != m.sender ||
						json.Unmarshal([]byte(body["content"]), &content) != nil {
						t.Fatalf("unexpected direct notice: %s %+v", req.URL, body)
					}
					texts = append(texts, content["text"])
					w := httptest.NewRecorder()
					writeJSON(w, map[string]any{"code": 0, "data": map[string]string{"message_id": receiptID}})
					return w.Result(), nil
				})}}
			worker := feishuNoticeWorker{store: db, cfg: cfg, ato: ato, client: provider}
			kind, recipient, ok := cfg.noticeRecipient(route.Target)
			if !ok {
				t.Fatal("fixture direct notification route was rejected")
			}
			if err := worker.deliver(ctx, route, notice, kind, recipient); err != nil {
				t.Fatal(err)
			}
			if len(texts) != 1 || !strings.Contains(texts[0], webhooktest.TaskID) || strings.Contains(texts[0], summary) != tc.wantSummary ||
				resultLookups > 1 || (resultLookups == 1) != tc.wantSummary {
				t.Errorf("private delivery: texts %q, result lookups %d", texts, resultLookups)
			}
		})
	}
}
