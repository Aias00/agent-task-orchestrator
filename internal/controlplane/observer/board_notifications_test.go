package observer_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/observer"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/postgres"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	rest "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
)

const (
	fixtureNotificationFeishu = "tenant_fixture/cli_fixture/oc_fixture"
	fixtureNotificationCodex  = "01234567-0123-0123-0123-0123456789ab"
	fixtureNotificationTask   = ports.TaskID("task-00000000000000000000000000000011")
	notificationAPI           = "/api/v1/notification-routes"
)

type boardRouteFixture struct {
	local   *host.Services
	config  *auth.ConfigStore
	handler http.Handler
}

func setupBoardRouteFixture(t *testing.T, origin ...ports.SubmissionOrigin) *boardRouteFixture {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", filepath.Join(dir, "home"))
	t.Setenv("ATO_HOME", filepath.Join(dir, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(dir, "codex"))
	t.Setenv("ATO_REPO_ROOT", "")
	if _, err := host.Maintenance(t.Context(), host.LayoutFromEnv(), "initialize", "local"); err != nil {
		t.Fatal(err)
	}
	alice := auth.Principal{Name: "alice", Token: "route-fixture-alice", Authority: ports.LocalAuthority,
		Personal: true, TaskWorkspaces: true,
		Scopes: map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeControl: true, ports.ScopeHuman: true},
		NotificationTargets: map[ports.NotificationChannel][]string{
			ports.ChannelFeishu: {fixtureNotificationFeishu},
			ports.ChannelCodex:  {fixtureNotificationCodex},
		},
	}
	bob := alice
	bob.Name, bob.Token = "bob", "route-fixture-bob"
	f := &boardRouteFixture{config: auth.NewConfigStore(auth.Config{
		AllowedHosts: map[string]bool{"127.0.0.1:8787": true}, MaxBodyBytes: 1 << 20,
		Principals: map[ports.PrincipalID]auth.Principal{"alice": alice, "bob": bob},
	})}
	f.open(t)
	t.Cleanup(func() {
		if err := f.local.Close(); err != nil {
			t.Error(err)
		}
	})
	document := ports.JSONDocument(`{"worker_contract":{"objective":"SYNTHETIC_PRIVATE_OBJECTIVE","acceptance":[]}}`)
	var source ports.SubmissionOrigin
	var worktree *ports.Worktree
	if len(origin) > 0 {
		source = origin[0]
		worktree = &ports.Worktree{Path: filepath.Join(dir, "synthetic-worktree"), Ref: "refs/heads/ato/" + string(fixtureNotificationTask)}
	}
	if _, err := f.local.Local.CreateTask(t.Context(), ports.TaskCreation{Task: ports.TaskRecord{
		Summary: ports.TaskSummary{Task: ports.TaskBinding{ID: fixtureNotificationTask, Kind: ports.StandaloneTask,
			Repository: contract.WorkspaceRepository(f.local.App.WorkspaceDir, alice.Name, fixtureNotificationTask)}},
		Spec:   ports.FrozenSpec{Document: document, Base: ports.GitOID(strings.Repeat("a", 40)), Digest: contract.SHA256(document)},
		Origin: source, Worktree: worktree,
	}}); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *boardRouteFixture) open(t *testing.T) {
	t.Helper()
	local, err := host.Bootstrap(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := local.ConfigureLocal(f.config.Current()); err != nil {
		_ = local.Close()
		t.Fatal(err)
	}
	f.local = local
	f.handler = (&rest.Service{ConfigSource: f.config.Current, Gateway: local.Gateway,
		Ops: catalog.ServerOperations(ports.LocalAuthority, false)}).NewHandler()
}

func routeRequest(f *boardRouteFixture, actor, method, url, key, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "http://127.0.0.1:8787"+url, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+f.config.Current().Principals[ports.PrincipalID(actor)].Token)
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	reply := httptest.NewRecorder()
	f.handler.ServeHTTP(reply, req)
	return reply
}

func routeData[T any](t *testing.T, reply *httptest.ResponseRecorder) T {
	t.Helper()
	var body ports.Envelope[T]
	if err := json.Unmarshal(reply.Body.Bytes(), &body); err != nil || reply.Code != 200 || !body.OK || body.Data == nil {
		t.Fatalf("notification response %d %s", reply.Code, reply.Body)
	}
	if strings.Contains(reply.Body.String(), "SYNTHETIC_PRIVATE") {
		t.Fatalf("notification disclosed private contents: %s", reply.Body)
	}
	return *body.Data
}

func routeStatus(t *testing.T, reply *httptest.ResponseRecorder, status int) {
	t.Helper()
	if reply.Code != status {
		t.Fatalf("wanted %d, got %d %s", status, reply.Code, reply.Body)
	}
}

func routeSubscribeBody(channel ports.NotificationChannel, target string) string {
	raw, err := json.Marshal(map[string]any{
		"task_id": fixtureNotificationTask, "channel": channel, "target": target, "events": []string{"question", "stopped"},
	})
	if err != nil {
		panic(err)
	}
	return string(raw)
}

func (f *boardRouteFixture) question(t *testing.T) ports.Question {
	t.Helper()
	q, err := f.local.Local.OpenQuestion(t.Context(), ports.Question{
		TaskID: fixtureNotificationTask, Kind: "question", Text: "SYNTHETIC_PRIVATE_QUESTION", Reason: "fixture",
	}, nil)
	if err != nil || q.Occurrence == nil {
		t.Fatalf("open fixture question: %+v %v", q, err)
	}
	return q
}

func (f *boardRouteFixture) answer(t *testing.T, q ports.Question) {
	t.Helper()
	_, err := f.local.Local.RecordAnswer(t.Context(), q.TaskID, ports.AnswerRequest{
		QuestionID: q.ID, OccurrenceID: q.Occurrence.ID, Answer: "fixture answer", Actor: ports.Caller{Principal: "alice", Origin: ports.OriginREST},
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestBoardNotificationRoutesFeishuAuthority(t *testing.T) {
	f := setupBoardRouteFixture(t)
	body := routeSubscribeBody(ports.ChannelFeishu, fixtureNotificationFeishu)
	routeStatus(t, routeRequest(f, "bob", "POST", notificationAPI, "hidden-task", body), 404)
	routeStatus(t, routeRequest(f, "alice", "POST", notificationAPI, "wrong-target",
		routeSubscribeBody(ports.ChannelFeishu, "tenant_fixture/cli_fixture/oc_ungranted")), 404)
	routeStatus(t, routeRequest(f, "alice", "POST", notificationAPI, "wrong-format",
		routeSubscribeBody(ports.ChannelFeishu, fixtureNotificationCodex)), 400)
	route := routeData[ports.NotificationRoute](t, routeRequest(f, "alice", "POST", notificationAPI, "primary-route", body))
	replay := routeData[ports.NotificationRoute](t, routeRequest(f, "alice", "POST", notificationAPI, "primary-route", body))
	if replay.ID != route.ID || route.Target != fixtureNotificationFeishu {
		t.Fatalf("bad route replay: %+v %+v", route, replay)
	}
	routeStatus(t, routeRequest(f, "alice", "POST", notificationAPI, "duplicate-route", body), 409)
	outbox := notificationAPI + "/" + route.ID + "/outbox"
	routeStatus(t, routeRequest(f, "bob", "GET", outbox, "", ""), 404)
	q := f.question(t)
	read := func() []ports.BoardNotice {
		return routeData[[]ports.BoardNotice](t, routeRequest(f, "alice", "GET", outbox, "", ""))
	}
	rows := read()
	if len(rows) != 1 || rows[0].OccurrenceID != q.Occurrence.ID || rows[0].State != ports.BoardNoticePending ||
		!strings.Contains(rows[0].Path, "/workbench/board?") || !strings.Contains(rows[0].Path, q.Occurrence.ID) {
		t.Fatalf("unexpected question notification: %+v", rows)
	}
	old := outbox + "/" + rows[0].ID
	original := f.config.Current()
	changed := f.config.Current()
	changed.Principals = map[ports.PrincipalID]auth.Principal{"alice": changed.Principals["alice"]}
	alice := changed.Principals["alice"]
	alice.NotificationTargets = nil
	changed.Principals["alice"] = alice
	f.config.Swap(changed)
	routeStatus(t, routeRequest(f, "alice", "GET", outbox, "", ""), 404)
	routeStatus(t, routeRequest(f, "alice", "POST", old+"/begin", "", ""), 404)
	alice = original.Principals["alice"]
	alice.TaskWorkspaces = false
	changed.Principals["alice"] = alice
	f.config.Swap(changed)
	routeStatus(t, routeRequest(f, "alice", "POST", old+"/begin", "", ""), 404)
	f.config.Swap(original)
	f.answer(t, q)
	routeStatus(t, routeRequest(f, "alice", "POST", old+"/begin", "", ""), 409)

	q = f.question(t)
	rows = read()
	if len(rows) != 1 || rows[0].OccurrenceID != q.Occurrence.ID || outbox+"/"+rows[0].ID == old {
		t.Fatalf("replacement occurrence did not get a distinct delivery: %+v", rows)
	}
	url := outbox + "/" + rows[0].ID
	var sends sync.WaitGroup
	responses := make(chan *httptest.ResponseRecorder, 8)
	for range cap(responses) {
		sends.Go(func() { responses <- routeRequest(f, "alice", "POST", url+"/begin", "", "") })
	}
	sends.Wait()
	close(responses)
	var intent ports.BoardNotice
	for reply := range responses {
		if reply.Code == 200 && intent.Attempt == "" {
			intent = routeData[ports.BoardNotice](t, reply)
		} else {
			routeStatus(t, reply, 409)
		}
	}
	if intent.Attempt == "" || intent.State != ports.BoardNoticeUncertain || len(read()) != 0 {
		t.Fatalf("bad send reservation: %+v", intent)
	}
	if err := f.local.Close(); err != nil {
		t.Fatal(err)
	}
	f.open(t)
	routeStatus(t, routeRequest(f, "alice", "POST", url+"/begin", "", ""), 409)
	unconfirmed := routeData[application.BoardNoticeReceiptPage](t,
		routeRequest(f, "alice", "GET", outbox+"?state=uncertain", "", ""))
	if len(unconfirmed.Deliveries) != 1 || unconfirmed.Deliveries[0].Attempt != intent.Attempt {
		t.Fatalf("uncertain delivery after reopen: %+v", unconfirmed)
	}
	receiptBody := `{"attempt_id":"` + intent.Attempt + `","receipt_id":"om_confirmed"}`
	for range 2 {
		sent := routeData[ports.BoardNotice](t, routeRequest(f, "alice", "POST", url+"/confirm", "", receiptBody))
		if sent.State != ports.BoardNoticeSent || sent.Receipt != "om_confirmed" {
			t.Fatalf("unexpected receipt: %+v", sent)
		}
	}
	routeStatus(t, routeRequest(f, "alice", "POST", url+"/confirm", "", strings.ReplaceAll(receiptBody, "om_confirmed", "om_other")), 409)
	f.answer(t, q)
	stop := ports.StopRequest{TaskID: q.TaskID}
	if _, err := f.local.Local.RequestStop(t.Context(), stop); err != nil {
		t.Fatal(err)
	}
	if len(read()) != 0 {
		t.Fatal("STOP intent was exposed as a settled stop")
	}
	if err := f.local.Local.SettleStop(t.Context(), stop, ports.ProcessAbsent); err != nil {
		t.Fatal(err)
	}
	rows = read()
	if len(rows) != 1 || rows[0].Kind != ports.BoardNoticeStopped || rows[0].OccurrenceID != "" || rows[0].RunID != nil {
		t.Fatalf("expected one task-bound stop notice: %+v", rows)
	}
	routeStatus(t, routeRequest(f, "alice", "POST", notificationAPI+"/"+route.ID+"/revoke", "", ""), 200)
	routeStatus(t, routeRequest(f, "alice", "POST", outbox+"/"+rows[0].ID+"/begin", "", ""), 404)
}

type boardQueueFixture struct {
	calls     int
	target    string
	ambiguous bool
	recheck   func()
}

func (s *boardQueueFixture) VerifyTarget(_ context.Context, target string) (bool, error) {
	if s.recheck != nil {
		s.recheck()
	}
	return target == s.target, nil
}

func (s *boardQueueFixture) Send(_ context.Context, attempt ports.NoticeAttempt) (*ports.QueueReceipt, error) {
	s.calls++
	if s.ambiguous {
		return nil, errors.New("fixture lost the local queue receipt")
	}
	return &ports.QueueReceipt{AttemptID: attempt.AttemptID, Binding: attempt.Binding, Target: *attempt.Notice.Target,
		MessageID: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"}, nil
}

func TestBoardNotificationRoutesObserverCodexOnly(t *testing.T) {
	f := setupBoardRouteFixture(t)
	subscribe := func(channel ports.NotificationChannel, target string) ports.NotificationRoute {
		return routeData[ports.NotificationRoute](t,
			routeRequest(f, "alice", "POST", notificationAPI, string(channel), routeSubscribeBody(channel, target)))
	}
	codex := subscribe(ports.ChannelCodex, fixtureNotificationCodex)
	feishu := subscribe(ports.ChannelFeishu, fixtureNotificationFeishu)
	inbox := subscribe(ports.ChannelWorkbenchInbox, "alice")
	q := f.question(t)
	s := f.local.Gateway.Backend.Notification.(application.BoardNotifications)
	s.Board = f.local.Gateway.Backend.Board
	c := auth.NetworkCaller(f.config.Current().Principals["alice"], ports.OriginREST, ports.LocalAuthority)
	reauth := func(ctx context.Context) context.Context {
		cfg := f.config.Current()
		return auth.WithPrincipal(auth.WithConfig(ctx, cfg), cfg.Principals["alice"])
	}
	read := func(route ports.NotificationRoute) []ports.BoardNotice {
		return routeData[[]ports.BoardNotice](t, routeRequest(f, "alice", "GET", notificationAPI+"/"+route.ID+"/outbox", "", ""))
	}
	codexRows := read(codex)
	if len(codexRows) != 1 {
		t.Fatalf("Codex enrollment: %+v", codexRows)
	}
	routeStatus(t, routeRequest(f, "alice", "POST", notificationAPI+"/"+codex.ID+"/outbox/"+codexRows[0].ID+"/begin", "", ""), 404)
	queue := &boardQueueFixture{target: fixtureNotificationCodex, ambiguous: true}
	queue.recheck = func() { f.answer(t, q) }
	if err := observer.DeliverBoardCodex(t.Context(), s, c, reauth, queue); err != nil || queue.calls != 0 {
		t.Fatalf("stale occurrence crossed the send boundary: %d %v", queue.calls, err)
	}
	queue.recheck = nil
	f.question(t)
	if err := observer.DeliverBoardCodex(t.Context(), s, c, reauth, queue); err == nil || queue.calls != 1 {
		t.Fatalf("missing ambiguous send evidence: %d %v", queue.calls, err)
	}
	if err := observer.DeliverBoardCodex(t.Context(), s, c, reauth, queue); err != nil || queue.calls != 1 ||
		len(read(feishu)) != 1 || len(read(inbox)) != 1 {
		t.Fatalf("Observer retried or touched another channel: %d %v", queue.calls, err)
	}
}

type boardRouteClusterFixture struct {
	*postgres.Store
	ledger ports.BoardNotificationStore
	view   ports.ClusterBoardAuthorityView
	onRead func()
}

func (f *boardRouteClusterFixture) BoardNotifications() ports.BoardNotificationStore {
	return f.ledger
}

func (f *boardRouteClusterFixture) ClusterBoardAuthority(context.Context, ports.ClusterBoardReadScope) (ports.ClusterBoardAuthorityView, error) {
	if f.onRead != nil {
		f.onRead()
	}
	return f.view, nil
}

func TestBoardNotificationRoutesClusterParentSettlement(t *testing.T) {
	fixture := setupBoardRouteFixture(t)
	cfg := fixture.config.Current()
	alice := cfg.Principals["alice"]
	alice.Authority = ports.ClusterAuthority
	alice.Scopes = map[ports.Scope]bool{ports.ScopeRead: true}
	cfg.Principals = map[ports.PrincipalID]auth.Principal{"alice": alice}
	fixture.config.Swap(cfg)
	node := ports.NodeID("fixture-node")
	final := ports.TaskID("task-00000000000000000000000000000019")
	run := ports.RunID("run-00000000000000000000000000000021")
	product := ports.ProductID("product-" + strings.Repeat("c", 64))
	parentSnapshot := ports.ParentSnapshot{
		Task:   ports.TaskBinding{ID: fixtureNotificationTask, Owner: "alice", Kind: ports.ParentTask},
		Status: "notifying",
		Definition: ports.ParentDefinition{FinalExecution: &node,
			NodeRepositories: map[ports.NodeID]ports.Repository{node: {Alias: "fixture"}}},
		Final: ports.ChildSnapshot{
			Task:  ports.TaskBinding{ID: final, Kind: ports.FinalTask, ChildName: "__final__"},
			State: "passed", Generation: 2, RunID: &run,
			Artifact: &ports.DependencyProduct{TaskID: final, RunID: run, Generation: 2, ProductID: product},
		},
	}
	authority := &boardRouteClusterFixture{
		ledger: fixture.local.Local.BoardNotifications(),
		view:   ports.ClusterBoardAuthorityView{Parents: []ports.ParentSnapshot{parentSnapshot}},
	}
	grants := cluster.Grants{
		Authority: authority,
		Principals: map[ports.PrincipalID]cluster.PrincipalGrant{"alice": {
			Scopes: alice.Scopes, Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{node: {"fixture": true}},
		}},
	}
	service := cluster.Service{Authority: authority, Auth: grants}
	fixture.handler = (&rest.Service{ConfigSource: fixture.config.Current, Gateway: host.NewClusterGateway(service, cfg.InsightPricing, nil),
		Cluster: true, Ops: catalog.ServerOperations(ports.ClusterAuthority, false)}).NewHandler()
	body := strings.Replace(routeSubscribeBody(ports.ChannelFeishu, fixtureNotificationFeishu), `["question","stopped"]`, `["completed"]`, 1)
	route := routeData[ports.NotificationRoute](t, routeRequest(fixture, "alice", "POST", notificationAPI, "parent-notification", body))
	path := notificationAPI + "/" + route.ID + "/outbox"
	pending := func() []ports.BoardNotice {
		return routeData[[]ports.BoardNotice](t, routeRequest(fixture, "alice", "GET", path, "", ""))
	}
	if rows := pending(); len(rows) != 0 {
		t.Fatalf("notifying parent was exposed as completed: %+v", rows)
	}
	authority.view.Parents[0].Status = "completed"
	rows := pending()
	if len(rows) != 1 || rows[0].Settlement == nil || rows[0].Settlement.TaskID != final ||
		rows[0].Settlement.RunID == nil || *rows[0].Settlement.RunID != run || rows[0].ProductID != product ||
		rows[0].OccurrenceID != "" || rows[0].TaskID != fixtureNotificationTask {
		t.Fatalf("missing parent final settlement evidence: %+v", rows)
	}
	url := path + "/" + rows[0].ID + "/begin"
	authority.onRead = func() { fixture.config.Swap(cfg) }
	routeStatus(t, routeRequest(fixture, "alice", "POST", url, "", ""), 409)
	authority.onRead = nil
	if rows := pending(); len(rows) != 1 {
		t.Fatalf("reload consumed a send intent: %+v", rows)
	}
	intent := routeData[ports.BoardNotice](t, routeRequest(fixture, "alice", "POST", url, "", ""))
	if intent.State != ports.BoardNoticeUncertain || intent.ID != rows[0].ID {
		t.Fatalf("unexpected cluster send intent: %+v", intent)
	}
}
