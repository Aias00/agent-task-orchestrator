package integrationtests

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/observer"
	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/verification"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/catalog"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	rest "github.com/Aias00/agent-task-orchestrator/internal/transport/http"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/sources"
)

func TestUnifiedNotices(t *testing.T) {
	t.Run("submitter origin and fallback", testUnifiedNoticeOrigin)
	t.Run("existing route on submission replay", testUnifiedNoticeRouteReplay)
	t.Run("controller preserves an enrolled origin", testUnifiedRemoteNoticeOrigin)
	t.Run("review blocker delivery and decision", testUnifiedNoticeReview)
	t.Run("parent and member incident", testUnifiedParentNotice)
	t.Run("settled member review", testUnifiedReviewWorkflow)
	t.Run("standalone review overlap", testUnifiedBudgetOverlap)
	t.Run("receipt task selector", func(t *testing.T) {
		for _, args := range [][]string{{"receipts", string(taskOne), "--consumer", "team:" + string(taskTwo)}, {"receipts", string(taskOne), "--consumer=team:" + string(taskTwo)}, {"decision-receipt", string(taskOne), "--consumer", "team:" + string(taskTwo)}} {
			if _, routed := cli.RunReadOnly(t.Context(), cli.Options{}, args); routed {
				t.Fatalf("consumer rerouted task: %v", args)
			}
		}
	})
	t.Run("native outbox handoff", testUnifiedOriginOutbox)
	t.Run("product rejected after settlement", testUnifiedRejectedProduct)
}

type unifiedNoticeDestination struct {
	Task ports.TaskID               `json:"task_id"`
	Dest ports.InterventionDelivery `json:"intervention_destination"`
	Next string                     `json:"intervention_next_step"`
}

func assertNoticeDestination(t *testing.T, reply envelope.Result, destination string, reason ports.ErrorCode) unifiedNoticeDestination {
	t.Helper()
	requireReply(t, reply, "")
	value := decode[unifiedNoticeDestination](t, reply.Data)
	if value.Dest.Destination != destination || value.Dest.Reason != reason ||
		(reason == "") != (value.Next == "") || (reason == "") != (value.Dest.State == ports.NoticeAvailable) ||
		strings.Contains(string(reply.Data), session) {
		t.Fatalf("unexpected destination: %s", reply.Data)
	}
	return value
}

func testUnifiedNoticeOrigin(t *testing.T) {
	f := newLocal(t)
	git := initGitFixture(t, f)
	git(f.repo.Root, "commit", "--allow-empty", "-m", "fixture base")
	base := string(git(f.repo.Root, "rev-parse", "HEAD"))
	t.Setenv("ATO_REPO_ROOT", f.repo.Root)
	t.Setenv("ATO_REPO_ALIAS", "demo")
	t.Setenv("ATO_SUBMISSION_KIND", "codex")
	t.Setenv("CODEX_THREAD_ID", session)
	t.Setenv("ATO_SOURCES_FILE", "")
	layout := host.LayoutFromEnv()
	_, err := host.Maintenance(f.ctx, layout, "initialize", "local")
	must(t, err)
	services, err := host.Bootstrap(f.ctx)
	must(t, err)
	t.Cleanup(func() { must(t, services.Close()) })
	// A provider stub and queue stub satisfy capability discovery. Delivery
	// in this test suite always uses the in-process fixture below.
	provider := filepath.Join(f.root, ".local/share/ctask-agent-clis/node_modules/.bin/codex")
	must(t, os.MkdirAll(filepath.Dir(provider), 0700))
	must(t, os.WriteFile(provider, []byte("#!/bin/sh\nexit 99\n"), 0700))
	t.Setenv("ATO_CODEX_BIN", provider)
	queue := filepath.Join(f.root, "fixture-queue")
	must(t, os.WriteFile(queue, []byte("#!/bin/sh\nexit 99\n"), 0700))
	settings := filepath.Join(layout.StateRoot, "settings.json")
	must(t, os.WriteFile(settings, []byte(jsonText(t, map[string]string{"codex_queue_bin": queue})), 0600))
	spec := filepath.Join(f.root, "parent.json")
	must(t, os.WriteFile(spec, []byte(strings.Replace(workflowServiceSpec, strings.Repeat("0", 39)+"1", base, 1)), 0600))
	opts := cli.Options{Host: services, Gateway: services.Gateway}
	call := func(op string, sub ...string) envelope.Result {
		t.Helper()
		args := []string{op}
		if op == "validate" {
			args = []string{"project", op}
		}
		return cliReply(t, f.ctx, opts, append(append(args, "--repo", "@demo", "--spec", spec), sub...)...)
	}
	home := os.Getenv("CODEX_HOME")
	must(t, os.Mkdir(home, 0700))
	assertNoticeDestination(t, call("validate"), "workbench", "ORIGIN_SESSION_UNVERIFIED")
	first := assertNoticeDestination(t, call("run", "--request-id", "unverified-parent"), "workbench", "ORIGIN_SESSION_UNVERIFIED")
	p, err := services.Parents.Parent(f.ctx, first.Task)
	must(t, err)
	if origin := record.ParentSubmissionOrigin(p); origin.Kind != "codex" || origin.SessionID != nil {
		t.Fatalf("unverified thread became a binding: %+v", origin)
	}
	rollout := filepath.Join(home, "fixture.jsonl")
	must(t, os.WriteFile(rollout, []byte(jsonText(t, map[string]any{"type": "session_meta", "payload": map[string]string{"id": session}})+"\n"), 0600))
	index := openSQLite(t, filepath.Join(home, "state_1.sqlite"))
	_, err = index.ExecContext(f.ctx, "CREATE TABLE threads(id text, rollout_path text)")
	must(t, err)
	_, err = index.ExecContext(f.ctx, "INSERT INTO threads VALUES(?,?)", session, rollout)
	must(t, err)
	assertNoticeDestination(t, call("validate"), "origin_codex", "")
	t.Setenv("ATO_CODEX_BIN", provider)
	must(t, os.Chmod(provider, 0600))
	assertNoticeDestination(t, call("validate"), "origin_codex", "ORIGIN_QUEUE_UNAVAILABLE")
	must(t, os.Chmod(provider, 0700))
	replayed := assertNoticeDestination(t, call("run", "--request-id", "unverified-parent"), "workbench", "ORIGIN_SESSION_UNVERIFIED")
	if replayed.Task != first.Task {
		t.Fatal("an idempotent retry changed the original task")
	}
	bound := assertNoticeDestination(t, call("run", "--request-id", "verified-parent"), "origin_codex", "")
	p, err = services.Parents.Parent(f.ctx, bound.Task)
	must(t, err)
	if origin := record.ParentSubmissionOrigin(p); origin.SessionID == nil || *origin.SessionID != session {
		t.Fatalf("verified origin was lost: %+v", origin)
	}
	f.seed(t, taskOne, "", f.repo)
	standalone, err := f.store.Task(f.ctx, taskOne)
	must(t, err)
	localGateway := *services.Gateway
	localGateway.Backend.FailureMuted = f.store.TaskFailureMuted
	localGateway.Backend.SubmissionOrigin = func(context.Context, ports.TaskBinding) (ports.SubmissionOrigin, error) {
		return record.ParentSubmissionOrigin(p), nil
	}
	targetState := func(want ports.ErrorCode) {
		t.Helper()
		view := localGateway.PresentSubmission(f.ctx, ports.SubmissionReceipt{Task: standalone.Summary.Task})
		assertNoticeDestination(t, envelope.OK(view), "origin_codex", want)
	}
	targetState("")
	must(t, f.store.SetTaskFailureMuted(f.ctx, taskOne, true))
	targetState(ports.TaskFailureMuted)
	must(t, f.store.SetTaskFailureMuted(f.ctx, taskOne, false))
	targetState("")
	must(t, os.WriteFile(settings, []byte(jsonText(t, map[string]any{"codex_queue_bin": queue, "muted_repos": []string{f.repo.Root}})), 0600))
	assertNoticeDestination(t, call("run", "--request-id", "verified-parent"), "origin_codex", "REPOSITORY_MUTED")
	_, err = index.ExecContext(f.ctx, "DELETE FROM threads")
	must(t, err)
	assertNoticeDestination(t, call("run", "--request-id", "verified-parent"), "workbench", "ORIGIN_SESSION_UNVERIFIED")
	t.Setenv("CODEX_THREAD_ID", "")
	t.Setenv("ATO_SUBMISSION_KIND", "")
	assertNoticeDestination(t, call("validate"), "workbench", "NO_ORIGIN_DESTINATION")
}

func testUnifiedNoticeRouteReplay(t *testing.T) {
	f := newLocal(t)
	p := workflowService(t, f)
	service, caller, authenticate := unifiedNoticeBoard(t, f, p)
	body := submitBody(t, json.RawMessage(workflowServiceSpec))
	post := func() envelope.Result {
		t.Helper()
		return replyFrom(t, f.handler(), request(f.ctx, http.MethodPost, "/api/v1/tasks", body, "route-replay"))
	}
	initial := assertNoticeDestination(t, post(), "workbench", "NO_ORIGIN_DESTINATION")
	ctx := authenticate(f.ctx)
	routes, err := service.Routes(ctx, caller, ports.ChannelWorkbenchInbox, "")
	must(t, err)
	if len(routes.Routes) != 0 {
		t.Fatalf("submission silently enrolled a notification route: %+v", routes)
	}
	sub, err := service.Subscribe(ctx, caller, "user-enrolled-inbox", ports.NotificationRoute{
		Task: initial.Task, Channel: ports.ChannelWorkbenchInbox, Target: string(caller.Principal), Events: []ports.BoardNoticeKind{ports.BoardNoticeBlocked},
	})
	must(t, err)
	replay := assertNoticeDestination(t, post(), string(ports.ChannelWorkbenchInbox), "")
	if replay.Task != initial.Task || replay.Dest.RouteID != sub.ID {
		t.Fatalf("replay did not read the existing route: %+v", replay)
	}
	f.gw.Backend.SubmissionOrigin = func(context.Context, ports.TaskBinding) (ports.SubmissionOrigin, error) {
		return ports.SubmissionOrigin{Kind: "codex"}, nil
	}
	value := decode[struct {
		Warning     ports.ErrorCode            `json:"intervention_origin_warning"`
		Destination ports.InterventionDelivery `json:"intervention_destination"`
		Next        string                     `json:"intervention_next_step"`
	}](t, post().Data)
	if value.Warning != "ORIGIN_SESSION_UNVERIFIED" || value.Destination.RouteID != sub.ID || value.Next == "" {
		t.Fatalf("secondary destination obscured origin: %+v", value)
	}
	f.gw.Backend.SubmissionOrigin = nil
	must(t, service.Revoke(ctx, caller, sub.ID))
	assertNoticeDestination(t, post(), "workbench", "NO_ORIGIN_DESTINATION")
}

type unifiedNoticeQueue struct {
	sent    []string
	targets map[string]bool
}

func (q *unifiedNoticeQueue) VerifyTarget(_ context.Context, target string) (bool, error) {
	return q.targets[target], nil
}

func (q *unifiedNoticeQueue) Send(_ context.Context, attempt ports.NoticeAttempt) (*ports.QueueReceipt, error) {
	q.sent = append(q.sent, *attempt.Notice.Target)
	return &ports.QueueReceipt{AttemptID: attempt.AttemptID, Binding: attempt.Binding,
		Target: *attempt.Notice.Target, MessageID: observerFixtureReceipt}, nil
}

func unifiedNoticeBoard(t *testing.T, f *localFixture, p *sqlite.Parents, targets ...string) (application.BoardNotifications, ports.Caller, func(context.Context) context.Context) {
	t.Helper()
	f.cfg.ExecutionBoardEnabled = true
	principal := f.cfg.Principals["fixture"]
	principal.Personal = true
	principal.NotificationTargets = map[ports.NotificationChannel][]string{ports.ChannelCodex: targets}
	f.cfg.Principals[principal.Name] = principal
	caller := auth.NetworkCaller(principal, ports.OriginREST, ports.LocalAuthority)
	authenticate := func(ctx context.Context) context.Context {
		return auth.WithPrincipal(auth.WithConfig(ctx, f.cfg), f.cfg.Principals[principal.Name])
	}
	board := application.ExecutionBoard{Reader: sqlite.ExecutionBoard{Tasks: f.store, Parents: p, Auth: f.queries.Auth}}
	service := application.BoardNotifications{
		Store: f.store.BoardNotifications(), Board: board, AuthorizeTarget: auth.AuthorizeNotificationTarget,
		CanDecide: auth.NotificationDecisionGrant(f.queries.Auth),
	}
	f.gw.Backend.Board, f.gw.Backend.Notification = board, service
	return service, caller, authenticate
}

func testUnifiedNoticeReview(t *testing.T) {
	review := map[string]any{"agent": map[string]any{"kind": "codex"}, "max_review_rounds": 2}
	r := newReviewRegression(t, review, nil)
	usePanelsLauncher(r)
	rounds, checks := 0, 0
	r.onReview = func(ports.ReviewRequest) ports.ReviewResult {
		rounds++
		return regressionVerdict("request_changes", regressionFinding("F1"))
	}
	r.onCheck = func(ports.ExecRequest) int { checks++; return 0 }
	r.run(t, "blocked", "REVIEW_CHANGES_REQUESTED")
	run, err := r.store.Run(r.ctx, runOne)
	must(t, err)
	progress, err := r.store.ReadCheckProgress(r.ctx, taskOne, runOne)
	must(t, err)
	if rounds != 2 || checks != 2 || r.workerCalls != 2 || run.State != ports.RunSettled ||
		progress.LastSettled == nil || !progress.LastSettled.Result.Passed {
		t.Fatalf("wrong replay: checks=%d rounds=%d workers=%d run=%+v checks=%+v", checks, rounds, r.workerCalls, run, progress)
	}
	question := pendingReviewBudget(t, r)
	service, caller, authenticate := unifiedNoticeBoard(t, r.localFixture, nil, session)
	ctx := authenticate(r.ctx)
	h := r.handler()
	decisionPath := taskPath(taskOne) + "/decisions/" + question.Occurrence.ID
	read := func(path string) envelope.Result {
		t.Helper()
		return replyFrom(t, h, request(r.ctx, http.MethodGet, path, "", ""))
	}
	status := read(taskPath(taskOne))
	requireReply(t, status, "")
	notice := decode[struct {
		Intervention ports.InterventionNotice `json:"intervention_notice"`
	}](t, status.Data).Intervention
	if notice.RunID == nil || *notice.RunID != runOne || len(notice.Deliveries) != 1 ||
		notice.Deliveries[0].Reason != "NO_ORIGIN_DESTINATION" || notice.NextStep == "" {
		t.Fatalf("unrouted blocker was not actionable: %s", status.Data)
	}
	subscription := func(key string) ports.NotificationRoute {
		t.Helper()
		route, err := service.Subscribe(ctx, caller, ports.RequestKey(key), ports.NotificationRoute{
			Task: taskOne, Channel: ports.ChannelCodex, Target: session, Events: []ports.BoardNoticeKind{ports.BoardNoticeBlocked},
		})
		must(t, err)
		return route
	}
	revoked := subscription("revoked-route")
	queued, err := service.Pending(ctx, caller, revoked.ID)
	must(t, err)
	if len(queued) != 1 {
		t.Fatalf("missing pending notice: %+v", queued)
	}
	must(t, service.Revoke(ctx, caller, revoked.ID))
	_, err = service.Begin(ctx, caller, ports.ChannelCodex, revoked.ID, queued[0].ID)
	requireCode(t, err, ports.ErrNotFound)
	queue := &unifiedNoticeQueue{targets: map[string]bool{session: true}}
	must(t, observer.DeliverBoardCodex(ctx, service, caller, authenticate, queue))
	if len(queue.sent) != 0 {
		t.Fatal("a revoked route reached the queue")
	}
	route := subscription("active-route")
	for range 2 {
		must(t, observer.DeliverBoardCodex(ctx, service, caller, authenticate, queue))
	}
	if len(queue.sent) != 1 {
		t.Fatalf("expected one queue effect, got %d", len(queue.sent))
	}
	page, err := service.Receipts(ctx, caller, route.ID, ports.BoardNoticeSent, "")
	must(t, err)
	if len(page.Deliveries) != 1 || page.Deliveries[0].Receipt != observerFixtureReceipt ||
		page.Deliveries[0].RunID == nil || *page.Deliveries[0].RunID != runOne {
		t.Fatalf("receipt lost the delivery or run: %+v", page)
	}
	_, err = service.Receipt(ctx, caller, route.ID, page.Deliveries[0].ID)
	must(t, err)
	requireReply(t, read(decisionPath), ports.ErrNotFound)
	before, err := r.store.Task(ctx, taskOne)
	must(t, err)
	active, err := r.store.ActiveRunID(ctx, taskOne)
	must(t, err)
	stillOpen := pendingReviewBudget(t, r)
	if stillOpen.ID != question.ID || before.Summary.State != "blocked" || active == nil || *active != runOne {
		t.Fatal("delivery or receipt read applied a decision or resumed the task")
	}
	answer := jsonText(t, map[string]any{"answer": "1", "occurrence_id": question.Occurrence.ID})
	result := replyFrom(t, h, request(r.ctx, http.MethodPost, taskPath(taskOne)+"/questions/"+string(question.ID)+"/answer", answer, "review-decision"))
	d := decisionFromMutation(t, result)
	if d.Occurrence.ID != question.Occurrence.ID || d.ID == page.Deliveries[0].ID {
		t.Fatalf("decision receipt was not independent: %+v", d)
	}
	requireReply(t, read(decisionPath), "")
	active, err = r.store.ActiveRunID(ctx, taskOne)
	must(t, err)
	if active == nil || *active != runOne || r.workerCalls != 2 {
		t.Fatal("answering the question started a run")
	}
	r.onReview = func(ports.ReviewRequest) ports.ReviewResult { return regressionVerdict("approve") }
	requireReply(t, panelsCLI(t, r, "resume", string(taskOne), "--foreground", "--request-id", "resume-after-decision"), "")
	recovered, err := r.store.Task(ctx, taskOne)
	must(t, err)
	active, err = r.store.ActiveRunID(ctx, taskOne)
	must(t, err)
	if recovered.Summary.State != "completed" || active == nil || *active == runOne {
		t.Fatalf("recovery did not settle a new run: %+v", recovered.Summary)
	}
	must(t, observer.DeliverBoardCodex(ctx, service, caller, authenticate, queue))
	if len(queue.sent) != 1 {
		t.Fatal("historical blocker was sent after recovery")
	}
}

func testUnifiedParentNotice(t *testing.T) {
	f := newLocal(t)
	nodes := json.RawMessage(`[
		{"id":"review","depends_on":[],"spec":{"base_ref":"fixture-base","worker_contract":{"acceptance":[]}}},
		{"id":"build","depends_on":["review"],"spec":{"base_ref":"fixture-base","worker_contract":{"acceptance":[]}}},
		{"id":"package","depends_on":["review"],"spec":{"base_ref":"fixture-base","worker_contract":{"acceptance":[]}}},
		{"id":"ship","depends_on":["review"],"spec":{"base_ref":"fixture-base","worker_contract":{"acceptance":[]}}}
	]`)
	p, initial := seedParentFrom(t, f, []string{"review", "build", "package", "ship"}, nodes,
		ports.Caller{Principal: "fixture"}, ports.SubmissionOrigin{Kind: "rest"})
	trust := host.LocalTrust{Parents: p, Rows: f.store, Repos: f.queries.Repos}
	f.queries.Auth, f.queries.Layout.StateRoot = trust, f.root
	f.queries.Parent = &application.ParentCommands{Service: parent.Service{Authority: p, Auth: trust}}
	const staleTarget = "11111111-1111-4111-8111-111111111111"
	const concurrentTarget = "22222222-2222-4222-8222-222222222222"
	service, caller, authenticate := unifiedNoticeBoard(t, f, p, session, staleTarget, concurrentTarget)
	ctx := authenticate(f.ctx)
	next := initial
	doc := parentCheckpoint(t, initial.Document)
	doc["status"], doc["reason"] = "blocked", "REVIEW_CHANGES_REQUESTED"
	member := doc["nodes"].(map[string]any)["review"].(map[string]any)
	member["state"], member["run_id"], member["generation"], member["error"] = "blocked", runOne, 1, "REVIEW_CHANGES_REQUESTED"
	var err error
	next.Document, err = contract.Encode(doc)
	must(t, err)
	must(t, p.SaveTransition(ctx, ports.ParentTransition{Before: initial, After: next}))
	root := initial.Task.ID
	child := initial.Children[0].Task.ID
	group, err := service.Board.Group(ctx, caller, root)
	must(t, err)
	waiting := 0
	for _, card := range group.Members {
		if card.TaskID != child && card.RawStatus == "pending" && card.DisplayPhase == ports.PhaseWaitingDependency {
			waiting++
		}
	}
	if group.Root.DisplayPhase != ports.PhaseBlocked || waiting != 3 {
		t.Fatalf("parent status lost blocked member or waiting siblings: %+v", group)
	}
	subscribe := func(key string, task ports.TaskID, target string) ports.NotificationRoute {
		t.Helper()
		route, err := service.Subscribe(ctx, caller, ports.RequestKey(key), ports.NotificationRoute{
			Root: root, Task: task, Channel: ports.ChannelCodex, Target: target, Events: []ports.BoardNoticeKind{ports.BoardNoticeBlocked},
		})
		must(t, err)
		return route
	}
	rootRoute := subscribe("root", root, session)
	memberRoute := subscribe("review", child, session)
	staleRoute := subscribe("stale", child, staleTarget)
	for _, item := range initial.Children[1:] {
		waitRoute := subscribe("wait-"+item.Task.ChildName, item.Task.ID, session)
		pending, err := service.Pending(ctx, caller, waitRoute.ID)
		must(t, err)
		if len(pending) != 0 {
			t.Fatalf("a waiting sibling produced a blocker notice: %+v", pending)
		}
	}
	parentPending, err := service.Pending(ctx, caller, rootRoute.ID)
	must(t, err)
	memberPending, err := service.Pending(ctx, caller, memberRoute.ID)
	must(t, err)
	if len(parentPending) != 1 || len(memberPending) != 1 || parentPending[0].Incident == "" ||
		parentPending[0].Incident != memberPending[0].Incident || parentPending[0].ID == memberPending[0].ID {
		t.Fatalf("route deliveries did not identify the same incident: %+v / %+v", parentPending, memberPending)
	}
	queue := &unifiedNoticeQueue{targets: map[string]bool{session: true}}
	for range 2 {
		must(t, observer.DeliverBoardCodex(ctx, service, caller, authenticate, queue))
	}
	if len(queue.sent) != 1 {
		t.Fatalf("parent/member overlap or invalid target reached queue: %d sends", len(queue.sent))
	}
	stale, err := service.Pending(ctx, caller, staleRoute.ID)
	must(t, err)
	if len(stale) != 1 || stale[0].DeliveryIssue != "INVALID_NOTICE_TARGET" {
		t.Fatalf("missing destination verification failure: %+v", stale)
	}
	// Two pollers can materialize independent outbox rows before either sees
	// the other's reservation. The owning database must arbitrate send intent.
	rootRace := subscribe("concurrent-root", root, concurrentTarget)
	memberRace := subscribe("concurrent-member", child, concurrentTarget)
	type intentResult struct {
		notice ports.BoardNotice
		err    error
	}
	results := make(chan intentResult, 2)
	start := make(chan struct{})
	for _, route := range []ports.NotificationRoute{rootRace, memberRace} {
		pending, err := service.Pending(ctx, caller, route.ID)
		must(t, err)
		if len(pending) != 1 {
			t.Fatalf("could not stage overlapping route %s: %+v", route.ID, pending)
		}
		go func() {
			<-start
			n, err := service.Begin(ctx, caller, ports.ChannelCodex, route.ID, pending[0].ID)
			results <- intentResult{notice: n, err: err}
		}()
	}
	close(start)
	var winner ports.BoardNotice
	for range 2 {
		result := <-results
		if result.err == nil {
			if winner.ID != "" {
				t.Fatal("two send intents acquired the same incident and destination")
			}
			winner = result.notice
		} else if !ports.Is(result.err, ports.ErrRequestConflict) && !ports.Is(result.err, ports.ErrStaleRequest) {
			t.Fatal(result.err)
		}
	}
	if winner.ID == "" {
		t.Fatal("neither route acquired the send intent")
	}
	_, err = service.VerifyAttempt(ctx, caller, ports.ChannelCodex, winner.RouteID, winner.ID, winner.Attempt)
	must(t, err)
	must(t, service.Revoke(ctx, caller, winner.RouteID))
	_, err = service.VerifyAttempt(ctx, caller, ports.ChannelCodex, winner.RouteID, winner.ID, winner.Attempt)
	requireCode(t, err, ports.ErrNotFound)
	queue.targets[concurrentTarget] = true
	saved, err := p.Parent(ctx, root)
	must(t, err)
	must(t, p.RequestParentStop(ctx, root, saved.Epoch))
	_, err = service.Begin(ctx, caller, ports.ChannelCodex, staleRoute.ID, stale[0].ID)
	requireCode(t, err, ports.ErrStaleRequest)
	queue.targets[staleTarget] = true
	must(t, observer.DeliverBoardCodex(ctx, service, caller, authenticate, queue))
	if len(queue.sent) != 1 {
		t.Fatal("a stale occurrence became sendable after re-verification")
	}
}

// The controller fixture replaces the database adapter with an isolated parent
// ledger. Authorization, placement validation, routing and inbox use production.
type unifiedNoticeController struct {
	*controlAuthority
	parents *sqlite.Parents
	ledger  ports.BoardNotificationStore
	root    *ports.TaskID
}

func (a unifiedNoticeController) BoardNotifications() ports.BoardNotificationStore { return a.ledger }

func (a unifiedNoticeController) ClusterBoardAuthority(ctx context.Context, _ ports.ClusterBoardReadScope) (ports.ClusterBoardAuthorityView, error) {
	view := ports.ClusterBoardAuthorityView{Now: time.Now(), Nodes: map[ports.NodeID]ports.NodeObservation{"east": a.node}}
	if *a.root != "" {
		p, err := a.parents.Parent(ctx, *a.root)
		if err != nil {
			return view, err
		}
		view.Parents = []ports.ParentSnapshot{p}
	}
	return view, nil
}

func (a unifiedNoticeController) CreateParent(ctx context.Context, req ports.ParentAdmission) (ports.ParentSnapshot, error) {
	return a.parents.CreateParent(ctx, req)
}

func (a unifiedNoticeController) FindParentRequest(ctx context.Context, req ports.RequestIntent) (*ports.ParentSnapshot, error) {
	return a.parents.FindParentRequest(ctx, req)
}

func (a unifiedNoticeController) Parent(ctx context.Context, id ports.TaskID) (ports.ParentSnapshot, error) {
	return a.parents.Parent(ctx, id)
}

func (a unifiedNoticeController) ResolveMember(ctx context.Context, id ports.TaskID) (*ports.TaskBinding, error) {
	return a.parents.ResolveMember(ctx, id)
}

func (a unifiedNoticeController) ReadParentNoticeInbox(ctx context.Context, id ports.TaskID, caller ports.Caller) ([]ports.ParentExceptionNotice, error) {
	if caller.Authority != ports.ClusterAuthority {
		return nil, nil
	}
	caller.Authority = ports.LocalAuthority
	return a.parents.ReadParentNoticeInbox(ctx, id, caller)
}

func (a unifiedNoticeController) ReadReceipts(ctx context.Context, actor ports.PrincipalID, req ports.ReceiptsRequest) (ports.ReceiptsView, error) {
	return a.parents.ReadReceipts(ctx, actor, req)
}

func (a unifiedNoticeController) AcknowledgeReceipt(ctx context.Context, actor ports.PrincipalID, req ports.ReceiptAckRequest) (ports.ConsumerPosition, error) {
	return a.parents.AcknowledgeReceipt(ctx, actor, req)
}

func testUnifiedRemoteNoticeOrigin(t *testing.T) {
	f := newLocal(t)
	p := workflowService(t, f)
	binding := ports.NodeBinding{Cluster: "team", Node: "east", Instance: "synthetic"}
	nodeView := ports.NodeObservation{Binding: binding, Current: true, Ready: true, Capacity: 1, Repositories: []ports.RepoAlias{"demo"},
		Runtime: &ports.RuntimeInstance{Binding: &binding, Declaration: ports.RuntimeDeclaration{Policy: ports.ObserverOnly, Handover: ports.RuntimeHandoverVersion}}}
	a := unifiedNoticeController{controlAuthority: &controlAuthority{node: nodeView}, parents: p, ledger: f.store.BoardNotifications(), root: new(ports.TaskID)}
	node := &cluster.Node{Binding: binding, Repositories: map[ports.RepoAlias]ports.Repository{"demo": f.repo},
		Codec: f.app.Codec, Observation: func(context.Context) (ports.NodeObservation, error) { return nodeView, nil }}
	local := f.cfg.Principals["fixture"]
	local.DSHSession = "session-aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	remote := local
	remote.Authority, remote.Token = ports.ClusterAuthority, "isolated-notices-controller-test-token"
	grants := cluster.Grants{Authority: a, Principals: map[ports.PrincipalID]cluster.PrincipalGrant{
		remote.Name: {Scopes: remote.Scopes, Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{"east": {"demo": true}}},
	}}
	layout := host.LayoutFromEnv()
	must(t, os.MkdirAll(layout.StateRoot, 0700))
	service := cluster.Service{Authority: a, Index: a, Auth: grants, NodesRPC: controlTraceNode{node}, RPCTimeout: time.Second,
		ParentNoticePolicy: layout.ParentNotificationPolicy}
	harness := httptest.NewUnstartedServer(nil)
	t.Cleanup(harness.Close)
	cfg := auth.Config{AllowedHosts: map[string]bool{harness.Listener.Addr().String(): true}, MaxBodyBytes: 1 << 20,
		Principals: map[ports.PrincipalID]auth.Principal{remote.Name: remote}}
	policy := auth.NewConfigStore(cfg)
	controllerGateway := host.NewClusterGateway(service, ports.InsightPricing{}, nil)
	controller := (&rest.Service{ConfigSource: policy.Current, Ops: catalog.ServerOperations(ports.ClusterAuthority, false),
		Gateway: controllerGateway}).NewHandler()
	harness.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.String(), string(local.DSHSession)) || strings.Contains(r.URL.String(), session) ||
			r.Header.Get(sources.DSHRegistrationHeader) == string(local.DSHSession) {
			t.Error("raw session ID crossed the controller boundary")
		}
		controller.ServeHTTP(w, r)
	})
	harness.StartTLS()
	local.TaskSources = &auth.TaskSources{Local: "desk", Clusters: []auth.TaskCluster{
		{ID: "team", Origin: harness.URL, Client: harness.Client(), Token: remote.Token},
	}}
	f.cfg.Principals[local.Name] = local
	h := f.handler()
	mcp := func(tool string, args map[string]any) envelope.Result {
		t.Helper()
		reply, _ := callMCP(t, f.ctx, h, local.Token, "", tool, args)
		if strings.Contains(string(reply.Data), string(local.DSHSession)) || strings.Contains(string(reply.Data), f.repo.Root) {
			t.Fatalf("private registration exposed: %s", reply.Data)
		}
		return reply
	}
	spec := decode[map[string]any](t, []byte(workflowServiceSpec))
	args := map[string]any{"repo": "demo", "node": "team:east", "spec": spec}
	assertNoticeDestination(t, mcp("ato_validate", args), "origin_dsh_inbox", "")
	args["request_id"] = "registered-parent"
	bound := assertNoticeDestination(t, mcp("ato_submit", args), "origin_dsh_inbox", "")
	initial, err := p.Parent(f.ctx, bound.Task)
	must(t, err)
	origin := record.ParentSubmissionOrigin(initial)
	if origin.Kind != "dsh" || origin.SessionID == nil || *origin.SessionID != string(local.DSHSession) {
		t.Fatalf("controller did not freeze the authenticated origin: %+v", origin)
	}
	doc := parentCheckpoint(t, initial.Document)
	doc["status"], doc["reason"] = "blocked", "REVIEW_CHANGES_REQUESTED"
	member := doc["nodes"].(map[string]any)["first"].(map[string]any)
	member["state"], member["generation"], member["error"] = "blocked", 1, "REVIEW_CHANGES_REQUESTED"
	next := initial
	next.Document, err = contract.Encode(doc)
	must(t, err)
	must(t, p.SaveTransition(f.ctx, ports.ParentTransition{Before: initial, After: next}))
	query := map[string]any{"task_id": "team:" + string(bound.Task)}
	inbox := func() []ports.ParentExceptionNotice {
		t.Helper()
		reply := mcp("ato_status", query)
		requireReply(t, reply, "")
		return decode[struct {
			Notices []ports.ParentExceptionNotice `json:"parent_exception_inbox"`
		}](t, reply.Data).Notices
	}
	entries := inbox()
	if len(entries) != 1 || !entries[0].Current || entries[0].MemberID != initial.Children[0].Task.ID {
		t.Fatalf("routed inbox lost the current member blocker: %+v", entries)
	}
	activeStatus := mcp("ato_status", query)
	requireReply(t, activeStatus, "")
	if strings.Contains(string(activeStatus.Data), "NO_ORIGIN_DESTINATION") || !strings.Contains(string(activeStatus.Data), "origin_dsh_inbox") {
		t.Fatalf("registered inbox and intervention disagree: %s", activeStatus.Data)
	}
	mute := func(enabled bool) {
		t.Helper()
		settings := map[string]any{}
		if enabled {
			settings["muted_repos"] = []string{f.repo.Root}
		}
		must(t, os.WriteFile(filepath.Join(layout.StateRoot, "settings.json"), []byte(jsonText(t, settings)), 0600))
	}
	mute(true)
	delete(args, "request_id")
	assertNoticeDestination(t, mcp("ato_validate", args), "origin_dsh_inbox", "REPOSITORY_MUTED")
	args["request_id"] = "muted-new"
	assertNoticeDestination(t, mcp("ato_submit", args), "origin_dsh_inbox", "REPOSITORY_MUTED")
	args["request_id"] = "registered-parent"
	retry := assertNoticeDestination(t, mcp("ato_submit", args), "origin_dsh_inbox", "REPOSITORY_MUTED")
	if retry.Task != bound.Task || len(inbox()) != 0 {
		t.Fatal("replay and inbox disagree on frozen repository policy")
	}
	mute(false)
	t.Run("controller delivery policy", func(t *testing.T) {
		*a.root = bound.Task
		testControllerNoticeRoutes(t, f, controllerGateway.Backend.Notification.(application.BoardNotifications), controllerGateway.Backend.Board, remote, initial, mute)
	})
	mute(false)
	if again := inbox(); len(again) != 1 || again[0].ID != entries[0].ID {
		t.Fatalf("reading twice changed inbox identity: %+v", again)
	}

	// Acknowledging the authoritative parent receipt advances only this
	// consumer. It leaves the current blocker and notice intact.
	receipts := mcp("ato_receipts", map[string]any{"task_id": query["task_id"], "consumer": "notice-fixture"})
	requireReply(t, receipts, "")
	type noticeReceipts struct {
		Receipts []struct {
			ID     string `json:"receipt_id"`
			Cursor int64  `json:"cursor"`
		} `json:"receipts"`
	}
	page := decode[noticeReceipts](t, receipts.Data)
	if len(page.Receipts) != 1 {
		t.Fatalf("receipt view before acknowledgement: %s", receipts.Data)
	}
	ack := map[string]any{"task_id": query["task_id"], "consumer": "notice-fixture", "cursor": page.Receipts[0].Cursor,
		"receipt_id": page.Receipts[0].ID, "request_id": "read-receipt"}
	requireReply(t, mcp("ato_receipt_ack", ack), "")
	receipts = mcp("ato_receipts", map[string]any{"task_id": query["task_id"], "consumer": "notice-fixture"})
	requireReply(t, receipts, "")
	page = decode[noticeReceipts](t, receipts.Data)
	if len(page.Receipts) != 0 {
		t.Fatalf("receipt cursor did not advance: %s", receipts.Data)
	}
	if again := inbox(); len(again) != 1 || again[0].ID != entries[0].ID {
		t.Fatalf("acknowledgement settled a business blocker: %+v", again)
	}
	saved, err := p.Parent(f.ctx, bound.Task)
	must(t, err)
	if saved.Status != "blocked" || saved.Children[0].State != "blocked" {
		t.Fatalf("read receipt changed execution: %+v", saved)
	}
	remote.DSHSession = "session-bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	cfg.Principals[remote.Name] = remote
	policy.Swap(cfg)
	if len(inbox()) != 0 {
		t.Fatal("old registration read the inbox after controller reload")
	}
	replayed := assertNoticeDestination(t, mcp("ato_submit", args), "workbench", "ORIGIN_SESSION_UNVERIFIED")
	if replayed.Task != bound.Task {
		t.Fatal("policy change caused a second admission")
	}
	args["request_id"] = "mismatched-parent"
	unbound := assertNoticeDestination(t, mcp("ato_submit", args), "workbench", "ORIGIN_SESSION_UNVERIFIED")
	saved, err = p.Parent(f.ctx, unbound.Task)
	must(t, err)
	if record.ParentSubmissionOrigin(saved).SessionID != nil {
		t.Fatal("mismatched registration was frozen on the task")
	}

	ca := filepath.Join(f.root, "controller.pem")
	must(t, os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: harness.Certificate().Raw}), 0600))
	registry := filepath.Join(f.root, "sources.json")
	must(t, os.WriteFile(registry, []byte(jsonText(t, map[string]any{"clusters": []any{map[string]any{
		"id": "team", "origin": harness.URL, "ca_file": ca, "token_env": "ATO_SERVER_TOKEN_NOTICE_FIXTURE",
	}}})), 0600))
	t.Setenv("ATO_SOURCES_FILE", registry)
	t.Setenv("ATO_SERVER_TOKEN_NOTICE_FIXTURE", remote.Token)
	t.Setenv("ATO_SUBMISSION_KIND", "codex")
	t.Setenv("CODEX_THREAD_ID", session)
	specPath := filepath.Join(f.root, "remote.json")
	must(t, os.WriteFile(specPath, []byte(workflowServiceSpec), 0600))
	flags := []string{"--repo", "@demo", "--node", "team:east", "--spec", specPath}
	preview := func() envelope.Result {
		return cliReply(t, f.ctx, cli.Options{}, append([]string{"project", "validate"}, flags...)...)
	}
	assertNoticeDestination(t, preview(), "workbench", "ORIGIN_SESSION_UNVERIFIED")
	home := os.Getenv("CODEX_HOME")
	must(t, os.Mkdir(home, 0700))
	rollout := filepath.Join(home, "submitter.jsonl")
	must(t, os.WriteFile(rollout, []byte(jsonText(t, map[string]any{"type": "session_meta", "payload": map[string]string{"id": session}})+"\n"), 0600))
	index := openSQLite(t, filepath.Join(home, "state_1.sqlite"))
	_, err = index.ExecContext(f.ctx, "CREATE TABLE threads(id text, rollout_path text)")
	must(t, err)
	_, err = index.ExecContext(f.ctx, "INSERT INTO threads VALUES(?,?)", session, rollout)
	must(t, err)
	assertNoticeDestination(t, preview(), "workbench", "ORIGIN_ON_SUBMITTING_HOST")
	admitted := cliReply(t, f.ctx, cli.Options{}, append(append([]string{"run"}, flags...), "--request-id", "remote-cli-notice")...)
	cliTask := assertNoticeDestination(t, admitted, "workbench", "ORIGIN_ON_SUBMITTING_HOST")
	if strings.Contains(string(admitted.Data), f.repo.Root) {
		t.Fatal("controller returned frozen checkout path")
	}
	saved, err = p.Parent(f.ctx, cliTask.Task)
	must(t, err)
	if record.ParentSubmissionOrigin(saved).SessionID != nil {
		t.Fatal("remote CLI admission used the submitter's private thread as a controller destination")
	}
	// Controller-owned Codex enrollment uses the controller's verified index
	// and the same frozen repository as its authority outbox.
	provider := filepath.Join(f.root, ".local/share/ctask-agent-clis/node_modules/.bin/codex")
	must(t, os.MkdirAll(filepath.Dir(provider), 0700))
	must(t, os.WriteFile(provider, []byte("#!/bin/sh\nexit 99\n"), 0700))
	t.Setenv("ATO_CODEX_BIN", provider)
	service.Origin = func(ctx context.Context, _ ports.Caller) (ports.SubmissionOrigin, error) {
		return host.SubmissionOrigin(ctx, auth.LocalCaller())
	}
	gw := host.NewClusterGateway(service, ports.InsightPricing{}, nil)
	c := auth.NetworkCaller(remote, ports.OriginREST, ports.ClusterAuthority)
	enrolled := remote
	enrolled.NotificationTargets = map[ports.NotificationChannel][]string{ports.ChannelCodex: {session}}
	enrolledCtx := auth.WithPrincipal(f.ctx, enrolled)
	spec["integration_node_id"], spec["final_node_id"] = "east", "east"
	spec["children"].([]any)[0].(map[string]any)["execution_node_id"] = "east"
	payload, err := json.Marshal(spec)
	must(t, err)
	src := ports.SpecSource{RepoAlias: "demo", RawSpec: payload}
	creation := ports.SubmitRequest{SpecSource: src, Key: new(ports.RequestKey("controller-codex"))}
	submit := func(want ports.ErrorCode) ports.TaskID {
		t.Helper()
		receipt, err := service.Submit(enrolledCtx, c, creation)
		must(t, err)
		reply := envelope.OK(gw.PresentSubmission(enrolledCtx, receipt))
		if strings.Contains(string(reply.Data), f.repo.Root) {
			t.Fatal("policy repository escaped redaction")
		}
		return assertNoticeDestination(t, reply, "origin_codex", want).Task
	}
	ctl := submit("")
	cp, err := p.Parent(f.ctx, ctl)
	must(t, err)
	doc = parentCheckpoint(t, cp.Document)
	doc["status"], doc["reason"] = "blocked", "REVIEW_CHANGES_REQUESTED"
	n := doc["nodes"].(map[string]any)["first"].(map[string]any)
	n["state"], n["error"] = "blocked", "REVIEW_CHANGES_REQUESTED"
	next = cp
	next.Document, err = contract.Encode(doc)
	must(t, err)
	must(t, p.SaveTransition(f.ctx, ports.ParentTransition{Before: cp, After: next}))
	out := record.ParentOutbox{Store: p}
	events, err := out.Pending(f.ctx)
	must(t, err)
	if len(events) != 1 || events[0].TaskID != ctl || events[0].Repository != f.repo {
		t.Fatalf("wrong authority binding: %+v", events)
	}
	mute(true)
	if submit("REPOSITORY_MUTED") != ctl {
		t.Fatal("controller replay changed task")
	}
	current, err := layout.ParentNotificationPolicy(f.ctx, events[0].Repository)
	must(t, err)
	if !slices.Contains(current.Muted, events[0].Repository.Key) {
		t.Fatal("native observer would send muted repository")
	}
	mute(false)
	if submit("") != ctl {
		t.Fatal("unmute changed idempotent binding")
	}
	// This legacy workflow has an authority outbox and no submission
	// subscription. Replaying the same request still checks enrollment.
	revokedCtx := auth.WithPrincipal(f.ctx, remote)
	retained, err := service.Submit(revokedCtx, c, creation)
	must(t, err)
	withdrawn := assertNoticeDestination(t, envelope.OK(gw.PresentSubmission(revokedCtx, retained)), "workbench", "NO_ORIGIN_DESTINATION")
	if withdrawn.Task != ctl {
		t.Fatal("withdrawing the destination changed the original admission")
	}
}

const fixtureChat = "tenant_fixture/cli_fixture/oc_fixture"

func testControllerNoticeRoutes(t *testing.T, f *localFixture, svc application.BoardNotifications, board ports.ExecutionBoardService,
	principal auth.Principal, p ports.ParentSnapshot, mute func(bool),
) {
	svc.Board = board
	principal.Personal = true
	principal.Scopes[ports.ScopeHuman] = true
	principal.NotificationTargets = map[ports.NotificationChannel][]string{ports.ChannelCodex: {session}, ports.ChannelFeishu: {fixtureChat}}
	ctx := auth.WithPrincipal(auth.WithConfig(f.ctx, auth.Config{Principals: map[ports.PrincipalID]auth.Principal{principal.Name: principal}}), principal)
	caller := auth.NetworkCaller(principal, ports.OriginREST, ports.ClusterAuthority)
	root := p.Task.ID
	for _, id := range []ports.TaskID{root, p.Children[0].Task.ID, p.Final.Task.ID} {
		code, err := svc.DeliveryMute(ctx, caller, id, ports.BoardNoticeBlocked)
		must(t, err)
		if code != "" {
			t.Fatalf("allowed binding %s: %s", id, code)
		}
	}
	routes := []ports.NotificationRoute{
		{Root: root, Task: root, Channel: ports.ChannelCodex, Target: session},
		{Root: root, Task: p.Children[0].Task.ID, Channel: ports.ChannelFeishu, Target: fixtureChat},
	}
	for i, r := range routes {
		r.Events = []ports.BoardNoticeKind{ports.BoardNoticeBlocked}
		route, err := svc.Subscribe(ctx, caller, ports.RequestKey("cluster-"+string(r.Channel)), r)
		must(t, err)
		routes[i] = route
	}
	waiting := func(r ports.NotificationRoute, n int) ports.BoardNotice {
		t.Helper()
		rows, err := svc.Pending(ctx, caller, r.ID)
		must(t, err)
		if len(rows) != n {
			t.Fatalf("expected %d current events, got %+v", n, rows)
		}
		if n > 0 {
			return rows[0]
		}
		return ports.BoardNotice{}
	}
	for _, r := range routes {
		row := waiting(r, 1)
		mute(true)
		waiting(r, 0)
		_, err := svc.Begin(ctx, caller, r.Channel, r.ID, row.ID)
		requireCode(t, err, ports.ErrStaleRequest)
		mute(false)
		if waiting(r, 1).ID != row.ID {
			t.Fatal("muting changed an unattempted occurrence")
		}
	}
	mute(true)
	for _, id := range []ports.TaskID{root, p.Children[0].Task.ID, p.Final.Task.ID} {
		code, err := svc.DeliveryMute(ctx, caller, id, ports.BoardNoticeBlocked)
		must(t, err)
		if code != "REPOSITORY_MUTED" {
			t.Fatalf("muted binding %s: %s", id, code)
		}
	}
	mute(false)
	r := routes[1]
	intent, err := svc.Begin(ctx, caller, r.Channel, r.ID, waiting(r, 1).ID)
	must(t, err)
	mute(true)
	_, err = svc.VerifyFeishuAttempt(ctx, caller, r.ID, intent.ID, intent.Attempt)
	requireCode(t, err, ports.ErrStaleRequest)
	mute(false)
	waiting(r, 0)
	waiting(routes[0], 1)
	queue := &unifiedNoticeQueue{targets: map[string]bool{session: true}}
	login := func(context.Context) context.Context { return ctx }
	must(t, observer.DeliverBoardCodex(ctx, svc, caller, login, queue))
	if len(queue.sent) != 1 {
		t.Fatalf("restored Codex route sent %d times", len(queue.sent))
	}
	waiting(routes[0], 0)
}

func testUnifiedBudgetOverlap(t *testing.T) {
	r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "codex"}, "max_review_rounds": 2}, nil)
	r.onReview = func(ports.ReviewRequest) ports.ReviewResult {
		return regressionVerdict("request_changes", regressionFinding("F1"))
	}
	r.run(t, "blocked", "REVIEW_CHANGES_REQUESTED")
	const secondThread = "55555555-5555-4555-8555-555555555555"
	s, c, login := unifiedNoticeBoard(t, r.localFixture, nil, session, secondThread)
	usePanelsLauncher(r)
	ctx := login(r.ctx)
	question := pendingReviewBudget(t, r)
	route, err := s.Subscribe(ctx, c, "standalone-both", ports.NotificationRoute{Task: taskOne, Channel: ports.ChannelCodex, Target: session, Events: []ports.BoardNoticeKind{ports.BoardNoticeQuestion, ports.BoardNoticeBlocked}})
	must(t, err)
	notices, err := s.Pending(ctx, c, route.ID)
	must(t, err)
	if len(notices) != 2 || notices[0].Incident == "" || notices[0].Incident != notices[1].Incident {
		t.Fatalf("review and blocker are not bound: %+v", notices)
	}
	queue := &unifiedNoticeQueue{targets: map[string]bool{session: true}}
	for range 3 {
		must(t, observer.DeliverBoardCodex(ctx, s, c, login, queue))
	}
	if len(queue.sent) != 1 {
		t.Fatalf("standalone pushes %d", len(queue.sent))
	}
	receipt, err := s.Receipts(ctx, c, route.ID, ports.BoardNoticeSent, "")
	must(t, err)
	if len(receipt.Deliveries) != 1 || receipt.Deliveries[0].OccurrenceID != question.Occurrence.ID {
		t.Fatalf("wrong occurrence: %+v", receipt)
	}
	late, err := s.Subscribe(ctx, c, "budget-pending-decision", ports.NotificationRoute{Task: taskOne, Channel: ports.ChannelCodex, Target: secondThread, Events: []ports.BoardNoticeKind{ports.BoardNoticeQuestion}})
	must(t, err)
	open, err := s.Pending(ctx, c, late.ID)
	must(t, err)
	if len(open) != 1 || open[0].OccurrenceID != question.Occurrence.ID {
		t.Fatal("missing current budget question")
	}
	answer := jsonText(t, map[string]any{"answer": "1", "occurrence_id": question.Occurrence.ID})
	decisionFromMutation(t, replyFrom(t, r.handler(), request(r.ctx, http.MethodPost, taskPath(taskOne)+"/questions/"+string(question.ID)+"/answer", answer, "extend-review")))
	_, err = s.Begin(ctx, c, late.Channel, late.ID, open[0].ID)
	requireCode(t, err, ports.ErrStaleRequest)
	must(t, s.Revoke(ctx, c, late.ID))
	_, err = s.Begin(ctx, c, route.Channel, route.ID, notices[1].ID)
	requireCode(t, err, ports.ErrStaleRequest)
	requireReply(t, panelsCLI(t, r, "resume", string(taskOne), "--foreground", "--request-id", "new-budget-run"), "")
	current := pendingReviewBudget(t, r)
	if current.Occurrence.ID == question.Occurrence.ID {
		t.Fatal("old occurrence survived resume")
	}
	next, err := s.Pending(ctx, c, route.ID)
	must(t, err)
	if len(next) != 2 || next[0].Incident == notices[0].Incident || next[0].OccurrenceID != current.Occurrence.ID {
		t.Fatalf("old event or missing new occurrence: %+v", next)
	}
	for range 2 {
		must(t, observer.DeliverBoardCodex(ctx, s, c, login, queue))
	}
	if len(queue.sent) != 2 {
		t.Fatalf("new incident not delivered once: %d", len(queue.sent))
	}
	must(t, s.Revoke(ctx, c, route.ID))
	replacement, err := s.Subscribe(ctx, c, "renew-standalone", ports.NotificationRoute{Task: taskOne, Channel: route.Channel, Target: session, Events: route.Events})
	must(t, err)
	remaining, err := s.Pending(ctx, c, replacement.ID)
	must(t, err)
	if len(remaining) != 0 {
		t.Fatal("resubscription reopened a sent incident")
	}
}

func testUnifiedOriginOutbox(t *testing.T) {
	for _, state := range []ports.NoticeState{ports.NoticeUnsupported, ports.NoticeUnknown, ports.NoticeSent} {
		for _, restoreRoot := range []bool{false, true} {
			if restoreRoot && state != ports.NoticeUnsupported {
				continue
			}
			name := string(state)
			if restoreRoot {
				name += "-root"
			}
			t.Run(name, func(t *testing.T) {
				f := newLocal(t)
				p, start := seedParentFrom(t, f, []string{"review"}, json.RawMessage(`[{"id":"review","depends_on":[],"spec":{"base_ref":"fixture-base","worker_contract":{"acceptance":[]}}}]`), ports.Caller{Principal: "fixture"}, ports.SubmissionOrigin{Kind: "codex", SessionID: pointer(session)})
				trust := host.LocalTrust{Parents: p, Rows: f.store, Repos: f.queries.Repos}
				f.queries.Auth = trust
				next := start
				raw := parentCheckpoint(t, start.Document)
				raw["status"], raw["reason"] = "blocked", "REVIEW_CHANGES_REQUESTED"
				n := raw["nodes"].(map[string]any)["review"].(map[string]any)
				n["state"], n["error"], n["generation"] = "blocked", "REVIEW_CHANGES_REQUESTED", 1
				var err error
				next.Document, err = contract.Encode(raw)
				must(t, err)
				must(t, p.SaveTransition(f.ctx, ports.ParentTransition{Before: start, After: next}))
				s, c, login := unifiedNoticeBoard(t, f, p, session)
				s.CodexReady = func(context.Context, string) bool { return false }
				s.ParentOrigin = (sqlite.LocalOutbox{Local: f.store, Parents: p}).ParentBlockerDelivery
				ctx := login(f.ctx)
				subscribe := func(id ports.TaskID) ports.NotificationRoute {
					t.Helper()
					r, err := s.Subscribe(ctx, c, ports.RequestKey("native-"+string(id)), ports.NotificationRoute{Root: start.Task.ID, Task: id, Channel: ports.ChannelCodex, Target: session, Events: []ports.BoardNoticeKind{ports.BoardNoticeBlocked}})
					must(t, err)
					return r
				}
				root := subscribe(start.Task.ID)
				member := subscribe(start.Children[0].Task.ID)
				assertPending := func(count int) {
					t.Helper()
					for _, r := range []ports.NotificationRoute{root, member} {
						rows, err := s.Pending(ctx, c, r.ID)
						must(t, err)
						if len(rows) != count {
							t.Fatalf("outbox %s, pending %+v for %s", state, rows, r.Task)
						}
					}
				}
				outbox := record.ParentOutbox{Store: p}
				rows, err := outbox.Pending(ctx)
				must(t, err)
				if len(rows) != 1 {
					t.Fatalf("missing authority event: %+v", rows)
				}
				assertPending(0)
				claim, err := outbox.Claim(ctx, rows[0])
				must(t, err)
				if claim == nil {
					t.Fatal("authority lost claim")
				}
				assertPending(0)
				queue := &unifiedNoticeQueue{targets: map[string]bool{}}
				if state == ports.NoticeUnsupported {
					ok, err := outbox.DisposeBeforeSend(ctx, *claim, state, new(ports.ErrorCode("INVALID_NOTICE_TARGET")))
					must(t, err)
					if !ok {
						t.Fatal("unsupported destination did not settle")
					}
					assertPending(1)
					must(t, observer.DeliverBoardCodex(ctx, s, c, login, queue))
					if len(queue.sent) != 0 {
						t.Fatal("invalid destination reached queue")
					}
					card, err := s.Board.Group(ctx, c, start.Task.ID)
					must(t, err)
					warning, err := s.Intervention(ctx, c, card.Root)
					must(t, err)
					if warning == nil || warning.NextStep == "" || len(warning.Deliveries) < 2 || warning.Deliveries[0].Reason != "INVALID_NOTICE_TARGET" || warning.Deliveries[1].Reason != "INVALID_NOTICE_TARGET" {
						t.Fatalf("missing fallback warning: %+v", warning)
					}
					revoked := s
					revoked.AuthorizeTarget = func(context.Context, ports.Caller, ports.NotificationRoute) bool { return false }
					queue.targets[session] = true
					must(t, observer.DeliverBoardCodex(ctx, revoked, c, login, queue))
					if len(queue.sent) != 0 {
						t.Fatal("lost authorization reached queue")
					}
					keep, drop := member, root
					if restoreRoot {
						keep, drop = root, member
					}
					must(t, s.Revoke(ctx, c, drop.ID))
					s.CodexReady = func(context.Context, string) bool { return true }
					for range 3 {
						must(t, observer.DeliverBoardCodex(ctx, s, c, login, queue))
					}
					if len(queue.sent) != 1 {
						t.Fatalf("restored routes sent %d times", len(queue.sent))
					}
					page, err := s.Receipts(ctx, c, keep.ID, ports.BoardNoticeSent, "")
					must(t, err)
					if len(page.Deliveries) != 1 {
						t.Fatal("surviving route did not deliver")
					}
					_, err = s.Pending(ctx, c, drop.ID)
					requireCode(t, err, ports.ErrNotFound)
					return
				}
				attempt, err := outbox.Begin(ctx, *claim, nil)
				must(t, err)
				if attempt == nil {
					t.Fatal("missing native send intent")
				}
				assertPending(0)
				if state == ports.NoticeSent {
					receipt, err := queue.Send(ctx, *attempt)
					must(t, err)
					ok, err := outbox.Finish(ctx, *attempt, *receipt)
					must(t, err)
					if !ok {
						t.Fatal("native confirmation rejected")
					}
				}
				previousCalls := len(queue.sent)
				queue.targets[session] = true
				assertPending(0)
				card, err := s.Board.Group(ctx, c, start.Task.ID)
				must(t, err)
				status, err := s.Intervention(ctx, c, card.Root)
				must(t, err)
				if status == nil || len(status.Deliveries) == 0 || status.Deliveries[0].State != state {
					t.Fatalf("missing current native evidence: %+v", status)
				}
				must(t, observer.DeliverBoardCodex(ctx, s, c, login, queue))
				if len(queue.sent) != previousCalls {
					t.Fatalf("repeated native attempt %s", state)
				}
			})
		}
	}
}

// Exercise the parent engine against a real isolated Git product and the
// review executor. Only the worker adapters and external send effects are fixtures.
func testUnifiedReviewWorkflow(t *testing.T) {
	t.Setenv("ATO_INTEGRATION_GIT", "1")
	f := newLocal(t)
	git := initGitFixture(t, f)
	git(f.repo.Root, "commit", "--allow-empty", "-m", "base")
	raw, err := contract.ParseObject([]byte(workflowServiceSpec), ports.ErrInvalidSpec)
	must(t, err)
	raw["base_ref"] = string(git(f.repo.Root, "rev-parse", "HEAD"))
	items := raw["children"].([]any)
	first := items[0].(map[string]any)
	first["reviewer"] = map[string]any{"agent": map[string]any{"kind": "codex"}, "max_review_rounds": 2}
	worker := first["worker_contract"].(map[string]any)
	worker["max_attempts"] = 2
	worker["acceptance"] = []any{map[string]any{"id": "check", "description": "check", "kind": "command", "checks": [][]string{{"/usr/bin/true"}}}}
	for _, name := range []string{"build", "package", "ship"} {
		items = append(items, map[string]any{"child_key": name, "depends_on": []string{"first"}, "worker_contract": raw["worker_contract"]})
	}
	raw["children"] = items
	doc, err := contract.Encode(raw)
	must(t, err)
	codec := contract.Codec{Exec: platform.Executor{}, ATOHome: os.Getenv("ATO_HOME")}
	def, err := codec.NormalizeParent(f.ctx, ports.SpecNormalization{Repository: f.repo, Source: ports.SpecSource{RepoAlias: f.repo.Alias, RawSpec: doc}})
	must(t, err)
	var launches []ports.RunPreparation
	workers, rounds := 0, 0
	adapter := fixtureWorkerFunc(func(req ports.WorkerRequest) ports.WorkerResult {
		workers++
		must(t, os.WriteFile(filepath.Join(req.Worktree, "app.py"), []byte(strings.Repeat("# fix\n", workers)), 0600))
		result := ports.WorkerResult{Status: ports.WorkerCompleted, Reported: true}
		for _, item := range req.RepairItems {
			result.RepairChecks = append(result.RepairChecks, ports.WorkerRepairCheck{
				ItemID: item.ID, Verified: true, Path: "app.py", Lines: "L1", Observation: fixtureObservation(item, "fixture checked "),
			})
		}
		return result
	})
	env := newLocalGitParentEnv(t, f, codec, map[ports.ProviderKind]ports.WorkerAdapter{ports.ProviderCodex: adapter},
		historicalChildRuntime{ChildRuntime: &host.RuntimeHost{App: f.app, Queries: f.queries}, store: f.store}, func(p ports.RunPreparation) { launches = append(launches, p) })
	env.executor.Proof, env.executor.Publication = f.store, f.store
	env.executor.Packages = verification.Packages{Git: env.repository, Exec: platform.Executor{}, Env: []string{}}
	env.executor.Reviewers = map[ports.ProviderKind]ports.ReviewAdapter{ports.ProviderCodex: fixtureReviewFunc(func(req ports.ReviewRequest) ports.ReviewResult {
		rounds++
		return fixtureCoverage(t, req, def.Children[0].Spec.Contract.Acceptance, regressionVerdict("request_changes", regressionFinding("F1")))
	})}
	p, err := env.authority.CreateParent(f.ctx, ports.ParentAdmission{Definition: def, Request: ports.RequestIntent{Caller: ports.Caller{Principal: "fixture"}, Operation: ports.OpSubmit, Key: "checks-review", Digest: def.Digest}, Origin: ports.SubmissionOrigin{Kind: "codex", SessionID: pointer(session)}})
	must(t, err)
	root := p.Task.ID
	must(t, env.engine.TickLocal(f.ctx, root))
	if len(launches) != 1 {
		t.Fatalf("unexpected launches: %d", len(launches))
	}
	prep := launches[0]
	must(t, env.executor.Execute(f.ctx, prep))
	run, err := f.store.Run(f.ctx, prep.RunID)
	must(t, err)
	progress, err := f.store.ReadCheckProgress(f.ctx, prep.Task.ID, prep.RunID)
	must(t, err)
	if workers != 2 || rounds != 2 || run.State != ports.RunSettled || run.FinishedAt == nil || progress.LastSettled == nil || !progress.LastSettled.Result.Passed {
		t.Fatalf("workers=%d review=%d run=%+v checks=%+v", workers, rounds, run, progress)
	}
	const memberTarget = "66666666-6666-4666-8666-666666666666"
	const parentTarget = "77777777-7777-4777-8777-777777777777"
	trust := host.LocalTrust{Parents: env.authority, Rows: f.store, Repos: f.queries.Repos}
	f.queries.Parent = &application.ParentCommands{Service: parent.Service{Authority: env.authority, Auth: trust}}
	f.queries.Auth = trust
	const other = "33333333-3333-4333-8333-333333333333"
	s, c, login := unifiedNoticeBoard(t, f, env.authority, session, other, memberTarget, parentTarget)
	s.ParentOrigin = (sqlite.LocalOutbox{Local: f.store, Parents: env.authority}).ParentBlockerDelivery
	member := prep.Task.ID
	principal := f.cfg.Principals[c.Principal]
	principal.NotificationTargets[ports.ChannelFeishu] = []string{fixtureChat}
	f.cfg.Principals[c.Principal] = principal
	ctx := login(f.ctx)
	route := func(id ports.TaskID, channel ports.NotificationChannel, target, key string, events ...ports.BoardNoticeKind) ports.NotificationRoute {
		t.Helper()
		sub, err := s.Subscribe(ctx, c, ports.RequestKey(key), ports.NotificationRoute{Root: root, Task: id, Channel: channel, Target: target, Events: events})
		must(t, err)
		return sub
	}
	route(member, ports.ChannelCodex, memberTarget, "early-member", ports.BoardNoticeQuestion, ports.BoardNoticeBlocked)
	route(member, ports.ChannelCodex, parentTarget, "early-question", ports.BoardNoticeQuestion)
	route(root, ports.ChannelCodex, parentTarget, "early-parent", ports.BoardNoticeBlocked)
	native := route(member, ports.ChannelCodex, session, "native-question", ports.BoardNoticeQuestion)
	fr := route(root, ports.ChannelFeishu, fixtureChat, "feishu-root", ports.BoardNoticeBlocked)
	fq := route(member, ports.ChannelFeishu, fixtureChat, "feishu-question", ports.BoardNoticeQuestion)
	sends := 0
	pollFeishu := func() {
		t.Helper()
		for _, sub := range []ports.NotificationRoute{fq, fr} {
			rows, err := s.Pending(ctx, c, sub.ID)
			must(t, err)
			for _, n := range rows {
				intent, err := s.Begin(ctx, c, sub.Channel, sub.ID, n.ID)
				must(t, err)
				_, err = s.VerifyFeishuAttempt(ctx, c, sub.ID, intent.ID, intent.Attempt)
				must(t, err)
				sends++
				_, err = s.Confirm(ctx, c, sub.Channel, sub.ID, intent.ID, intent.Attempt, "om_testchat")
				must(t, err)
			}
		}
	}
	// Observer can poll after run settlement but before the scheduler consumes it.
	group, err := s.Board.Group(ctx, c, root)
	must(t, err)
	var review ports.ExecutionCard
	for _, card := range group.Members {
		if card.TaskID == member {
			review = card
		}
	}
	if review.DisplayPhase != ports.PhaseNeedsInput || review.RawStatus != "running" || len(review.Questions) != 1 || !review.Questions[0].ReviewBudget {
		t.Fatalf("missing checkpoint window: %+v", review)
	}
	queue := &unifiedNoticeQueue{targets: map[string]bool{memberTarget: true, parentTarget: true, session: true, other: true}}
	must(t, observer.DeliverBoardCodex(ctx, s, c, login, queue))
	pollFeishu()
	if len(queue.sent) != 0 || sends != 0 {
		t.Fatalf("sent before blocker checkpoint: codex=%v feishu=%d", queue.sent, sends)
	}
	must(t, env.engine.TickLocal(f.ctx, root))
	p, err = env.authority.Parent(f.ctx, root)
	must(t, err)
	group, err = s.Board.Group(ctx, c, root)
	must(t, err)
	if p.Status != "blocked" || group.Root.RawReason != "REVIEW_CHANGES_REQUESTED" || len(launches) != 1 {
		t.Fatalf("unexpected checkpoint: %s %+v", p.Status, group.Root)
	}
	waiting := 0
	review = ports.ExecutionCard{}
	for _, card := range group.Members {
		if card.TaskID == prep.Task.ID {
			review = card
		} else if card.DisplayPhase == ports.PhaseWaitingDependency {
			waiting++
		}
	}
	if review.ChecksPassedAt == nil || review.Review != "awaiting_review_budget" || waiting != 3 || review.DisplayPhase != ports.PhaseBlocked || len(review.Questions) != 1 || review.ActiveWorker != nil && *review.ActiveWorker {
		t.Fatalf("waiting=%d card=%+v", waiting, review)
	}
	for range 3 {
		must(t, observer.DeliverBoardCodex(ctx, s, c, login, queue))
	}
	assertTargets := func(want ...string) {
		t.Helper()
		slices.Sort(want)
		got := slices.Sorted(slices.Values(queue.sent))
		if !slices.Equal(got, want) {
			t.Fatalf("expected one send per destination %v, got %v", want, got)
		}
	}
	assertTargets(memberTarget, parentTarget)
	pending := func(sub ports.NotificationRoute, want int) []ports.BoardNotice {
		t.Helper()
		rows, err := s.Pending(ctx, c, sub.ID)
		must(t, err)
		if len(rows) != want {
			t.Fatalf("wanted %d for %s, got %+v", want, sub.Task, rows)
		}
		return rows
	}
	r := route(root, ports.ChannelCodex, other, "workflow-summary", ports.BoardNoticeBlocked)
	child := route(member, ports.ChannelCodex, other, "workflow-member", ports.BoardNoticeQuestion, ports.BoardNoticeBlocked)
	denied := s
	denied.CanDecide = func(context.Context, ports.Caller, ports.NotificationRoute, ports.TaskID, ports.Operation) bool {
		return false
	}
	limited, err := denied.Pending(ctx, c, child.ID)
	must(t, err)
	if len(limited) != 1 || limited[0].Kind != ports.BoardNoticeBlocked || limited[0].OccurrenceID != "" || strings.Contains(limited[0].Path, "occurrence_id") {
		t.Fatalf("decision leaked to read-only caller: %+v", limited)
	}
	events := pending(child, 2)
	summary := pending(r, 1)[0]
	if _, err := denied.Receipt(ctx, c, child.ID, events[0].ID); !ports.Is(err, ports.ErrNotFound) {
		t.Fatalf("question receipt visible without answer permission: %v", err)
	}
	if events[0].Kind != ports.BoardNoticeQuestion || events[0].OccurrenceID != review.Questions[0].OccurrenceID || events[0].Incident == "" || events[0].Incident != events[1].Incident || events[0].Incident != summary.Incident {
		t.Fatalf("wrong incident: %+v %+v", events, summary)
	}
	_, err = denied.Begin(ctx, c, child.Channel, child.ID, events[0].ID)
	requireCode(t, err, ports.ErrNotFound)
	for range 3 {
		must(t, observer.DeliverBoardCodex(ctx, s, c, login, queue))
	}
	assertTargets(memberTarget, parentTarget, other)
	pending(child, 0)
	pending(r, 0)
	const exclusive = "44444444-4444-4444-8444-444444444444"
	principal.NotificationTargets[ports.ChannelCodex] = append(principal.NotificationTargets[ports.ChannelCodex], exclusive)
	f.cfg.Principals[c.Principal] = principal
	ctx = login(f.ctx)
	budgetOnly := route(member, ports.ChannelCodex, exclusive, "standalone-question", ports.BoardNoticeQuestion)
	open := pending(budgetOnly, 1)[0]
	if open.OccurrenceID != review.Questions[0].OccurrenceID || !strings.Contains(open.Path, open.OccurrenceID) {
		t.Fatal("question-only subscription lost action")
	}
	queue.targets[exclusive] = true
	must(t, observer.DeliverBoardCodex(ctx, s, c, login, queue))
	assertTargets(memberTarget, parentTarget, other, exclusive)
	row := pending(fq, 1)[0]
	if row.OccurrenceID == "" || !strings.Contains(row.Path, row.OccurrenceID) {
		t.Fatalf("lost decision path: %+v", row)
	}
	if pending(fr, 1)[0].Incident != row.Incident {
		t.Fatal("Feishu incidents diverged")
	}
	for range 2 {
		pollFeishu()
	}
	if sends != 1 {
		t.Fatalf("Feishu attempts %d", sends)
	}
	outbox := sqlite.LocalOutbox{Local: f.store, Parents: f.queries.Parent.Service.Authority.(*sqlite.Parents)}
	must(t, outbox.SampleParentException(ctx, member))
	list, err := outbox.Pending(ctx)
	must(t, err)
	nativeSends := 0
	for _, n := range list {
		if n.Kind != ports.NoticeParentBlocked {
			continue
		}
		claim, err := outbox.Claim(ctx, n)
		must(t, err)
		if claim == nil {
			t.Fatal("missing native claim")
		}
		intent, err := outbox.Begin(ctx, *claim, nil)
		must(t, err)
		if intent == nil {
			t.Fatal("missing native send intent")
		}
		nativeSends++
		receipt, err := queue.Send(ctx, *intent)
		must(t, err)
		ok, err := outbox.Finish(ctx, *intent, *receipt)
		must(t, err)
		if !ok {
			t.Fatal("member origin not settled")
		}
	}
	if nativeSends != 1 {
		t.Fatalf("expected one native queue call, got %d", nativeSends)
	}
	stats := cliReply(t, f.ctx, cli.Options{Host: &host.Services{Local: f.store, Queries: f.queries}}, "system", "notification-stats")
	requireReply(t, stats, "")
	rollup := decode[sqlite.NotificationStats](t, stats.Data)
	if rollup.Categories[ports.NoticeDecisionCategory][ports.NoticeSent] != 1 || rollup.Categories[ports.NoticeExceptionCategory][ports.NoticeSent] != 0 {
		t.Fatalf("native review budget counted in the wrong category: %s", stats.Data)
	}
	pending(native, 0)
	must(t, observer.DeliverBoardCodex(ctx, s, c, login, queue))
	assertTargets(memberTarget, parentTarget, other, exclusive, session)
}

type missingVerifiedProduct struct{ ports.ChildBackend }

func (b missingVerifiedProduct) QueryChild(ctx context.Context, ex ports.ChildExecution) (ports.ChildReport, error) {
	r, err := b.ChildBackend.QueryChild(ctx, ex)
	r.Product = nil
	return r, err
}

func testUnifiedRejectedProduct(t *testing.T) {
	t.Setenv("ATO_INTEGRATION_GIT", "1")
	g := newGitWorkflowFixture(t, []workflowNode{{name: "review"}}, false)
	g.tick(t)
	g.finish(t, "review")
	launch := g.launch(t, "review")
	task, err := g.store.Task(g.ctx, launch.Task.ID)
	must(t, err)
	if task.Summary.State != "completed" {
		t.Fatalf("member did not finish: %+v", task.Summary)
	}
	g.engine.Backend = missingVerifiedProduct{g.engine.Backend}
	p := g.tick(t)
	if p.Status != "blocked" || p.Children[0].State != "blocked" || p.Children[0].RunID == nil {
		t.Fatalf("missing parent-only rejection: %s", p.Document)
	}
	outbox := sqlite.LocalOutbox{Local: g.store, Parents: g.authority}
	must(t, outbox.SampleParentException(g.ctx, launch.Task.ID))
	rows, err := outbox.Pending(g.ctx)
	must(t, err)
	for _, n := range rows {
		if n.Kind == ports.NoticeParentBlocked {
			t.Fatalf("ineligible native row: %s", n.Kind)
		}
	}
	g.queries.Auth = host.LocalTrust{Parents: g.authority, Rows: g.store, Repos: g.queries.Repos}
	s, c, login := unifiedNoticeBoard(t, g.localFixture, g.authority, session)
	s.ParentOrigin = outbox.ParentBlockerDelivery
	ctx := login(g.ctx)
	sub, err := s.Subscribe(ctx, c, "product-block", ports.NotificationRoute{Task: g.parentID, Channel: ports.ChannelCodex, Target: session, Events: []ports.BoardNoticeKind{ports.BoardNoticeBlocked}})
	must(t, err)
	items, err := s.Pending(ctx, c, sub.ID)
	must(t, err)
	if len(items) != 1 {
		t.Fatalf("product rejection starved fallback: %+v", items)
	}
	q := &unifiedNoticeQueue{targets: map[string]bool{session: true}}
	for range 2 {
		must(t, observer.DeliverBoardCodex(ctx, s, c, login, q))
	}
	if len(q.sent) != 1 {
		t.Fatalf("product failure sends=%d", len(q.sent))
	}
}
