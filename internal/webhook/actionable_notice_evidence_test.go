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
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/notice"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/webhook/webhooktest"
)

func TestActionableNoticeEvidenceFeishu(t *testing.T) {
	root := ports.TaskID("task-11111111111111111111111111111111")
	route := ports.NotificationRoute{Root: root}
	n := ports.BoardNotice{Kind: ports.BoardNoticeBlocked, TaskID: root, Reason: "WORKER_BLOCKED"}
	// Use exactly the public route projection. No network or recipient.
	n.Summary = notice.RouteSummary(n.Kind, n.Reason, ports.NoticeEvidence{Reason: n.Reason, Worker: "postgres_evidence"})
	text := noticeText(route, n, "https://ato.invalid")
	if !strings.Contains(text, "PostgreSQL") || !strings.Contains(text, "主控") || strings.Index(text, "PostgreSQL") > strings.Index(text, string(root)) {
		t.Fatalf("routed reason disappeared or followed identifiers: %q", text)
	}
	n.Summary = "PRIVATE_FIXTURE: run unsafe"
	text = noticeText(route, n, "https://ato.invalid")
	if strings.Contains(text, "PRIVATE_FIXTURE") || strings.Contains(text, "run unsafe") || strings.Contains(text, "PostgreSQL") || !strings.Contains(text, "未知") {
		t.Fatalf("unrecognized copy was not reduced: %q", text)
	}
	n.Reason = "REVIEW_CHANGES_REQUESTED"
	n.Summary = notice.Summary(n.Reason, ports.NoticeEvidence{Reason: n.Reason, ReviewBudget: true})
	text = noticeText(route, n, "https://ato.invalid")
	if strings.Contains(text, "追加") || strings.Contains(text, "待办") {
		t.Fatalf("read-only blocker disclosed a decision: %q", text)
	}
	n.Kind = ports.BoardNoticeQuestion
	n.OccurrenceID = "occurrence-" + strings.Repeat("a", 64)
	n.Summary = notice.RouteSummary(n.Kind, n.Reason, ports.NoticeEvidence{Reason: n.Reason, Checks: "passed"})
	text = noticeText(route, n, "https://ato.invalid")
	if !strings.Contains(text, "追加") || !strings.Contains(text, "宿主检查通过") || !strings.Contains(text, "occurrence_id=") {
		t.Fatalf("authorized decision lacked the next step or binding: %q", text)
	}
}

func TestActionableNoticeEvidenceFeishuManual(t *testing.T) {
	const task ports.TaskID = "task-11111111111111111111111111111111"
	n := ports.BoardNotice{Kind: ports.BoardNoticeAcceptance, ExecutionBinding: ports.ExecutionBinding{TaskID: task}, ProductID: ports.ProductID("product-" + strings.Repeat("c", 64))}
	n.Summary = notice.RouteSummary(n.Kind, n.Reason, ports.NoticeEvidence{})
	text := noticeText(ports.NotificationRoute{Root: task}, n, "https://fixture.example.invalid")
	if !strings.Contains(text, "人工验收") || strings.Contains(text, "检查通过") {
		t.Fatalf("empty check batch reported: %s", text)
	}
}

func TestActionableNoticeEvidenceFeishuIntent(t *testing.T) {
	const target = "oc_example"
	unverified := ports.NoticeOutcome{Stage: ports.NoticeRunFinished, Product: ports.ProductID("product-" + strings.Repeat("c", 64)),
		Manual: ports.NoticeStepUnverified, ManualCount: 2}
	summary := notice.Outcome(unverified)
	msg := ports.BoardNotice{Kind: ports.BoardNoticeBlocked, Reason: "WORKER_BLOCKED"}
	full := notice.RouteSummary(msg.Kind, msg.Reason, ports.NoticeEvidence{Reason: msg.Reason, Worker: "postgres_evidence"})
	other := notice.RouteSummary(msg.Kind, msg.Reason, ports.NoticeEvidence{Reason: msg.Reason, Worker: "installer_scope"})
	for _, tc := range []struct {
		name, listed, intent, verified string
		send, detailed                 bool
	}{
		{"legacy listing", "", full, full, true, true},
		{"legacy intent", full, "", "", true, false},
		{"same", full, full, full, true, true},
		{"different live intent", full, other, other, false, false},
		{"modified after begin", full, full, other, false, false},
		{"lost after begin", full, full, "", false, false},
		{"damaged confirmation", full, full, full, true, true},
		{"missing acceptance receipt", summary, summary, summary, true, false},
		{"partial acceptance coverage", summary, summary, summary, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const endpoint = "http://127.0.0.1:8765" + submitPath
			ctx := t.Context()
			cfg := conversationSettings(t)
			cfg.taskWebURL = "https://fixture.example.invalid"
			cfg.notificationOutbox = true
			db := openFixtureStore(t, filepath.Join(t.TempDir(), "state"), endpoint)
			route := ports.NotificationRoute{ID: strings.Repeat("a", 64), Root: webhooktest.TaskID, Task: webhooktest.TaskID,
				Target: cfg.feishu.tenant + "/" + cfg.feishu.app + "/" + target, Channel: ports.ChannelFeishu,
				Events: []ports.BoardNoticeKind{ports.BoardNoticeBlocked}}
			notice := ports.BoardNotice{ID: strings.Repeat("b", 64), RouteID: route.ID, Kind: ports.BoardNoticeBlocked,
				ExecutionBinding: ports.ExecutionBinding{TaskID: webhooktest.TaskID}, State: ports.BoardNoticePending}
			notice.Reason, notice.Summary = msg.Reason, tc.listed
			if tc.listed == summary {
				route.Events = []ports.BoardNoticeKind{ports.BoardNoticeAcceptance}
				notice.Kind, notice.Reason = ports.BoardNoticeAcceptance, ""
				notice.ProductID, notice.Outcome = unverified.Product, &unverified
			}
			intent := notice
			intent.Summary = tc.intent
			intent.State, intent.Attempt = ports.BoardNoticeUncertain, "claim-"+strings.Repeat("c", 32)
			current := intent
			current.Summary = tc.verified
			delivered := intent
			delivered.State, delivered.Receipt = ports.BoardNoticeSent, "om_outbox"
			listed := notice
			var bodyText string
			path := routeAPI + "/" + route.ID + "/outbox/" + notice.ID
			begin, sent, confirmed := 0, 0, 0
			ato := newSubmitter(endpoint, webhooktest.BearerToken)
			ato.client.Transport = staticTransport(func(req *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				switch req.Method + " " + req.URL.Path {
				case "GET " + routeAPI:
					writeJSON(w, envelope.OK(map[string]any{"routes": []ports.NotificationRoute{route}}))
				case "GET " + routeAPI + "/" + route.ID + "/outbox":
					bad := map[string]any{"delivery_id": strings.Repeat("f", 64), "summary": map[string]any{"private": "PRIVATE_FIXTURE"}}
					writeJSON(w, envelope.OK([]any{bad, listed}))
				case "POST " + path + "/begin":
					begin++
					writeJSON(w, envelope.OK(intent))
				case "GET " + path:
					writeJSON(w, envelope.OK(current))
				case "POST " + path + "/confirm":
					confirmed++
					if tc.name == "same" && confirmed == 1 {
						late := delivered
						late.Attempt = "claim-" + strings.Repeat("e", 32)
						writeJSON(w, envelope.OK(late))
					} else if tc.name == "damaged confirmation" {
						doc, err := json.Marshal(delivered)
						if err != nil {
							t.Fatal(err)
						}
						var wire map[string]any
						if err = json.Unmarshal(doc, &wire); err != nil {
							t.Fatal(err)
						}
						wire["summary"] = map[string]any{"private": "PRIVATE_FIXTURE"}
						writeJSON(w, envelope.OK(wire))
					} else {
						writeJSON(w, envelope.OK(delivered))
					}
				default:
					t.Fatalf("unexpected outbox request: %s %s", req.Method, req.URL.Path)
				}
				return w.Result(), nil
			})
			provider := &feishuReplies{app: cfg.feishu.app, token: "fixture-token", refreshAt: time.Now().Add(time.Hour),
				client: &http.Client{Transport: staticTransport(func(req *http.Request) (*http.Response, error) {
					var body map[string]string
					if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body["receive_id"] != target {
						t.Fatalf("unexpected provider destination: %v, %v", body, err)
					}
					bodyText = body["content"]
					sent++
					w := httptest.NewRecorder()
					writeJSON(w, map[string]any{"code": 0, "data": map[string]string{"message_id": delivered.Receipt, "chat_id": target}})
					return w.Result(), nil
				})}}
			worker := feishuNoticeWorker{store: db, cfg: cfg, ato: ato, client: provider}
			if tc.name == "damaged confirmation" {
				if err := worker.poll(ctx); err != nil {
					t.Fatal(err)
				}
			} else if err := worker.deliver(ctx, route, listed, "chat_id", target); err != nil {
				t.Fatal(err)
			}
			if tc.name == "same" {
				var before string
				if err := db.db.QueryRowContext(ctx, "SELECT state FROM feishu_notice_receipts WHERE route_id=? AND delivery_id=?", route.ID, notice.ID).Scan(&before); err != nil || before != "confirm_pending" {
					t.Fatalf("wrong attempt acknowledged the send: %s %v", before, err)
				}
			}
			if err := worker.confirmPending(ctx); err != nil {
				t.Fatal(err)
			}
			if begin != 1 {
				t.Fatalf("intent created %d times", begin)
			}
			if tc.listed != "" && tc.intent != "" && tc.listed != tc.intent {
				if sent != 0 || confirmed != 0 {
					t.Fatal("listing mismatch sent or confirmed")
				}
				return
			}
			var state string
			if err := db.db.QueryRowContext(ctx, "SELECT state FROM feishu_notice_receipts WHERE route_id=? AND delivery_id=?", route.ID, notice.ID).Scan(&state); err != nil {
				t.Fatal(err)
			}
			want, status := 0, "withheld"
			if tc.send {
				want, status = 1, "sent"
			}
			confirmations := want
			if tc.name == "same" {
				confirmations++
			}
			if sent != want || confirmed != confirmations || state != status {
				t.Fatalf("attempts=%d confirmations=%d state=%s", sent, confirmed, state)
			}
			if strings.Contains(bodyText, "PostgreSQL") != tc.detailed || strings.Contains(bodyText, "安装器") {
				t.Fatalf("sent the wrong projection: %q", bodyText)
			}
			if tc.listed == summary && (!strings.Contains(bodyText, summary) || strings.Contains(bodyText, "等待人工验收") ||
				strings.Contains(bodyText, "决定是否接受") || strings.Contains(bodyText, "人工验收已确认")) {
				t.Fatalf("Feishu requested a decision over an incomplete receipt: %q", bodyText)
			}
		})
	}
}
