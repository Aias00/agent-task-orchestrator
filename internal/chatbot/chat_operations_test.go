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
	"github.com/Aias00/agent-task-orchestrator/internal/webhook"
	"github.com/Aias00/agent-task-orchestrator/internal/webhook/webhooktest"
)

func TestOperationReplyTruncatesLongLineAtRuneBoundary(t *testing.T) {
	prefix := strings.Repeat("a", maxChatReplyBytes-2)
	op := ports.Operation(prefix + "汉字")
	reply := operationReply(op, webhook.ATOResult{OK: true, Data: []byte(`{}`)})
	if !utf8.ValidString(reply) || reply != prefix+"\n…" {
		t.Fatalf("expected truncation before the split rune, got %d bytes (valid UTF-8: %t)", len(reply), utf8.ValidString(reply))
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
	webhooktest.SendConversation(t, h, "om_capture", "oc_example", "", "", fmt.Sprintf(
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
	if !webhooktest.Step(t, worker.step) {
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
		if req.Method != http.MethodGet || req.URL.Path != submitPath+"/"+webhooktest.TaskID {
			t.Fatalf("unexpected status request: %s %s", req.Method, req.URL.Path)
		}
		reads++
		w := httptest.NewRecorder()
		writeJSON(w, fixtureOK(map[string]string{"task_id": webhooktest.TaskID, "repo": "demo", "status": "running"}))
		return w.Result(), nil
	}
	const command = `/ato op status {"task_id":"` + webhooktest.TaskID + `"}`
	ctx := t.Context()
	h, _ := fixture.open(t)
	webhooktest.SendConversation(t, h, "om_before_grant", "oc_example", "", "", command)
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

	fixture.taskIDs = []string{webhooktest.TaskID}
	h, bot := fixture.open(t)
	host := h.ChatHost()
	if result, code, err := host.CallOperation(ctx, turn.Key, ports.OpStatus); err != nil || code != "operation_unknown" || result.OK || reads != 0 {
		t.Fatalf("stale request obtained the new grant: %+v %q, reads %d, err %v", result, code, reads, err)
	}
	worker := chatWorker{runtime: bot, host: host, now: time.Now}
	if !webhooktest.Step(t, worker.step) {
		t.Fatal("worker did not settle the stale status request")
	}
	if rows := statusFixture(t, fixture.dir); len(rows) != 1 || rows[0].State != "rejected" || rows[0].Outcome != "route_changed" {
		t.Fatalf("worker did not reject the stale request: %+v", rows)
	}
	webhooktest.SendConversation(t, h, "om_after_grant", "oc_example", "", "", command)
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
	const taskPath = submitPath + "/" + webhooktest.TaskID
	const command = `/ato op stop {"task_id":"` + webhooktest.TaskID + `"}`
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
			writeJSON(w, fixtureOK(map[string]string{"task_id": webhooktest.TaskID}))
		case req.Method == http.MethodGet && req.URL.Path == taskPath:
			reads++
			writeJSON(w, fixtureOK(map[string]string{"task_id": webhooktest.TaskID, "repo": "demo", "status": "running"}))
		case req.Method == http.MethodPost && req.URL.Path == taskPath+"/stop":
			writes++
			writeJSON(w, fixtureOK(map[string]string{"task_id": webhooktest.TaskID, "state": "applied"}))
		default:
			t.Fatalf("unexpected task request: %s %s", req.Method, req.URL)
		}
		return w.Result(), nil
	}
	ctx := t.Context()
	h, bot := fixture.open(t)
	webhooktest.SendConversation(t, h, "om_node_a_task", "oc_example", "", "", "/ato run synthetic work")
	if !webhooktest.Step(t, h.Step) {
		t.Fatal("fixture task did not submit")
	}
	webhooktest.SendConversation(t, h, "om_node_a_stop", "oc_example", "", "", command)
	worker := chatWorker{runtime: bot, host: h.ChatHost(), now: time.Now}
	if !webhooktest.Step(t, worker.step) || reads != 1 || writes != 1 {
		t.Fatalf("same-node binding did not authorize the task: reads %d, writes %d", reads, writes)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}

	fixture.node = "node-b"
	h, _ = fixture.open(t)
	host := h.ChatHost()
	webhooktest.SendConversation(t, h, "om_node_b_stop", "oc_example", "", "", command)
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
