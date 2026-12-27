package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/webhook"
	"github.com/Aias00/agent-task-orchestrator/internal/webhook/webhooktest"
)

const (
	followupDenied = "当前会话无法操作该任务。"
)

type associationRequest struct {
	Action       string `json:"action"`
	RequestID    string `json:"request_id"`
	Conversation string `json:"conversation_id"`
	SourceKey    string `json:"source_key"`
	Task         string `json:"task_id"`
	Repo         string `json:"repo"`
	Query        bool   `json:"query"`
	Append       bool   `json:"append"`
	ID           string `json:"association_id"`
}

type association struct {
	ID           string            `json:"association_id"`
	Conversation string            `json:"conversation_id"`
	SourceKey    string            `json:"source_key"`
	Task         string            `json:"task_id"`
	Repo         string            `json:"repo"`
	Project      ports.ProjectID   `json:"project_id,omitempty"`
	Node         string            `json:"node,omitempty"`
	Operator     ports.PrincipalID `json:"operator"`
	Service      ports.PrincipalID `json:"service"`
	Query        bool              `json:"query"`
	Append       bool              `json:"append"`
	Created      int64             `json:"created_at_unix_ms"`
	Revoked      int64             `json:"revoked_at_unix_ms,omitempty"`
}

const associationPath = "/manage/feishu/associations"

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

func TestFeishuAppendOnlyReplyGetsItsOwnInputDelivery(t *testing.T) {
	f := webhooktest.NewFollowup(t)
	const taskURL = "http://127.0.0.1:8765/api/v1/tasks/" + webhooktest.TaskID
	addInput := func(key string, args map[string]string) ports.InputRecord {
		t.Helper()
		body, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, taskURL+"/inputs", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+webhooktest.OwnerToken)
		req.Header.Set("Idempotency-Key", key)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		f.Handler.ServeHTTP(w, req)
		var res struct {
			OK   bool
			Data ports.InputRecord
		}
		if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil || !res.OK || res.Data.ID == "" {
			t.Fatalf("could not seed input: %d %s", w.Code, w.Body)
		}
		return res.Data
	}
	unrelated := addInput("unrelated-input", map[string]string{"text": "FIXTURE_UNRELATED_MATERIAL"})
	addInput("withdraw-unrelated", map[string]string{"withdraw_input_id": unrelated.ID})
	var statusReads, surfaceReads, accessReads int
	fixture := newReceiverFixture(t, func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet && req.URL.Path == "/api/v1/tasks/"+webhooktest.TaskID+"/feishu-access" {
			accessReads++
		}
		if req.Method == http.MethodGet && req.URL.String() == taskURL {
			statusReads++
			res := httptest.NewRecorder()
			data := json.RawMessage(`{"task_id":"` + webhooktest.TaskID + `","repo":"demo","status":"running",` +
				`"parent_task_id":"task-00000000000000000000000000000009","product":{"product_id":"product-00000000000000000000000000000009"},` +
				`"checks":[{"state":"passed"}]}`)
			if err := json.NewEncoder(res).Encode(ports.Envelope[json.RawMessage]{SchemaVersion: ports.EnvelopeVersion, OK: true, Data: &data}); err != nil {
				t.Fatal(err)
			}
			return res.Result(), nil
		}
		res, err := f.RoundTrip(req)
		if err != nil || req.URL.String() != taskURL+"/surface?details=true" {
			return res, err
		}
		surfaceReads++
		raw, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil || res.StatusCode != http.StatusOK || !bytes.Contains(raw, []byte(unrelated.ID)) ||
			!bytes.Contains(raw, []byte(unrelated.Digest)) || !bytes.Contains(raw, []byte(`"actor":"owner"`)) {
			t.Fatalf("underlying surface lacks unrelated input metadata: %d %s (%v)", res.StatusCode, raw, err)
		}
		res.Body = io.NopCloser(bytes.NewReader(raw))
		return res, nil
	})
	h := fixture.open(t)
	webhooktest.SendConversation(t, h, "om_topic", "oc_example", "", "", "跟进 "+webhooktest.TaskID)
	topic := statusFixture(t, fixture.dir)[0]
	grant := postAssociation(t, h, webhooktest.OwnerToken, associationRequest{Action: "grant", RequestID: "delivery-append",
		Conversation: topic.Conversation, SourceKey: topic.Key, Task: webhooktest.TaskID, Repo: "demo", Append: true}, http.StatusOK)
	if !grant.Append || grant.Query || !webhooktest.Step(t, h.Step) || !webhooktest.Step(t, h.Step) {
		t.Fatal("append-only association fixture failed")
	}
	before := len(fixture.replies)
	webhooktest.SendConversation(t, h, "om_delivery", "oc_example", "om_topic", "om_topic", "补充 "+webhooktest.TaskID+" 输入内容")
	if !webhooktest.Step(t, h.Step) {
		t.Fatal("append did not settle")
	}
	accessReads = 0
	if !webhooktest.Step(t, h.Step) || statusReads != 1 || surfaceReads != 1 || accessReads != 1 || len(fixture.replies) != before+1 {
		t.Fatalf("unexpected append reply: status reads %d, surface reads %d, access reads %d, replies %q",
			statusReads, surfaceReads, accessReads, fixture.replies[before:])
	}
	reply := fixture.replies[before]
	if !strings.Contains(reply, "修订 3") || strings.Contains(reply, "撤回") || strings.Contains(reply, unrelated.Text) ||
		strings.Contains(reply, unrelated.ID) || strings.Contains(reply, string(unrelated.Digest)) || strings.Contains(reply, string(unrelated.Actor)) {
		t.Fatalf("append reply exposed unrelated input or lost its receipt: %q", reply)
	}

}

func TestFeishuAuthorizedFollowupAssociation(t *testing.T) {
	f := webhooktest.NewFollowup(t)
	fixture := newReceiverFixture(t, f.RoundTrip)
	h := fixture.open(t)
	webhooktest.SendConversation(t, h, "om_topic", "oc_example", "", "", "跟进 "+webhooktest.TaskID)
	row := statusFixture(t, fixture.dir)[0]
	grant := associationRequest{Action: "grant", RequestID: "followup-read", Conversation: row.Conversation,
		SourceKey: row.Key, Task: webhooktest.TaskID, Repo: "demo", Query: true}
	postAssociation(t, h, webhooktest.BearerToken, grant, http.StatusNotFound)
	postAssociation(t, h, webhooktest.OtherToken, grant, http.StatusNotFound)
	a := postAssociation(t, h, webhooktest.OwnerToken, grant, http.StatusOK)
	if a.ID == "" || a.Operator != "owner" || a.Service != "receiver" || !a.Query || a.Append {
		t.Fatalf("bad grant receipt: %+v", a)
	}
	if replay := postAssociation(t, h, webhooktest.OwnerToken, grant, http.StatusOK); replay.ID != a.ID {
		t.Fatalf("grant replay changed receipt: %+v", replay)
	}

	expectReply := func(want string) {
		t.Helper()
		before := len(fixture.replies)
		if !webhooktest.Step(t, h.Step) || !webhooktest.Step(t, h.Step) || len(fixture.replies) != before+1 ||
			!strings.Contains(fixture.replies[before], want) || strings.Contains(fixture.replies[before], "FIXTURE_PRIVATE") {
			t.Fatalf("want %q from pending callback, got %+v", want, fixture.replies[before:])
		}
	}
	expectReply(followupDenied) // Grant cannot retroactively authorize an already admitted callback.
	webhooktest.SendConversation(t, h, "om_status", "oc_example", "om_topic", "om_topic", "跟进 "+webhooktest.TaskID)
	expectReply("当前状态为")
	webhooktest.SendConversation(t, h, "om_other_topic", "oc_example", "", "", "跟进 "+webhooktest.TaskID)
	expectReply(followupDenied)
	webhooktest.SendConversation(t, h, "om_other_chat", "oc_other", "om_topic", "om_topic", "跟进 "+webhooktest.TaskID)
	expectReply(followupDenied)
	webhooktest.SendConversation(t, h, "om_no_append", "oc_example", "om_topic", "om_topic", "补充 "+webhooktest.TaskID+" 输入内容")
	expectReply(followupDenied)

	current := f.Config.Current()
	owner := current.Principals["owner"]
	owner.Scopes = map[ports.Scope]bool{ports.ScopeRead: true}
	current.Principals["owner"] = owner
	f.Config.Swap(current)
	appendGrant := grant
	appendGrant.RequestID, appendGrant.Append, appendGrant.Query = "followup-append", true, false
	postAssociation(t, h, webhooktest.OwnerToken, appendGrant, http.StatusNotFound)
	owner.Scopes = map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeControl: true, ports.ScopeHuman: true}
	current.Principals["owner"] = owner
	f.Config.Swap(current)
	b := postAssociation(t, h, webhooktest.OwnerToken, appendGrant, http.StatusOK)
	if b.ID == a.ID || b.Query || !b.Append {
		t.Fatalf("expected append-only replacement: %+v", b)
	}
	original := postAssociation(t, h, webhooktest.OwnerToken, grant, http.StatusOK)
	if original.Revoked == 0 {
		t.Fatal("replacement left the original grant active")
	}
	webhooktest.SendConversation(t, h, "om_append_only_status", "oc_example", "om_topic", "om_topic", "跟进 "+webhooktest.TaskID)
	expectReply(followupDenied)
	for range 2 {
		webhooktest.SendConversation(t, h, "om_append", "oc_example", "om_topic", "om_topic", "补充 "+webhooktest.TaskID+" 输入内容")
	}
	expectReply("已保存补充材料，修订 1")
	if webhooktest.Step(t, h.Step) {
		t.Fatal("provider replay repeated an append")
	}
	webhooktest.SendConversation(t, h, "om_revoked_before_reply", "oc_example", "om_topic", "om_topic", "补充 "+webhooktest.TaskID+" 待核对")
	if !webhooktest.Step(t, h.Step) {
		t.Fatal("append was not handled")
	}
	postAssociation(t, h, webhooktest.OtherToken, associationRequest{Action: "revoke", ID: b.ID}, http.StatusNotFound)
	revoke := postAssociation(t, h, webhooktest.OwnerToken, associationRequest{Action: "revoke", ID: b.ID}, http.StatusOK)
	if revoke.Revoked == 0 {
		t.Fatal("missing revocation receipt")
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	h = fixture.open(t)
	before := len(fixture.replies)
	if !webhooktest.Step(t, h.Step) || !slices.Equal(fixture.replies[before:], []string{followupDenied}) {
		t.Fatalf("revoked grant disclosed its receipt: %+v", fixture.replies)
	}
	webhooktest.SendConversation(t, h, "om_after_revoke", "oc_example", "om_topic", "om_topic", "补充 "+webhooktest.TaskID+" 授权已撤销")
	expectReply(followupDenied)
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8765/api/v1/tasks/"+webhooktest.TaskID+"/inputs", nil)
	req.Header.Set("Authorization", "Bearer "+webhooktest.BearerToken)
	rec := httptest.NewRecorder()
	f.Handler.ServeHTTP(rec, req)
	var res struct {
		OK   bool
		Data json.RawMessage
	}
	ok := rec.Code == http.StatusOK && json.Unmarshal(rec.Body.Bytes(), &res) == nil
	var inputs struct {
		StoredRevision ports.Revision `json:"stored_revision"`
		Items          []struct {
			Actor string `json:"actor"`
		} `json:"inputs"`
	}
	if !ok || !res.OK || json.Unmarshal(res.Data, &inputs) != nil || inputs.StoredRevision != 2 {
		t.Fatalf("expected exactly two stored appends: %+v %s", inputs, res.Data)
	}
	if len(inputs.Items) != 2 || inputs.Items[0].Actor != "receiver" {
		t.Fatalf("append impersonated the owner: %+v", inputs.Items)
	}
}

func TestFeishuRevocationDuringFollowupFormatting(t *testing.T) {
	t.Run("association", func(t *testing.T) { testFeishuRevocationDuringFollowupFormatting(t, false) })
	t.Run("operator grant", func(t *testing.T) { testFeishuRevocationDuringFollowupFormatting(t, true) })
}

func testFeishuRevocationDuringFollowupFormatting(t *testing.T, revokeOperator bool) {
	f := webhooktest.NewFollowup(t)
	fixture := newReceiverFixture(t, f.RoundTrip)
	h := fixture.open(t)
	var grant association
	formatted := 0
	fixture.transport = func(req *http.Request) (*http.Response, error) {
		res, err := f.RoundTrip(req)
		if req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/surface") {
			formatted++
			if revokeOperator {
				current := f.Config.Current()
				owner := current.Principals["owner"]
				owner.Scopes = map[ports.Scope]bool{ports.ScopeRead: true}
				current.Principals["owner"] = owner
				f.Config.Swap(current)
			} else {
				postAssociation(t, h, webhooktest.OwnerToken, associationRequest{Action: "revoke", ID: grant.ID}, http.StatusOK)
			}
		}
		return res, err
	}
	webhooktest.SendConversation(t, h, "om_topic", "oc_example", "", "", "跟进 "+webhooktest.TaskID)
	topic := statusFixture(t, fixture.dir)[0]
	grant = postAssociation(t, h, webhooktest.OwnerToken, associationRequest{Action: "grant", RequestID: "format-append",
		Conversation: topic.Conversation, SourceKey: topic.Key, Task: webhooktest.TaskID, Repo: "demo", Append: true}, http.StatusOK)
	if !webhooktest.Step(t, h.Step) || !webhooktest.Step(t, h.Step) {
		t.Fatal("topic callback did not settle")
	}
	before := len(fixture.replies)
	webhooktest.SendConversation(t, h, "om_append", "oc_example", "om_topic", "om_topic", "补充 "+webhooktest.TaskID+" 输入内容")
	if !webhooktest.Step(t, h.Step) || !webhooktest.Step(t, h.Step) || formatted != 1 || !slices.Equal(fixture.replies[before:], []string{followupDenied}) {
		t.Fatalf("revocation during formatting leaked or lost the denial: formatted %d, replies %q", formatted, fixture.replies[before:])
	}
}

func TestRestartReplaysInterruptedFeishuAppendUsingOriginalKey(t *testing.T) {
	t.Run("task still accepts input", func(t *testing.T) { testRestartReplaysInterruptedFeishuAppend(t, false) })
	t.Run("task stopped accepting input", func(t *testing.T) { testRestartReplaysInterruptedFeishuAppend(t, true) })
}

func testRestartReplaysInterruptedFeishuAppend(t *testing.T, stopBeforeRestart bool) {
	t.Helper()
	const taskURL = "http://127.0.0.1:8765/api/v1/tasks/" + webhooktest.TaskID
	const material = "待核对"
	f := webhooktest.NewFollowup(t)
	fixture := newReceiverFixture(t, f.RoundTrip)
	h := fixture.open(t)
	webhooktest.SendConversation(t, h, "om_topic", "oc_example", "", "", "跟进 "+webhooktest.TaskID)
	topic := statusFixture(t, fixture.dir)[0]
	postAssociation(t, h, webhooktest.OwnerToken, associationRequest{Action: "grant", RequestID: "restart-append",
		Conversation: topic.Conversation, SourceKey: topic.Key, Task: webhooktest.TaskID, Repo: "demo", Append: true}, http.StatusOK)
	if !webhooktest.Step(t, h.Step) || !webhooktest.Step(t, h.Step) {
		t.Fatal("topic callback did not settle")
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	appends := 0
	var appendKey string
	fixture.transport = func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodPost || req.URL.String() != taskURL+"/inputs" {
			return f.RoundTrip(req)
		}
		body, err := io.ReadAll(req.Body)
		req.Body.Close()
		var args struct{ Text string }
		if err != nil || json.Unmarshal(body, &args) != nil || args.Text != material {
			t.Fatalf("append changed the original material: %s (%v)", body, err)
		}
		key := req.Header.Get("Idempotency-Key")
		if key == "" || (appends > 0 && key != appendKey) {
			t.Fatalf("append used key %q, original key %q", key, appendKey)
		}
		req.Body = io.NopCloser(bytes.NewReader(body))
		res, err := f.RoundTrip(req)
		if err != nil || res.StatusCode != http.StatusOK {
			t.Fatalf("ATO did not return the append receipt: %v %v", res, err)
		}
		appends++
		if appends == 1 {
			appendKey = key
			cancel()
		}
		return res, err
	}
	webhooktest.SendConversation(t, h, "om_interrupted", "oc_example", "om_topic", "om_topic", "补充 "+webhooktest.TaskID+" "+material)
	if _, err := h.Step(ctx); !errors.Is(err, context.Canceled) || appends != 1 {
		t.Fatalf("expected cancellation after one committed append: %d %v", appends, err)
	}
	rows, err := webhook.ReadStatus(t.Context(), fixture.dir, appendKey)
	if err != nil || len(rows) != 1 || rows[0].State != "in_flight" || rows[0].MessageID != "om_interrupted" {
		t.Fatalf("expected a reserved append on disk: %+v (%v)", rows, err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	if stopBeforeRestart {
		req := httptest.NewRequest(http.MethodPost, taskURL+"/stop", strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+webhooktest.OwnerToken)
		req.Header.Set("Idempotency-Key", "stop-before-replay")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		f.Handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("could not stop the task before replay: %d %s", rec.Code, rec.Body)
		}
		row, err := f.Core.Local.Task(t.Context(), webhooktest.TaskID)
		if err != nil || row.Summary.State != "stopped" {
			t.Fatalf("expected a stopped task before replay: %s (%v)", row.Summary.State, err)
		}
	}
	before := len(fixture.replies)
	h = fixture.open(t)
	if !webhooktest.Step(t, h.Step) || !webhooktest.Step(t, h.Step) || appends != 2 {
		t.Fatalf("restart did not replay the append exactly once: %d total append requests", appends)
	}
	rows, err = webhook.ReadStatus(t.Context(), fixture.dir, appendKey)
	if err != nil || len(rows) != 1 || rows[0].State != "done" || rows[0].Ambiguous || rows[0].TaskID != webhooktest.TaskID ||
		rows[0].Outcome != "followup_input_stored" || rows[0].ReplyState != "sent" ||
		len(fixture.replies) != before+1 || !strings.Contains(fixture.replies[before], "修订 1") {
		t.Fatalf("restart failed to recover the stored input: %+v (%v), replies %q", rows, err, fixture.replies[before:])
	}
	inputs, err := f.Core.Local.StoredInputs(t.Context(), webhooktest.TaskID)
	if err != nil || len(inputs) != 1 || inputs[0].Key != ports.RequestKey(appendKey) || inputs[0].Revision != 1 || inputs[0].Text != material {
		t.Fatalf("replay did not retain exactly the original input: %+v (%v)", inputs, err)
	}
}
