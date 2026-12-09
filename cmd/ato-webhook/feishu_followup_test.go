package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/chatbot"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	rest "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
	"github.com/Aias00/agent-task-orchestrator/internal/webhook"
)

const (
	followupOwnerToken = "feishu-fixture-personal"
	followupOtherToken = "feishu-fixture-other"
	followupChatTarget = "tenant_example/cli_example/oc_example"
	followupDenied     = "当前会话无法操作该任务。"
)

type followupFixture struct {
	core    *host.Services
	config  *auth.ConfigStore
	handler http.Handler
}

func newFollowupFixture(t *testing.T) followupFixture {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", filepath.Join(dir, "home"))
	t.Setenv("ATO_HOME", filepath.Join(dir, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(dir, "codex"))
	t.Setenv("ATO_REPO_ROOT", "")
	if _, err := host.Maintenance(t.Context(), host.LayoutFromEnv(), "initialize", "local"); err != nil {
		t.Fatal(err)
	}
	core, err := host.Bootstrap(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = core.Close() })
	repo := ports.Repository{Alias: "demo", Key: ports.RepoKey(filepath.Join(dir, "repo", ".git")), Root: filepath.Join(dir, "repo")}
	personal := auth.Principal{Name: "owner", Token: followupOwnerToken, Authority: ports.LocalAuthority,
		Personal: true, Scopes: map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeControl: true, ports.ScopeHuman: true},
		Repos: map[ports.RepoAlias]bool{"demo": true}, FeishuFollowupTargets: []string{followupChatTarget}}
	second := personal
	second.Name, second.Token = "other", followupOtherToken
	service := auth.Principal{Name: "receiver", Token: fixtureBearer, Authority: ports.LocalAuthority,
		Scopes: map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeControl: true}, FeishuOperator: "owner",
		Repos: map[ports.RepoAlias]bool{"demo": true}, FeishuFollowupTargets: []string{followupChatTarget}}
	cfg := auth.NewConfigStore(auth.Config{
		AllowedHosts: map[string]bool{"127.0.0.1:8765": true},
		Repositories: map[ports.RepoAlias]ports.Repository{"demo": repo}, MaxBodyBytes: 1 << 20,
		Principals: map[ports.PrincipalID]auth.Principal{"owner": personal, "other": second, "receiver": service},
	})
	if err := core.ConfigureLocal(cfg.Current()); err != nil {
		t.Fatal(err)
	}
	document := ports.JSONDocument(`{"worker_contract":{"objective":"FIXTURE_PRIVATE_TASK","acceptance":[]}}`)
	if _, err := core.Local.CreateTask(t.Context(), ports.TaskCreation{Task: ports.TaskRecord{
		Summary: ports.TaskSummary{Task: ports.TaskBinding{ID: fixtureTaskID, Kind: ports.StandaloneTask, Repository: repo}},
		Spec:    ports.FrozenSpec{Document: document, Base: ports.GitOID(strings.Repeat("a", 40)), Digest: contract.SHA256(document)},
	}}); err != nil {
		t.Fatal(err)
	}
	h := (&rest.Service{ConfigSource: cfg.Current, Gateway: core.Gateway,
		Ops: catalog.ServerOperations(ports.LocalAuthority, false)}).NewHandler()
	return followupFixture{core: core, config: cfg, handler: h}
}

func (f followupFixture) transport(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	return w.Result(), nil
}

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

type passThroughFollowupRuntime struct {
	webhook.ChatRuntime
	observe func(webhook.ChatReply)
}

func (r passThroughFollowupRuntime) FollowupReply(_ context.Context, _ webhook.ChatHost, reply webhook.ChatReply) (string, error) {
	r.observe(reply)
	return reply.Text, nil
}

type unprefixedFollowupRuntime struct{ passThroughFollowupRuntime }

func (r unprefixedFollowupRuntime) Followup(ctx context.Context, host webhook.ChatHost, c webhook.ChatControl, now time.Time) (webhook.ChatControl, webhook.ChatControlResult, error) {
	c, result, err := r.ChatRuntime.Followup(ctx, host, c, now)
	if result.Code == "followup_input_stored" {
		result.Code = "input_stored"
	}
	return c, result, err
}

type inputDeliveryProbe struct {
	webhook.ChatRuntime
	observeControl func(context.Context, webhook.ChatHost, webhook.ChatControl)
	observeReply   func(context.Context, webhook.ChatHost, webhook.ChatReply)
}

func (r inputDeliveryProbe) Followup(ctx context.Context, host webhook.ChatHost, c webhook.ChatControl, now time.Time) (webhook.ChatControl, webhook.ChatControlResult, error) {
	r.observeControl(ctx, host, c)
	return r.ChatRuntime.Followup(ctx, host, c, now)
}

func (r inputDeliveryProbe) FollowupReply(ctx context.Context, host webhook.ChatHost, reply webhook.ChatReply) (string, error) {
	r.observeReply(ctx, host, reply)
	return r.ChatRuntime.FollowupReply(ctx, host, reply)
}

func TestFeishuAppendOnlyReplyGetsItsOwnInputDelivery(t *testing.T) {
	f := newFollowupFixture(t)
	const taskURL = "http://127.0.0.1:8765/api/v1/tasks/" + fixtureTaskID
	addInput := func(key string, args map[string]string) ports.InputRecord {
		t.Helper()
		body, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, taskURL+"/inputs", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+followupOwnerToken)
		req.Header.Set("Idempotency-Key", key)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, req)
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
	var statusReads, surfaceReads, appendControls, formatted int
	fixture := newReceiverFixture(t, func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet && req.URL.String() == taskURL {
			statusReads++
			res := httptest.NewRecorder()
			data := json.RawMessage(`{"task_id":"` + fixtureTaskID + `","repo":"demo","status":"running",` +
				`"parent_task_id":"task-00000000000000000000000000000009","product":{"product_id":"product-00000000000000000000000000000009"},` +
				`"checks":[{"state":"passed"}]}`)
			if err := json.NewEncoder(res).Encode(ports.Envelope[json.RawMessage]{SchemaVersion: ports.EnvelopeVersion, OK: true, Data: &data}); err != nil {
				t.Fatal(err)
			}
			return res.Result(), nil
		}
		res, err := f.transport(req)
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
	assertNoStatus := func(ctx context.Context, host webhook.ChatHost) {
		t.Helper()
		if status, allowed := host.AssociatedStatus(ctx); allowed || !reflect.DeepEqual(status, webhook.TaskStatus{}) {
			t.Fatalf("append-only runtime obtained task status: %+v, allowed %t", status, allowed)
		}
	}
	h := fixture.openWithChat(t, func(cfg webhook.ChatConfig) (webhook.ChatRuntime, error) {
		runtime, err := chatbot.New(cfg)
		return inputDeliveryProbe{
			ChatRuntime: runtime,
			observeControl: func(ctx context.Context, host webhook.ChatHost, c webhook.ChatControl) {
				if c.Kind == "input" {
					appendControls++
					assertNoStatus(ctx, host)
				}
			},
			observeReply: func(ctx context.Context, host webhook.ChatHost, reply webhook.ChatReply) {
				formatted++
				delivery, err := host.AssociatedInputDelivery(ctx)
				if err != nil || delivery != (webhook.ChatInputDelivery{Revision: 3}) || reply.InputRevision != delivery.Revision {
					t.Fatalf("expected the acknowledged input's delivery facts: %+v, reply %+v, err %v", delivery, reply, err)
				}
				assertNoStatus(ctx, host)
				payload, err := json.Marshal([]any{reply, delivery})
				if err != nil || bytes.Contains(payload, []byte(unrelated.ID)) || bytes.Contains(payload, []byte(unrelated.Digest)) ||
					bytes.Contains(payload, []byte(unrelated.Actor)) || bytes.Contains(payload, []byte(unrelated.Text)) {
					t.Fatalf("extension obtained unrelated input metadata: %s (%v)", payload, err)
				}
			},
		}, err
	})
	sendConversation(t, h, "om_topic", "oc_example", "", "", "跟进 "+fixtureTaskID)
	topic := statusFixture(t, fixture.dir)[0]
	grant := postAssociation(t, h, followupOwnerToken, associationRequest{Action: "grant", RequestID: "delivery-append",
		Conversation: topic.Conversation, SourceKey: topic.Key, Task: fixtureTaskID, Repo: "demo", Append: true}, http.StatusOK)
	if !grant.Append || grant.Query || !stepFixture(t, h.Step) || !stepFixture(t, h.Step) {
		t.Fatal("append-only association fixture failed")
	}
	before := len(fixture.replies)
	sendConversation(t, h, "om_delivery", "oc_example", "om_topic", "om_topic", "补充 "+fixtureTaskID+" 输入内容")
	if !stepFixture(t, h.Step) || !stepFixture(t, h.Step) || appendControls != 1 || statusReads != 1 || formatted != 1 || surfaceReads == 0 || len(fixture.replies) != before+1 ||
		!strings.Contains(fixture.replies[before], "修订 3") || strings.Contains(fixture.replies[before], "撤回") {
		t.Fatalf("unexpected append: controls %d, status reads %d, formatted %d, surface reads %d, replies %q",
			appendControls, statusReads, formatted, surfaceReads, fixture.replies[before:])
	}
}

func TestFeishuAuthorizedFollowupAssociation(t *testing.T) {
	f := newFollowupFixture(t)
	fixture := newReceiverFixture(t, f.transport)
	h := fixture.open(t)
	sendConversation(t, h, "om_topic", "oc_example", "", "", "跟进 "+fixtureTaskID)
	row := statusFixture(t, fixture.dir)[0]
	grant := associationRequest{Action: "grant", RequestID: "followup-read", Conversation: row.Conversation,
		SourceKey: row.Key, Task: fixtureTaskID, Repo: "demo", Query: true}
	postAssociation(t, h, fixtureBearer, grant, http.StatusNotFound)
	postAssociation(t, h, followupOtherToken, grant, http.StatusNotFound)
	a := postAssociation(t, h, followupOwnerToken, grant, http.StatusOK)
	if a.ID == "" || a.Operator != "owner" || a.Service != "receiver" || !a.Query || a.Append {
		t.Fatalf("bad grant receipt: %+v", a)
	}
	if replay := postAssociation(t, h, followupOwnerToken, grant, http.StatusOK); replay.ID != a.ID {
		t.Fatalf("grant replay changed receipt: %+v", replay)
	}

	expectReply := func(want string) {
		t.Helper()
		before := len(fixture.replies)
		if !stepFixture(t, h.Step) || !stepFixture(t, h.Step) || len(fixture.replies) != before+1 ||
			!strings.Contains(fixture.replies[before], want) || strings.Contains(fixture.replies[before], "FIXTURE_PRIVATE") {
			t.Fatalf("want %q from pending callback, got %+v", want, fixture.replies[before:])
		}
	}
	expectReply(followupDenied) // Grant cannot retroactively authorize an already admitted callback.
	sendConversation(t, h, "om_status", "oc_example", "om_topic", "om_topic", "跟进 "+fixtureTaskID)
	expectReply("当前状态为")
	sendConversation(t, h, "om_other_topic", "oc_example", "", "", "跟进 "+fixtureTaskID)
	expectReply(followupDenied)
	sendConversation(t, h, "om_other_chat", "oc_other", "om_topic", "om_topic", "跟进 "+fixtureTaskID)
	expectReply(followupDenied)
	sendConversation(t, h, "om_no_append", "oc_example", "om_topic", "om_topic", "补充 "+fixtureTaskID+" 输入内容")
	expectReply(followupDenied)

	current := f.config.Current()
	owner := current.Principals["owner"]
	owner.Scopes = map[ports.Scope]bool{ports.ScopeRead: true}
	current.Principals["owner"] = owner
	f.config.Swap(current)
	appendGrant := grant
	appendGrant.RequestID, appendGrant.Append, appendGrant.Query = "followup-append", true, false
	postAssociation(t, h, followupOwnerToken, appendGrant, http.StatusNotFound)
	owner.Scopes = map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeControl: true, ports.ScopeHuman: true}
	current.Principals["owner"] = owner
	f.config.Swap(current)
	b := postAssociation(t, h, followupOwnerToken, appendGrant, http.StatusOK)
	if b.ID == a.ID || b.Query || !b.Append {
		t.Fatalf("expected append-only replacement: %+v", b)
	}
	original := postAssociation(t, h, followupOwnerToken, grant, http.StatusOK)
	if original.Revoked == 0 {
		t.Fatal("replacement left the original grant active")
	}
	sendConversation(t, h, "om_append_only_status", "oc_example", "om_topic", "om_topic", "跟进 "+fixtureTaskID)
	expectReply(followupDenied)
	for range 2 {
		sendConversation(t, h, "om_append", "oc_example", "om_topic", "om_topic", "补充 "+fixtureTaskID+" 输入内容")
	}
	expectReply("已保存补充材料，修订 1")
	if stepFixture(t, h.Step) {
		t.Fatal("provider replay repeated an append")
	}
	sendConversation(t, h, "om_revoked_before_reply", "oc_example", "om_topic", "om_topic", "补充 "+fixtureTaskID+" 待核对")
	if !stepFixture(t, h.Step) {
		t.Fatal("append was not handled")
	}
	postAssociation(t, h, followupOtherToken, associationRequest{Action: "revoke", ID: b.ID}, http.StatusNotFound)
	revoke := postAssociation(t, h, followupOwnerToken, associationRequest{Action: "revoke", ID: b.ID}, http.StatusOK)
	if revoke.Revoked == 0 {
		t.Fatal("missing revocation receipt")
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	disclosures := 0
	h = fixture.openWithChat(t, func(cfg webhook.ChatConfig) (webhook.ChatRuntime, error) {
		runtime, err := chatbot.New(cfg)
		return passThroughFollowupRuntime{runtime, func(webhook.ChatReply) { disclosures++ }}, err
	})
	before := len(fixture.replies)
	if !stepFixture(t, h.Step) || disclosures != 0 || !slices.Equal(fixture.replies[before:], []string{followupDenied}) {
		t.Fatalf("revoked grant disclosed its receipt: %+v", fixture.replies)
	}
	sendConversation(t, h, "om_after_revoke", "oc_example", "om_topic", "om_topic", "补充 "+fixtureTaskID+" 授权已撤销")
	expectReply(followupDenied)
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8765/api/v1/tasks/"+fixtureTaskID+"/inputs", nil)
	req.Header.Set("Authorization", "Bearer "+fixtureBearer)
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, req)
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
	f := newFollowupFixture(t)
	fixture := newReceiverFixture(t, f.transport)
	var h *webhook.Receiver
	var grant association
	formatted := 0
	h = fixture.openWithChat(t, func(cfg webhook.ChatConfig) (webhook.ChatRuntime, error) {
		runtime, err := chatbot.New(cfg)
		return passThroughFollowupRuntime{runtime, func(reply webhook.ChatReply) {
			if reply.Outcome != "followup_input_stored" || reply.InputRevision != 1 || !strings.Contains(reply.Text, "已保存补充材料") {
				t.Fatalf("unexpected formatted receipt: %+v", reply)
			}
			formatted++
			postAssociation(t, h, followupOwnerToken, associationRequest{Action: "revoke", ID: grant.ID}, http.StatusOK)
		}}, err
	})
	sendConversation(t, h, "om_topic", "oc_example", "", "", "跟进 "+fixtureTaskID)
	topic := statusFixture(t, fixture.dir)[0]
	grant = postAssociation(t, h, followupOwnerToken, associationRequest{Action: "grant", RequestID: "format-append",
		Conversation: topic.Conversation, SourceKey: topic.Key, Task: fixtureTaskID, Repo: "demo", Append: true}, http.StatusOK)
	if !stepFixture(t, h.Step) || !stepFixture(t, h.Step) {
		t.Fatal("topic callback did not settle")
	}
	before := len(fixture.replies)
	sendConversation(t, h, "om_append", "oc_example", "om_topic", "om_topic", "补充 "+fixtureTaskID+" 输入内容")
	if !stepFixture(t, h.Step) || !stepFixture(t, h.Step) || formatted != 1 || !slices.Equal(fixture.replies[before:], []string{followupDenied}) {
		t.Fatalf("revocation during formatting leaked or lost the denial: formatted %d, replies %q", formatted, fixture.replies[before:])
	}
}

func TestFeishuRevokedAssociationWithUnprefixedOutcome(t *testing.T) {
	f := newFollowupFixture(t)
	fixture := newReceiverFixture(t, f.transport)
	disclosures := 0
	h := fixture.openWithChat(t, func(cfg webhook.ChatConfig) (webhook.ChatRuntime, error) {
		runtime, err := chatbot.New(cfg)
		return unprefixedFollowupRuntime{passThroughFollowupRuntime{runtime, func(webhook.ChatReply) { disclosures++ }}}, err
	})
	sendConversation(t, h, "om_topic", "oc_example", "", "", "跟进 "+fixtureTaskID)
	topic := statusFixture(t, fixture.dir)[0]
	grant := postAssociation(t, h, followupOwnerToken, associationRequest{Action: "grant", RequestID: "unprefixed-append",
		Conversation: topic.Conversation, SourceKey: topic.Key, Task: fixtureTaskID, Repo: "demo", Append: true}, http.StatusOK)
	if !stepFixture(t, h.Step) || !stepFixture(t, h.Step) {
		t.Fatal("topic callback did not settle")
	}
	before := len(fixture.replies)
	sendConversation(t, h, "om_input", "oc_example", "om_topic", "om_topic", "补充 "+fixtureTaskID+" 待核对")
	if !stepFixture(t, h.Step) {
		t.Fatal("append was not handled")
	}
	rows := statusFixture(t, fixture.dir)
	if !slices.ContainsFunc(rows, func(row webhook.Status) bool {
		return row.MessageID == "om_input" && row.Outcome == "input_stored" && row.ReplyState == "pending"
	}) {
		t.Fatalf("extension did not queue a receipt with an unprefixed outcome: %+v", rows)
	}
	postAssociation(t, h, followupOwnerToken, associationRequest{Action: "revoke", ID: grant.ID}, http.StatusOK)
	if !stepFixture(t, h.Step) || disclosures != 0 || !slices.Equal(fixture.replies[before:], []string{followupDenied}) {
		t.Fatalf("revoked input receipt was disclosed: extension calls=%d, replies=%q", disclosures, fixture.replies[before:])
	}
}

func stepFixture(t *testing.T, step func(context.Context) (bool, error)) bool {
	t.Helper()
	worked, err := step(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return worked
}

func TestCoreOnlyRestartReportsInterruptedFeishuAppendAsUncertain(t *testing.T) {
	f := newFollowupFixture(t)
	fixture := newReceiverFixture(t, f.transport)
	h := fixture.open(t)
	sendConversation(t, h, "om_topic", "oc_example", "", "", "跟进 "+fixtureTaskID)
	topic := statusFixture(t, fixture.dir)[0]
	postAssociation(t, h, followupOwnerToken, associationRequest{Action: "grant", RequestID: "restart-append",
		Conversation: topic.Conversation, SourceKey: topic.Key, Task: fixtureTaskID, Repo: "demo", Append: true}, http.StatusOK)
	if !stepFixture(t, h.Step) || !stepFixture(t, h.Step) {
		t.Fatal("topic callback did not settle")
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	appends := 0
	fixture.transport = func(req *http.Request) (*http.Response, error) {
		res, err := f.transport(req)
		if req.Method == http.MethodPost && req.URL.Path == "/api/v1/tasks/"+fixtureTaskID+"/inputs" {
			if err != nil || res.StatusCode < 200 || res.StatusCode >= 300 {
				t.Fatalf("ATO did not commit the interrupted append: %v %v", res, err)
			}
			appends++
			cancel()
		}
		return res, err
	}
	sendConversation(t, h, "om_interrupted", "oc_example", "om_topic", "om_topic", "补充 "+fixtureTaskID+" 待核对")
	if _, err := h.Step(ctx); !errors.Is(err, context.Canceled) || appends != 1 {
		t.Fatalf("expected cancellation after one committed append: %d %v", appends, err)
	}
	for _, row := range statusFixture(t, fixture.dir) {
		if row.MessageID == "om_interrupted" && row.State != "in_flight" {
			t.Fatalf("expected a reserved append on disk: %+v", row)
		}
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	h = fixture.openWithChat(t, nil)
	if !stepFixture(t, h.Step) || !stepFixture(t, h.Step) || appends != 1 {
		t.Fatal("core-only recovery did not settle and report the interrupted append once")
	}
	for _, row := range statusFixture(t, fixture.dir) {
		if row.MessageID == "om_interrupted" {
			if row.State != "uncertain" || !row.Ambiguous || row.TaskID != fixtureTaskID ||
				row.Outcome != "followup_input_unconfirmed" || row.ReplyState != "sent" ||
				!strings.Contains(fixture.replies[len(fixture.replies)-1], "无法确认补充材料是否已保存") {
				t.Fatalf("core-only restart lost uncertainty: %+v, replies %q", row, fixture.replies)
			}
			return
		}
	}
	t.Fatal("interrupted append is missing from status")
}
