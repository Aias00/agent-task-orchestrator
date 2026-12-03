package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	rest "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
)

const (
	followupOwnerToken = "feishu-fixture-personal"
	followupOtherToken = "feishu-fixture-other"
	followupChatTarget = "tenant_example/cli_example/oc_example"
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

func (f followupFixture) settings(t *testing.T) settings {
	cfg := conversationSettings(t)
	cfg.feishu.acceptGroupText = true
	cfg.endpoint = "http://127.0.0.1:8765" + submitPath
	cfg.token = fixtureBearer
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

func TestFeishuAuthorizedFollowupAssociation(t *testing.T) {
	f := newFollowupFixture(t)
	cfg := f.settings(t)
	dir := filepath.Join(t.TempDir(), "state")
	db := openFixtureStore(t, dir, cfg.endpoint)
	h := newIngress(db, cfg)
	h.ato.client.Transport = staticTransport(f.transport)
	var replies []replyIntent
	msg := &conversationWorker{store: db, cfg: cfg, ato: h.ato, now: time.Now, send: func(_ context.Context, r replyIntent) (string, string) {
		replies = append(replies, r)
		return r.id + "_receipt", "sent"
	}}
	sendConversation(t, h, "om_topic", "oc_example", "", "", "跟进 "+fixtureTaskID)
	row := statusFixture(t, dir)[0]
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
		before := len(replies)
		if !stepFixture(t, msg.step) || !stepFixture(t, msg.step) || len(replies) != before+1 ||
			!strings.Contains(replies[before].text, want) || strings.Contains(replies[before].text, "FIXTURE_PRIVATE") {
			t.Fatalf("want %q from pending callback, got %+v", want, replies[before:])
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
	if stepFixture(t, msg.step) {
		t.Fatal("provider replay repeated an append")
	}
	sendConversation(t, h, "om_revoked_before_reply", "oc_example", "om_topic", "om_topic", "补充 "+fixtureTaskID+" 待核对")
	if !stepFixture(t, msg.step) {
		t.Fatal("append was not handled")
	}
	postAssociation(t, h, followupOtherToken, associationRequest{Action: "revoke", ID: b.ID}, http.StatusNotFound)
	revoke := postAssociation(t, h, followupOwnerToken, associationRequest{Action: "revoke", ID: b.ID}, http.StatusOK)
	if revoke.Revoked == 0 {
		t.Fatal("missing revocation receipt")
	}
	if err := db.close(); err != nil {
		t.Fatal(err)
	}
	db = openFixtureStore(t, dir, cfg.endpoint)
	h, msg.store = newIngress(db, cfg), db
	h.ato.client.Transport = staticTransport(f.transport)
	if !stepFixture(t, msg.step) || replies[len(replies)-1].text != followupDenied {
		t.Fatalf("revoked grant disclosed its receipt: %+v", replies)
	}
	sendConversation(t, h, "om_after_revoke", "oc_example", "om_topic", "om_topic", "补充 "+fixtureTaskID+" 授权已撤销")
	expectReply(followupDenied)
	res, ok := h.ato.taskRequest(t.Context(), http.MethodGet, fixtureTaskID, "/inputs", "", nil, maxReceiptBytes)
	var inputs struct {
		StoredRevision ports.Revision `json:"stored_revision"`
		Items          []struct {
			Actor string `json:"actor"`
		} `json:"inputs"`
	}
	if !ok || !res.OK || !decodeObject(res.Data, &inputs) || inputs.StoredRevision != 2 {
		t.Fatalf("expected exactly two stored appends: %+v %s", inputs, res.Data)
	}
	if len(inputs.Items) != 2 || inputs.Items[0].Actor != "receiver" {
		t.Fatalf("append impersonated the owner: %+v", inputs.Items)
	}
}

func TestFeishuAuthorizedFollowupOutbox(t *testing.T) {
	f := newFollowupFixture(t)
	const basePath = "/cluster"
	f.handler = (&rest.Service{ConfigSource: f.config.Current, Gateway: f.core.Gateway, BasePath: basePath,
		Ops: catalog.ServerOperations(ports.LocalAuthority, false)}).NewHandler()
	dir := filepath.Join(t.TempDir(), "state")
	t.Setenv("OUTBOX_ATO_TOKEN", fixtureBearer)
	t.Setenv("OUTBOX_ENCRYPT_KEY", fixtureKey)
	t.Setenv("OUTBOX_VERIFY_TOKEN", fixtureToken)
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
	ato.client.Transport = staticTransport(f.transport)
	q, err := f.core.Local.OpenQuestion(t.Context(), ports.Question{TaskID: fixtureTaskID, Kind: "question", Text: "FIXTURE_PRIVATE_QUESTION"}, nil)
	if err != nil || q.Occurrence == nil {
		t.Fatalf("open question: %+v %v", q, err)
	}
	subscribe := func(requestID string) ports.NotificationRoute {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"task_id": fixtureTaskID, "channel": "feishu", "target": followupChatTarget, "events": []string{"question", "stopped"}})
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8765"+basePath+routeAPI, strings.NewReader(string(body)))
		r.Header.Set("Authorization", "Bearer "+fixtureBearer)
		r.Header.Set("Idempotency-Key", requestID)
		result := httptest.NewRecorder()
		f.handler.ServeHTTP(result, r)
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
	enrolled := f.config.Current()
	for _, name := range []ports.PrincipalID{"owner", "receiver"} {
		p := enrolled.Principals[name]
		p.NotificationTargets = map[ports.NotificationChannel][]string{ports.ChannelFeishu: {followupChatTarget}}
		enrolled.Principals[name] = p
	}
	f.config.Swap(enrolled)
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
		return f.transport(r)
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
		_, err := f.core.Local.RecordAnswer(t.Context(), q.TaskID, ports.AnswerRequest{
			QuestionID: q.ID, OccurrenceID: q.Occurrence.ID, Answer: "fixture answer",
			Actor: ports.Caller{Principal: "owner", Origin: ports.OriginREST},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	answer(q)
	q, err = f.core.Local.OpenQuestion(t.Context(), ports.Question{TaskID: fixtureTaskID, Kind: "question", Text: "second synthetic question"}, nil)
	if err != nil || q.Occurrence == nil {
		t.Fatalf("open second question: %+v %v", q, err)
	}
	ato.client.Transport = staticTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Query().Get("attempt_id") != "" {
			answer(q)
		}
		return f.transport(r)
	})
	poll()
	if sent != 1 {
		t.Fatalf("stale occurrence was sent after Begin: %d", sent)
	}
	ato.client.Transport = staticTransport(f.transport)
	stop := ports.StopRequest{TaskID: fixtureTaskID}
	if _, err := f.core.Local.RequestStop(t.Context(), stop); err != nil {
		t.Fatal(err)
	}
	if err := f.core.Local.SettleStop(t.Context(), stop, ports.ProcessAbsent); err != nil {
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

func TestFeishuAuthorizedFollowupTopics(t *testing.T) {
	cfg := chatFixture(t)
	cfg.feishu = fixtureFeishu()
	cfg.feishu.acceptGroupText = true
	cfg.routes = map[string]route{"oc_example": fixtureRoute(t, fixtureSpec)}
	cfg.directRoutes = map[string]route{"ou_sender": fixtureRoute(t, fixtureSpec)}
	dir := filepath.Join(t.TempDir(), "state")
	db := openFixtureStore(t, dir, cfg.endpoint)
	h := newIngress(db, cfg)
	private := func(id, parent, text string) {
		t.Helper()
		raw := strings.NewReplacer("om_example", id, "oc_example", "oc_private", quotedGroup, quotedPrivate, `"message_type":`,
			fmt.Sprintf(`"parent_id":%q,"message_type":`, parent)).Replace(fixtureEvent(t, id, text))
		if got := sendFixture(h, encryptFixture(t, raw), true); got.Code != http.StatusOK {
			t.Fatalf("private callback failed: %d", got.Code)
		}
	}
	private("om_first", "", "决定：保留旧接口")
	private("om_next", "", "继续讨论")
	private("om_reset", "", "换个话题")
	private("om_second", "", "新的讨论")
	private("om_return", "om_first", "回到旧话题")
	sendConversation(t, h, "om_group_a", "oc_example", "", "", "备选：FIXTURE_PRIVATE_LOG")
	sendConversation(t, h, "om_group_b", "oc_example", "", "", "新群话题")
	sendConversation(t, h, "om_group_c", "oc_example", "", "om_group_a", "接着聊")
	topics := make(map[string]string)
	for _, row := range statusFixture(t, dir) {
		topics[row.MessageID] = row.Conversation
	}
	if topics["om_first"] == "" || topics["om_first"] != topics["om_next"] || topics["om_first"] != topics["om_return"] ||
		topics["om_first"] == topics["om_reset"] || topics["om_reset"] != topics["om_second"] ||
		topics["om_group_a"] == "" || topics["om_group_a"] == topics["om_group_b"] || topics["om_group_a"] != topics["om_group_c"] {
		t.Fatalf("incorrect topic routing: %+v", topics)
	}
	var raw, summary string
	if err := db.db.QueryRow(`SELECT j.source_text,f.items FROM jobs j JOIN feishu_summaries f ON f.key=j.key WHERE j.message_id='om_group_a'`).
		Scan(&raw, &summary); err != nil || !strings.Contains(raw, "FIXTURE_PRIVATE_LOG") ||
		!strings.Contains(summary, "om_group_a") || strings.Contains(summary, "FIXTURE_PRIVATE_LOG") {
		t.Fatalf("incorrect source or shared summary %q %q %v", raw, summary, err)
	}
}

func TestFeishuAuthorizedFollowupCutover(t *testing.T) {
	cfg := chatFixture(t)
	cfg.feishu = fixtureFeishu()
	cfg.feishu.acceptGroupText = true
	cfg.routes = map[string]route{"oc_example": fixtureRoute(t, fixtureSpec)}
	db := openFixtureStore(t, filepath.Join(t.TempDir(), "state"), cfg.endpoint)
	callbacks := newIngress(db, cfg)
	sendConversation(t, callbacks, "om_pending_legacy", "oc_example", "", "", "/ato run synthetic work")
	submit := worker{db, func(context.Context, job) outcome { return outcome{state: submitted, taskID: fixtureTaskID} }, time.Now}
	messaging := conversationWorker{cfg: cfg, store: db, now: time.Now, send: func(context.Context, replyIntent) (string, string) {
		return "om_acceptance_receipt", "sent"
	}}
	if !stepFixture(t, submit.step) || !stepFixture(t, messaging.stepReply) {
		t.Fatal("legacy task fixture did not reach its completion watch")
	}
	watch, err := db.dueCompletion(t.Context(), time.Now())
	if err != nil || watch.key == "" {
		t.Fatalf("missing legacy completion watch: %+v %v", watch, err)
	}
	cfg.notificationOutbox = true
	chat := chatWorker{cfg: cfg, store: db, now: time.Now}
	if stepFixture(t, chat.stepCompletion) {
		t.Fatal("legacy completion polling remained active during outbox mode")
	}
	if _, err := db.db.Exec(`INSERT INTO feishu_notice_receipts(route_id,delivery_id,attempt_id,task_id,target,kind,state)
		VALUES ('synthetic-route','synthetic-delivery','synthetic-attempt',?,?,'completed','uncertain')`, fixtureTaskID, followupChatTarget); err != nil {
		t.Fatal(err)
	}
	chat.cfg.notificationOutbox = false
	if stepFixture(t, chat.stepCompletion) {
		t.Fatal("legacy rollback retried a potentially sent outbox completion")
	}
	if err := db.finishCompletion(t.Context(), watch, "旧终态回信", time.Now()); err != nil {
		t.Fatal(err)
	}
	messaging.send = func(context.Context, replyIntent) (string, string) {
		t.Fatal("rollback delivered an already queued legacy reply for an uncertain outbox delivery")
		return "", ""
	}
	if !stepFixture(t, messaging.stepReply) {
		t.Fatal("the queued legacy reply was not resolved on rollback")
	}
}
