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
