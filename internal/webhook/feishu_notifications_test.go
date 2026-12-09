package webhook

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
)

func TestFeishuOutboxPrivateSummaryUsesLegacySubmissionPlacement(t *testing.T) {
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
			cfg.chat = legacyCompletionFixtureRuntime{}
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
			source.chatScope = legacyCompletionFixtureScope
			if err := db.admit(ctx, source, now); err != nil {
				t.Fatal(err)
			}
			if err := expectOne(db.db.ExecContext(ctx, `UPDATE jobs SET state='submitted',task_id=? WHERE key=?`, fixtureTaskID, source.key)); err != nil {
				t.Fatal(err)
			}
			r.node = tc.node
			cfg.directRoutes = map[string]route{m.sender: r}

			route := ports.NotificationRoute{ID: strings.Repeat("a", 64), Root: fixtureTaskID, Task: fixtureTaskID,
				Target: feishuTarget(m), Channel: ports.ChannelFeishu, Events: []ports.BoardNoticeKind{ports.BoardNoticeCompleted}}
			notice := ports.BoardNotice{ID: strings.Repeat("b", 64), RouteID: route.ID, Kind: ports.BoardNoticeCompleted,
				ExecutionBinding: ports.ExecutionBinding{TaskID: fixtureTaskID}, State: ports.BoardNoticePending,
				ProductID: ports.ProductID("product-" + strings.Repeat("c", 64))}
			intent := notice
			intent.State, intent.Attempt = ports.BoardNoticeUncertain, "claim-"+strings.Repeat("d", 32)
			delivered := intent
			delivered.State, delivered.Receipt = ports.BoardNoticeSent, receiptID
			path := routeAPI + "/" + route.ID + "/outbox/" + notice.ID
			resultLookups := 0
			ato := newSubmitter(endpoint, fixtureBearer)
			ato.client.Transport = staticTransport(func(req *http.Request) (*http.Response, error) {
				call := req.Method + " " + req.URL.Path
				w := httptest.NewRecorder()
				switch call {
				case "GET " + submitPath + "/" + fixtureTaskID:
					resultLookups++
					if req.URL.Query().Get("result_key") != chatResultKey(source.key) {
						t.Fatal("private result lookup lost the submission key")
					}
					writeJSON(w, envelope.OK(map[string]any{"task_id": fixtureTaskID, "repo": r.repo, "status": "completed",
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
			if len(texts) != 1 || !strings.Contains(texts[0], fixtureTaskID) || strings.Contains(texts[0], summary) != tc.wantSummary ||
				resultLookups > 1 || (resultLookups == 1) != tc.wantSummary {
				t.Errorf("private delivery: texts %q, result lookups %d", texts, resultLookups)
			}
		})
	}
}
