package chatbot

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/webhook"
)

func TestOperationReplyTruncatesLongLineAtRuneBoundary(t *testing.T) {
	prefix := strings.Repeat("a", maxChatReplyBytes-2)
	op := ports.Operation(prefix + "汉字")
	reply := operationReply(op, webhook.ATOResult{OK: true, Data: []byte(`{}`)})
	if !utf8.ValidString(reply) || reply != prefix+"\n…" {
		t.Fatalf("expected truncation before the split rune, got %d bytes (valid UTF-8: %t)", len(reply), utf8.ValidString(reply))
	}
}

func TestBaseVersionInterruptedChatMutationSettlesUncertain(t *testing.T) {
	const project = "project-00000000000000000000000000000001"
	for _, tc := range []struct {
		name, prompt string
		op           ports.Operation
	}{
		{"reserved operation", `/ato op issue_create {"project_id":"` + project + `","title":"Fixture issue"}`, catalog.IssueCreate},
		{"partially processed cleanup", "清理前2个", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			fixture := newReceiverFixture(t)
			fixture.tenant, fixture.operations, fixture.legacyScope = true, true, true
			fixture.project, fixture.node = project, "node-a"
			var posts int
			if tc.op != "" {
				fixture.transport = func(req *http.Request) (*http.Response, error) {
					if req.Method != http.MethodPost || req.URL.Path != "/api/v1/projects/"+project+"/issues" || req.Header.Get("Idempotency-Key") == "" {
						t.Fatalf("unexpected ATO request: %s %s", req.Method, req.URL)
					}
					posts++
					w := httptest.NewRecorder()
					writeJSON(w, fixtureOK(ports.Issue{ID: "issue-00000000000000000000000000000001", Project: project}))
					return w.Result(), nil
				}
			}
			h, bot := fixture.open(t)
			const messageID = "om_interrupted_mutation"
			sendConversation(t, h, messageID, "oc_example", "", "", tc.prompt)
			host := h.ChatHost()
			turn, err := host.NextTurn(ctx)
			if err != nil || turn.ID != messageID || turn.Scope == "" || turn.Scope == bot.chatScope(turn.ChatMessage, host.Routes(turn.ChatMessage)) {
				t.Fatalf("missing pending turn under the base scope: %+v %v", turn, err)
			}
			if tc.op != "" {
				// The old process stops after sending the mutation and before recording its reply.
				result, code, err := host.CallOperation(ctx, turn.Key, tc.op)
				if err != nil || code != "" || !result.OK || posts != 1 {
					t.Fatalf("fixture mutation was not sent once: %+v, code %q, POSTs %d, err %v", result, code, posts, err)
				}
			} else {
				// Persist the batch as it would appear after reserving its first item.
				head := strings.Repeat("1", 40)
				batch := cleanupBatch{Repo: "demo", Items: []cleanupCandidate{
					{ID: fixtureTaskID, Head: head}, {ID: "task-00000000000000000000000000000002", Head: head},
				}, Results: []string{"未取得有效回执"}}
				raw, err := json.Marshal(batch)
				if err != nil {
					t.Fatal(err)
				}
				if err := host.SaveCleanupProgress(ctx, turn.Key, raw); err != nil {
					t.Fatal(err)
				}
			}
			if err := h.Close(); err != nil {
				t.Fatal(err)
			}

			fixture.legacyScope = false
			fixture.transport = func(req *http.Request) (*http.Response, error) {
				t.Fatalf("restarted mutation reached ATO: %s %s", req.Method, req.URL)
				return nil, nil
			}
			h, bot = fixture.open(t)
			host = h.ChatHost()
			restored, err := host.NextTurn(ctx)
			if err != nil || restored.Key != turn.Key || restored.Scope != turn.Scope ||
				restored.OperationStarted != (tc.op != "") || (len(restored.CleanupProgress) > 0) != (tc.op == "") {
				t.Fatalf("interrupted mutation was not restored: %+v %v", restored, err)
			}
			worker := chatWorker{runtime: bot, host: host, now: time.Now}
			if !stepFixture(t, worker.step) || stepFixture(t, worker.step) {
				t.Fatal("interrupted mutation did not settle exactly once")
			}
			stepFixture(t, h.Step)
			rows := statusFixture(t, fixture.dir)
			if len(rows) != 1 || rows[0].State != "uncertain" || rows[0].Outcome != "operation_unconfirmed" || !rows[0].Ambiguous {
				t.Fatalf("wrong interrupted mutation receipt: %+v", rows)
			}
			if len(fixture.replies) != 0 {
				t.Fatalf("reply sent under an obsolete chat scope: %+v", fixture.replies)
			}
		})
	}
}

func TestResourceCaptureRejectsRouteNodeChangeAfterAdmission(t *testing.T) {
	fixture := newReceiverFixture(t)
	fixture.tenant, fixture.operations = true, true
	fixture.project = "project-00000000000000000000000000000001"
	fixture.node = "node-a"
	fixture.transport = func(req *http.Request) (*http.Response, error) {
		t.Fatalf("stale capture reached ATO: %s %s", req.Method, req.URL.Path)
		return nil, nil
	}
	h, _ := fixture.open(t)
	sendConversation(t, h, "om_capture", "oc_example", "", "", fmt.Sprintf(
		`/ato op project_resource_capture {"project_id":%q,"repo":"demo","nodes":["node-b"]}`, fixture.project))
	turn, err := h.ChatHost().NextTurn(t.Context())
	if err != nil || turn.ID != "om_capture" || turn.Scope == "" {
		t.Fatalf("missing pending capture: %+v %v", turn, err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}

	fixture.node = "node-b"
	h, cfg := fixture.open(t)
	host := h.ChatHost()
	res, code, err := host.CallOperation(t.Context(), turn.Key, ports.OpProjectResourceCapture)
	if err != nil || code != "operation_unknown" || res.OK {
		t.Fatalf("host accepted capture under the new route: %+v, %q, %v", res, code, err)
	}
	stored, err := host.NextTurn(t.Context())
	if err != nil || stored.Key != turn.Key || stored.Scope != turn.Scope || stored.OperationStarted {
		t.Fatalf("stale capture changed the persisted turn: %+v %v", stored, err)
	}
	worker := chatWorker{runtime: cfg, host: host, now: time.Now}
	if !stepFixture(t, worker.step) {
		t.Fatal("worker did not process the original pending capture")
	}
	if rows := statusFixture(t, fixture.dir); len(rows) != 1 || rows[0].State != "rejected" || rows[0].Outcome != "route_changed" {
		t.Fatalf("worker did not reject the stale placement: %+v", rows)
	}
}

func TestQueuedStatusCannotAcquireTaskGrantAfterRestart(t *testing.T) {
	fixture := newReceiverFixture(t)
	fixture.tenant, fixture.operations = true, true
	var reads int
	fixture.transport = func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet || req.URL.Path != submitPath+"/"+fixtureTaskID {
			t.Fatalf("unexpected status request: %s %s", req.Method, req.URL.Path)
		}
		reads++
		w := httptest.NewRecorder()
		writeJSON(w, fixtureOK(map[string]string{"task_id": fixtureTaskID, "repo": "demo", "status": "running"}))
		return w.Result(), nil
	}
	const command = `/ato op status {"task_id":"` + fixtureTaskID + `"}`
	ctx := t.Context()
	h, _ := fixture.open(t)
	sendConversation(t, h, "om_before_grant", "oc_example", "", "", command)
	turn, err := h.ChatHost().NextTurn(ctx)
	if err != nil || turn.ID != "om_before_grant" || turn.Scope == "" {
		t.Fatalf("missing pending status request: %+v %v", turn, err)
	}
	if result, code, err := h.ChatHost().CallOperation(ctx, turn.Key, ports.OpStatus); err != nil || code != "operation_task" || result.OK || reads != 0 {
		t.Fatalf("ungranted status: %+v %q, reads %d, err %v", result, code, reads, err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}

	fixture.taskIDs = []string{fixtureTaskID}
	h, bot := fixture.open(t)
	host := h.ChatHost()
	if result, code, err := host.CallOperation(ctx, turn.Key, ports.OpStatus); err != nil || code != "operation_unknown" || result.OK || reads != 0 {
		t.Fatalf("stale request obtained the new grant: %+v %q, reads %d, err %v", result, code, reads, err)
	}
	worker := chatWorker{runtime: bot, host: host, now: time.Now}
	if !stepFixture(t, worker.step) {
		t.Fatal("worker did not settle the stale status request")
	}
	if rows := statusFixture(t, fixture.dir); len(rows) != 1 || rows[0].State != "rejected" || rows[0].Outcome != "route_changed" {
		t.Fatalf("worker did not reject the stale request: %+v", rows)
	}
	sendConversation(t, h, "om_after_grant", "oc_example", "", "", command)
	fresh, err := host.NextTurn(ctx)
	if err != nil || fresh.ID != "om_after_grant" || fresh.Scope == turn.Scope {
		t.Fatalf("new grant did not change the admitted scope: %+v %v", fresh, err)
	}
	if result, code, err := host.CallOperation(ctx, fresh.Key, ports.OpStatus); err != nil || code != "" || !result.OK || reads == 0 {
		t.Fatalf("fresh request could not use the grant: %+v %q, reads %d, err %v", result, code, reads, err)
	}
}

func TestFreshTaskMutationRequiresBindingOnCurrentNode(t *testing.T) {
	fixture := newReceiverFixture(t)
	fixture.tenant, fixture.operations, fixture.node = true, true, "node-a"
	const taskPath = submitPath + "/" + fixtureTaskID
	const command = `/ato op stop {"task_id":"` + fixtureTaskID + `"}`
	var reads, writes int
	fixture.transport = func(req *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		switch {
		case req.Method == http.MethodPost && req.URL.Path == submitPath:
			var body struct{ Node string }
			if json.NewDecoder(req.Body).Decode(&body) != nil || body.Node != "node-a" {
				t.Fatalf("wrong fixture task placement: %+v", body)
			}
			w.WriteHeader(http.StatusAccepted)
			writeJSON(w, fixtureOK(map[string]string{"task_id": fixtureTaskID}))
		case req.Method == http.MethodGet && req.URL.Path == taskPath:
			reads++
			writeJSON(w, fixtureOK(map[string]string{"task_id": fixtureTaskID, "repo": "demo", "status": "running"}))
		case req.Method == http.MethodPost && req.URL.Path == taskPath+"/stop":
			writes++
			writeJSON(w, fixtureOK(map[string]string{"task_id": fixtureTaskID, "state": "applied"}))
		default:
			t.Fatalf("unexpected task request: %s %s", req.Method, req.URL)
		}
		return w.Result(), nil
	}
	ctx := t.Context()
	h, bot := fixture.open(t)
	sendConversation(t, h, "om_node_a_task", "oc_example", "", "", "/ato run synthetic work")
	if !stepFixture(t, h.Step) {
		t.Fatal("fixture task did not submit")
	}
	sendConversation(t, h, "om_node_a_stop", "oc_example", "", "", command)
	worker := chatWorker{runtime: bot, host: h.ChatHost(), now: time.Now}
	if !stepFixture(t, worker.step) || reads != 1 || writes != 1 {
		t.Fatalf("same-node binding did not authorize the task: reads %d, writes %d", reads, writes)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}

	fixture.node = "node-b"
	h, _ = fixture.open(t)
	host := h.ChatHost()
	sendConversation(t, h, "om_node_b_stop", "oc_example", "", "", command)
	turn, err := host.NextTurn(ctx)
	if err != nil || turn.ID != "om_node_b_stop" {
		t.Fatalf("missing fresh task command: %+v %v", turn, err)
	}
	res, code, err := host.CallOperation(ctx, turn.Key, ports.OpStop)
	if err != nil || code != "operation_task" || res.OK || reads != 1 || writes != 1 {
		t.Fatalf("old-node binding authorized the command: code %q, reads %d, writes %d, err %v", code, reads, writes, err)
	}
	stored, err := host.NextTurn(ctx)
	if err != nil || stored.Key != turn.Key || stored.OperationStarted {
		t.Fatalf("old-node binding reserved a mutation: %+v %v", stored, err)
	}
}
