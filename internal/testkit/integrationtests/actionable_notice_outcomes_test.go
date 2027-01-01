package integrationtests

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/observer"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/execution"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/notice"
	"github.com/Aias00/agent-task-orchestrator/internal/core/verification"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func TestActionableNoticeOutcomesSettlementAndReplay(t *testing.T) {
	r := newPanelReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "codex"}}, nil, true, false, manualNoticeContract)
	fixtureSQL(t, r.localFixture, "UPDATE tasks SET origin_kind='codex',origin_session_id=? WHERE id=?", session, taskOne)
	row := r.run(t, "completed", "")
	if row.HostGit == nil || row.HostGit.RefHead == nil {
		t.Fatal("missing publication receipt")
	}
	ctx := r.ctx
	history := func() []ports.Notification {
		t.Helper()
		rows, err := r.store.NoticeHistory(ctx, taskOne)
		must(t, err)
		return rows
	}
	pend := history()
	if len(pend) != 1 {
		t.Fatalf("expected a single decision, got %+v", pend)
	}
	requireActionableBody(t, pend[0].Body, "宿主检查通过", "审阅通过", "1 项待人工验收", "决定是否接受", "已集成到本地目标分支", string(row.Product.ID), string(*row.HostGit.RefHead))
	claim, err := r.store.Claim(ctx, pend[0])
	must(t, err)
	if claim == nil {
		t.Fatal("manual notice could not be claimed")
	}

	// An acceptance must invalidate the already claimed prompt and preserve a
	// visible result pointing to the exact same product.
	r.app.Products, r.app.Locks = r.engine.Products, r.engine.Locks
	key := ports.RequestKey("fixture-accept")
	for range 2 {
		_, err := r.app.Accept(ctx, auth.LocalCaller(), ports.AcceptRequest{Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: taskOne}, Key: &key}})
		must(t, err)
	}
	stale, err := r.store.Begin(ctx, *claim, nil)
	must(t, err)
	if stale != nil {
		t.Fatal("answered manual prompt reached send intent")
	}
	rows := history()
	if len(rows) != 2 {
		t.Fatalf("decision replay duplicated the outcome: %+v", rows)
	}
	requireActionableBody(t, rows[1].Body, "人工验收已确认", "暂无需你决定", string(row.Product.ID))
	if strings.Contains(rows[1].Body, "推送") || strings.Contains(rows[1].Body, "部署") {
		t.Fatalf("undeclared delivery steps appeared: %q", rows[1].Body)
	}
	beginAndFinish(t, r.localFixture, rows[1])

	// The subscribed route uses the same evidence but has its own intent and
	// confirmation. Only a material remote result establishes a new outcome.
	const alternate = "11111111-2222-4333-8444-555555555555"
	board, caller, login := unifiedNoticeBoard(t, r.localFixture, nil, session, alternate)
	board.ReadCompletionOutcome = r.store.ReadCompletionOutcome
	board.OriginCompletionCovered = r.store.OriginCompletionCovered
	call := login(ctx)
	duplicate, err := board.Subscribe(call, caller, "fixture-origin", ports.NotificationRoute{Task: taskOne, Channel: ports.ChannelCodex,
		Target: session, Events: []ports.BoardNoticeKind{ports.BoardNoticeCompleted}})
	must(t, err)
	route, err := board.Subscribe(call, caller, "fixture-result", ports.NotificationRoute{Task: taskOne, Channel: ports.ChannelCodex,
		Target: alternate, Events: []ports.BoardNoticeKind{ports.BoardNoticeCompleted}})
	must(t, err)
	pending, err := board.Pending(call, caller, duplicate.ID)
	must(t, err)
	if len(pending) != 0 {
		t.Fatalf("a second send was offered to the native destination: %+v", pending)
	}
	sender := &actionableSender{unifiedNoticeQueue: &unifiedNoticeQueue{targets: map[string]bool{session: true, alternate: true}}}
	must(t, observer.DeliverBoardCodex(call, board, caller, login, sender))
	if len(sender.bodies) != 1 || !strings.Contains(sender.bodies[0], "人工验收已确认") {
		t.Fatalf("route missed the current acceptance: %v", sender.bodies)
	}
	remote := ports.RemoteDeliveryTarget{Ref: "refs/heads/fixture", Origin: contract.SHA256([]byte("offline fixture"))}
	intent, err := r.store.OpenRemoteDelivery(ctx, taskOne, remote, "")
	must(t, err)
	for i, state := range []string{"verified", "verified", "remote_unavailable"} {
		request := contract.SHA256([]byte{byte(i)})
		_, err := r.store.OpenRemoteDelivery(ctx, taskOne, remote, request)
		must(t, err)
		_, err = r.store.FinishRemoteDelivery(ctx, intent.RemoteDeliveryScope, request,
			ports.RemoteDeliveryObservation{State: state, Head: intent.Source, At: time.Now()})
		must(t, err)
		must(t, observer.DeliverBoardCodex(call, board, caller, login, sender))
	}
	rows = history()
	if len(rows) != 3 || len(sender.bodies) != 2 {
		t.Fatalf("one remote transition expected in each ledger: %d origin, %d route", len(rows), len(sender.bodies))
	}
	receipts, err := board.Receipts(call, caller, route.ID, ports.BoardNoticeSent, "")
	must(t, err)
	if len(receipts.Deliveries) != 2 || receipts.Deliveries[0].OutcomeChanged == receipts.Deliveries[1].OutcomeChanged {
		t.Fatalf("route receipts did not distinguish the later delivery result: %+v", receipts)
	}
	requireActionableBody(t, rows[2].Body, "1/1 个登记的远端目标包含该提交")
	requireActionableBody(t, sender.bodies[1], "1/1 个登记的远端目标包含该提交")
	beginAndFinish(t, r.localFixture, rows[2])

	stats := cliReply(t, ctx, cli.Options{Host: &host.Services{Local: r.store, Queries: r.queries}}, "system", "notification-stats")
	requireReply(t, stats, "")
	view := decode[sqlite.NotificationStats](t, stats.Data)
	if view.Categories[ports.NoticeDecisionCategory][ports.NoticeCancelled] != 1 ||
		view.Categories[ports.NoticeDeliveryCategory][ports.NoticeSent] != 2 || view.Read != nil || view.ControllerTakeover != nil || view.DuplicateSuppressions != nil ||
		strings.Contains(string(stats.Data), session) || strings.Contains(string(stats.Data), string(taskOne)) {
		t.Fatalf("unexpected read-only rollup: %s", stats.Data)
	}
}

func TestActionableNoticeOutcomesSupersededAndUnverified(t *testing.T) {
	r := newReviewRegression(t, nil, nil, manualNoticeContract)
	fixtureSQL(t, r.localFixture, "UPDATE tasks SET origin_kind='codex',origin_session_id=? WHERE id=?", session, taskOne)
	r.run(t, "completed", "")
	past, err := r.store.NoticeHistory(r.ctx, taskOne)
	must(t, err)
	if len(past) != 1 {
		t.Fatalf("missing first decision: %+v", past)
	}
	claim, err := r.store.Claim(r.ctx, past[0])
	must(t, err)
	if claim == nil {
		t.Fatal("first result could not be claimed")
	}
	oldRun := r.prep.RunID
	r.prepareRecheck(t)
	row := r.run(t, "completed", "")
	intent, err := r.store.Begin(r.ctx, *claim, nil)
	must(t, err)
	if intent != nil {
		t.Fatal("superseded run reached send intent")
	}
	// Remove the current batch witness from the synthetic ledger only. A passed
	// batch for the same product in the old run cannot replace it.
	fixtureSQL(t, r.localFixture, "DELETE FROM events WHERE task_id=? AND run_id=? AND kind='checks_finished'", taskOne, r.prep.RunID)
	o, err := r.store.ReadCompletionOutcome(r.ctx, ports.ExecutionBinding{TaskID: taskOne, RunID: &r.prep.RunID})
	must(t, err)
	if o.Checks != ports.NoticeStepUnverified || o.Manual != ports.NoticeStepPending || o.Product != row.Product.ID {
		t.Fatalf("unverified current product inherited old results: %+v", o)
	}
	o, err = r.store.ReadCompletionOutcome(r.ctx, ports.ExecutionBinding{TaskID: taskOne, RunID: &oldRun})
	must(t, err)
	if o.Stage != "" {
		t.Fatalf("old binding exposed a current outcome: %+v", o)
	}
	current, err := r.store.NoticeHistory(r.ctx, taskOne)
	must(t, err)
	if len(current) != 2 {
		t.Fatalf("expected both result occurrences, got %+v", current)
	}
	fresh, err := r.store.Claim(r.ctx, current[1])
	must(t, err)
	if fresh == nil {
		t.Fatal("fresh result could not be claimed")
	}
	attempt, err := r.store.Begin(r.ctx, *fresh, nil)
	must(t, err)
	if attempt == nil || strings.Contains(attempt.Notice.Body, "宿主检查通过") {
		t.Fatalf("send used an obsolete check summary: %+v", attempt)
	}
	requireActionableBody(t, attempt.Notice.Body, "宿主检查结果未知")
}

func TestActionableNoticeOutcomesStatsBoundary(t *testing.T) {
	f := newLocal(t)
	f.seed(t, taskOne, "", f.repo)
	until := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	since := until.Add(-time.Hour)
	for _, tc := range []struct {
		key     string
		kind    ports.NoticeKind
		state   ports.NoticeState
		receipt *string
		reason  *ports.ErrorCode
		at      time.Time
	}{
		{"decision", ports.NoticeQuestion, ports.NoticeSent, new(observerFixtureReceipt), nil, since},
		{"progress", ports.NoticeProgress, ports.NoticeSent, new(observerFixtureReceipt), nil, since},
		{"duplicate", ports.NoticeFailure, ports.NoticeCancelled, nil, new(ports.NoticeFailureCoalesced), since},
		{"mute", ports.NoticeFailure, ports.NoticeMuted, nil, new(ports.TaskFailureMuted), since},
		{"missing", ports.NoticeCompletion, ports.NoticeSent, nil, nil, since},
		{"outside", ports.NoticeQuestion, ports.NoticeSent, new(observerFixtureReceipt), nil, until},
	} {
		must(t, f.store.Enqueue(f.ctx, ports.Notification{TaskID: taskOne, DedupeKey: tc.key, Kind: tc.kind, Body: "fixture"}))
		fixtureSQL(t, f, `UPDATE notifications SET state=?,receipt_id=?,error=?,updated_at=? WHERE dedupe_key=?`,
			tc.state, tc.receipt, tc.reason, float64(tc.at.Unix()), tc.key)
	}
	services := &host.Services{Local: f.store, Queries: f.queries}
	res := cliReply(t, f.ctx, cli.Options{Host: services}, "system", "notification-stats", "--since", since.Format(time.RFC3339), "--until", until.Format(time.RFC3339))
	requireReply(t, res, "")
	view := decode[sqlite.NotificationStats](t, res.Data)
	if view.DuplicateSuppressions == nil || *view.DuplicateSuppressions != 1 || len(view.Suggestions) != 2 ||
		view.Categories[ports.NoticeDecisionCategory][ports.NoticeSent] != 1 || view.Categories[ports.NoticeProgressCategory][ports.NoticeSent] != 1 ||
		view.Categories[ports.NoticeExceptionCategory][ports.NoticeMuted] != 1 || view.Categories[ports.NoticeUnclassifiedCategory][ports.NoticeUnknown] != 1 {
		t.Fatalf("unexpected disposition window: %s", res.Data)
	}
	_, err := services.NotificationStats(f.ctx, ports.Caller{Origin: ports.OriginREST}, since, until, time.Now())
	requireCode(t, err, ports.ErrForbidden)
}

func beginAndFinish(t *testing.T, f *localFixture, row ports.Notification) {
	t.Helper()
	claim, err := f.store.Claim(f.ctx, row)
	must(t, err)
	if claim == nil {
		t.Fatal("result could not be claimed")
	}
	intent, err := f.store.Begin(f.ctx, *claim, nil)
	must(t, err)
	if intent == nil {
		t.Fatal("current result could not reach send intent")
	}
	ok, err := f.store.Finish(f.ctx, *intent, ports.QueueReceipt{AttemptID: intent.AttemptID, Binding: intent.Binding,
		Target: session, MessageID: observerFixtureReceipt})
	must(t, err)
	if !ok {
		t.Fatal("send intent did not accept a matching receipt")
	}
}

func outcomeNotices(t *testing.T, f *localFixture, id ports.TaskID, kind ports.NoticeKind) []ports.Notification {
	t.Helper()
	rows, err := f.store.NoticeHistory(f.ctx, id)
	must(t, err)
	return slices.DeleteFunc(rows, func(n ports.Notification) bool { return n.Kind != kind })
}

func TestActionableNoticeOutcomesParentFinal(t *testing.T) {
	g := newGitWorkflowFixture(t, []workflowNode{{name: "verify"}}, false)
	g.queries.Auth = host.LocalTrust{Parents: g.authority, Rows: g.store, Repos: g.queries.Repos}
	const alternate = "11111111-2222-4333-8444-555555555555"
	board, caller, login := unifiedNoticeBoard(t, g.localFixture, g.authority, session, alternate)
	box := sqlite.LocalOutbox{Local: g.store, Parents: g.authority}
	board.ReadParentOutcome, board.ParentResultCovered = box.ReadParentCompletionOutcome, box.ParentResultCovered
	ctx := login(g.ctx)
	route, err := board.Subscribe(ctx, caller, "parent-outcome", ports.NotificationRoute{Task: g.parentID,
		Channel: ports.ChannelCodex, Target: session, Events: []ports.BoardNoticeKind{ports.BoardNoticeCompleted}})
	must(t, err)
	other, err := board.Subscribe(ctx, caller, "parent-outcome-other", ports.NotificationRoute{Task: g.parentID,
		Channel: ports.ChannelCodex, Target: alternate, Events: []ports.BoardNoticeKind{ports.BoardNoticeCompleted}})
	must(t, err)
	g.tick(t)
	g.finish(t, "verify")
	p := g.tick(t)
	pending, err := board.Pending(ctx, caller, route.ID)
	must(t, err)
	if p.Status == "completed" || len(pending) != 0 {
		t.Fatalf("a member settlement announced parent completion: %s, %+v", p.Status, pending)
	}
	g.finish(t, parent.Final)
	p = g.tick(t)
	pending, err = board.Pending(ctx, caller, route.ID)
	must(t, err)
	if len(pending) != 0 {
		t.Fatalf("native parent result also became sendable on the same route: %+v", pending)
	}
	pending, err = board.Pending(ctx, caller, other.ID)
	must(t, err)
	if p.Status != "completed" || len(pending) != 1 || pending[0].Outcome == nil || pending[0].Outcome.Stage != ports.NoticeParentPassed ||
		pending[0].Settlement == nil || !ports.Equal(pending[0].Settlement.Generation, &p.Final.Generation) {
		t.Fatalf("missing bound parent outcome: %s, %+v", p.Status, pending)
	}
	requireActionableBody(t, pending[0].Summary, "父任务已通过最终验收", "宿主检查通过", string(p.Final.Artifact.ProductID))
	history := outcomeNotices(t, g.localFixture, p.Final.Task.ID, ports.NoticeParent)
	if len(history) != 1 {
		t.Fatalf("expected one native final result, got %+v", history)
	}
	claim, err := box.Claim(ctx, history[0])
	must(t, err)
	if claim == nil {
		t.Fatal("could not claim the native parent result")
	}
	attempt, err := box.Begin(ctx, *claim, &ports.ParentNoticeWitness{ParentID: p.Task.ID, FinalID: p.Final.Task.ID, Epoch: p.Epoch,
		Commit: p.Final.Artifact.Commit, Target: session})
	must(t, err)
	if attempt == nil {
		t.Fatal("native parent result failed the current checkpoint fence")
	}
	requireActionableBody(t, attempt.Notice.Body, pending[0].Summary)
	sender := &unifiedNoticeQueue{targets: map[string]bool{session: true, alternate: true}}
	receipt, err := sender.Send(ctx, *attempt)
	must(t, err)
	ok, err := box.Finish(ctx, *attempt, *receipt)
	must(t, err)
	if !ok {
		t.Fatal("native receipt was not retained")
	}
	must(t, observer.DeliverBoardCodex(ctx, board, caller, login, sender))
	if !slices.Equal(sender.sent, []string{session, alternate}) {
		t.Fatalf("same destination received duplicate final results: %v", sender.sent)
	}
}

func assertManualDecisionReads(t *testing.T, r *reviewRegression, want ports.NoticeStep) {
	t.Helper()
	ctx, caller := r.ctx, auth.LocalCaller()
	pending := want == ports.NoticeStepPending
	list, err := r.queries.List(ctx, caller, ports.ListRequest{HistoryView: ports.HistoryPendingAcceptance})
	must(t, err)
	if len(list.Tasks) > 1 || (len(list.Tasks) == 1) != pending ||
		pending && (list.Tasks[0].Task.ID != taskOne || !list.Tasks[0].PendingAcceptance) {
		t.Fatalf("pending acceptance history for %s: %+v", want, list.Tasks)
	}
	brief, err := r.queries.TaskBrief(ctx, caller, ports.TaskBriefRequest{})
	must(t, err)
	if len(brief.Tasks) != 1 || brief.Tasks[0].Task != taskOne || brief.Tasks[0].Run != r.prep.RunID ||
		(brief.Tasks[0].Action == "acceptance") != pending {
		t.Fatalf("brief action for %s: %+v", want, brief.Tasks)
	}
	view, err := r.queries.Status(ctx, caller, ports.StatusRequest{Target: ports.TaskTarget{TaskID: taskOne}})
	must(t, err)
	current := false
	for _, f := range view.FollowThrough {
		if f.Current {
			current = true
			if !pending || f.State != ports.FollowWaiting || f.Responsible != ports.ResponsibleHuman ||
				f.Reason != "MANUAL_REQUIRED" || !ports.Equal(f.RunID, &r.prep.RunID) {
				t.Fatalf("wrong decision owner for %s: %+v", want, f)
			}
		}
	}
	if current != pending {
		t.Fatalf("missing current follow-through for %s: %+v", want, view.FollowThrough)
	}
	doc := presentation.New().Status(view)
	raw, err := json.Marshal(doc["completion_outcome"])
	must(t, err)
	outcome := decode[ports.NoticeOutcome](t, raw)
	explanation := doc["explanation"].(map[string]any)
	if outcome.Manual != want || (explanation["next_action"] == "accept") != pending {
		t.Fatalf("status disagreement for %s: %+v %+v", want, outcome, explanation)
	}
	if want == ports.NoticeStepUnverified && (explanation["manual_acceptance"] != "unknown" ||
		explanation["responsible"] == "human" || explanation["next_action"] != "inspect_evidence" || doc["acceptance"] != nil) {
		t.Fatalf("damaged decision needs evidence verification: %+v", explanation)
	}
	reader := sqlite.ExecutionBoard{Tasks: r.store, Auth: r.queries.Auth}
	snapshot, err := reader.ReadExecutionBoard(ctx, caller, ports.ExecutionBoardQuery{RootTaskID: pointer(taskOne)})
	must(t, err)
	page := execution.ProjectExecutionBoard(snapshot)
	if len(page.Groups) != 1 {
		t.Fatalf("standalone board lost task: %+v", page.Groups)
	}
	card := page.Groups[0].Root
	if !ports.Equal(card.RunID, &r.prep.RunID) || (card.DisplayPhase == ports.PhaseAwaitingAcceptance) != pending ||
		(card.Responsible == ports.ResponsibleHuman) != pending || slices.Contains(card.AllowedActions, "accept") {
		t.Fatalf("board offered the wrong decision for %s: %+v", want, card)
	}
	switch want {
	case ports.NoticeStepUnverified:
		if card.DisplayPhase == ports.PhasePassed || card.NoticeOutcome.Manual != want || card.NextStep == "" {
			t.Fatalf("board did not flag the unverified decision: %+v", card)
		}
		requireUnverifiedDecision(t, notice.Outcome(card.NoticeOutcome))
	case ports.NoticeStepPassed:
		if card.DisplayPhase != ports.PhasePassed || explanation["manual_acceptance"] != "accepted" {
			t.Fatalf("complete decision lost its evidence: %+v %+v", card, explanation)
		}
	case ports.NoticeStepPending:
		if card.NoticeOutcome.Manual != want {
			t.Fatalf("missing the current product decision: %+v", card.NoticeOutcome)
		}
	}
}

func TestActionableNoticeOutcomesNodeAndDeliveryDecision(t *testing.T) {
	requireGitIntegration(t)
	r := newPanelReviewRegression(t, nil, nil, true, false, manualNoticeContract, func(c map[string]any) {
		criteria := c["acceptance"].([]map[string]any)
		c["acceptance"] = append(criteria, map[string]any{"id": "other", "kind": "manual", "description": "Review the second fixture"})
	})
	row := r.run(t, "completed", "")
	r.app.Products, r.app.Locks = r.engine.Products, r.engine.Locks
	r.app.RemoteDeliveryJournal = r.store
	_, err := r.store.OpenRemoteDelivery(r.ctx, taskOne, ports.RemoteDeliveryTarget{
		Ref: "refs/heads/fixture", Origin: contract.SHA256([]byte("offline receipt"))}, "")
	must(t, err)
	caller, target := auth.LocalCaller(), ports.TaskTarget{TaskID: taskOne}
	check := func(state string, decision bool) {
		t.Helper()
		brief, err := r.queries.TaskBrief(r.ctx, caller, ports.TaskBriefRequest{})
		must(t, err)
		section := ports.EvidenceDelivery
		evidence, err := r.queries.Evidence(r.ctx, caller, ports.EvidenceRequest{Target: target, Section: &section})
		must(t, err)
		delivery := decode[ports.StandaloneDelivery](t, evidence.Document)
		if len(brief.Tasks) != 1 || len(brief.Tasks[0].DeliveryReminders) != 1 || len(delivery.DeliveryReminders) != 1 ||
			brief.Tasks[0].DeliveryReminders[0].ManualAcceptance != state || delivery.DeliveryReminders[0].ManualAcceptance != state {
			t.Fatalf("delivery evidence disagreed with %s: %+v %+v", state, brief.Tasks, delivery.DeliveryReminders)
		}
		// Inspect the synthetic node directly. Only the bounded eligibility
		// flag may reach the controller's checkpoint.
		fixtureSQL(t, r.localFixture, "UPDATE tasks SET origin_kind='cluster' WHERE id=?", taskOne)
		defer fixtureSQL(t, r.localFixture, "UPDATE tasks SET origin_kind=? WHERE id=?", row.Origin.Kind, taskOne)
		node := cluster.LocalNodeRuntime{Store: r.store, Host: &host.RuntimeHost{Queries: r.queries},
			Git: &gitops.Repository{WorktreesDir: filepath.Dir(row.Worktree.Path)}}
		view, err := node.InspectStandalone(r.ctx, ports.ClusterTask{Task: row.Summary.Task, Spec: row.Spec,
			Placement: ports.Placement{LocalTaskID: taskOne, Repo: r.repo.Alias}})
		must(t, err)
		checkpoint := decode[map[string]any](t, view.Document)
		details, ok := checkpoint["action_item_details"].(map[string]any)
		if !ok || details["manual_pending"] != decision {
			t.Fatalf("node manual_pending for %s: %+v", state, details)
		}
	}
	check("pending", true)
	saved, err := r.app.Accept(r.ctx, caller, ports.AcceptRequest{Mutation: ports.Mutation{Target: target}})
	must(t, err)
	check("accepted", false)
	for _, path := range []string{"$.receipt_id", "$.criteria[1]"} {
		fixtureSQL(t, r.localFixture, "UPDATE tasks SET acceptance_json=json_remove(?,?) WHERE id=?", string(saved.Detail), path, taskOne)
		check("unknown", false)
	}
}

func TestActionableNoticeOutcomesRejectsInapplicableEvidence(t *testing.T) {
	r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "codex"}}, nil, manualNoticeContract, func(c map[string]any) {
		criteria := c["acceptance"].([]map[string]any)
		c["acceptance"] = append(criteria, map[string]any{"id": "other", "kind": "manual", "description": "Review the second fixture"})
	})
	r.onReview = func(ports.ReviewRequest) ports.ReviewResult { return regressionVerdict("approve") }
	fixtureSQL(t, r.localFixture, "UPDATE tasks SET origin_kind='codex',origin_session_id=? WHERE id=?", session, taskOne)
	row := r.run(t, "completed", "")
	b := ports.ExecutionBinding{TaskID: taskOne, RunID: &r.prep.RunID}
	read := func() ports.NoticeOutcome {
		t.Helper()
		o, err := r.store.ReadCompletionOutcome(r.ctx, b)
		must(t, err)
		return o
	}
	if o := read(); o.Checks != ports.NoticeStepPassed || o.Review != ports.NoticeStepPassed || o.ManualCount != 2 {
		t.Fatalf("fixture did not establish the expected proof: %+v", o)
	}
	prompts, err := r.store.NoticeHistory(r.ctx, taskOne)
	must(t, err)
	if len(prompts) != 1 {
		t.Fatalf("expected original prompt, got %d notices", len(prompts))
	}
	claim, err := r.store.Claim(r.ctx, prompts[0])
	must(t, err)
	if claim == nil {
		t.Fatal("missing original decision projection")
	}
	r.app.Products, r.app.Locks = r.engine.Products, r.engine.Locks
	accepted, err := r.app.Accept(r.ctx, auth.LocalCaller(), ports.AcceptRequest{Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: taskOne}}})
	must(t, err)
	if o := read(); o.Manual != ports.NoticeStepPassed {
		t.Fatalf("complete human proof was rejected: %+v", o)
	}
	assertManualDecisionReads(t, r, ports.NoticeStepPassed)
	for i, expression := range []string{"json_remove(acceptance_json,'$.receipt_id')", "json_remove(acceptance_json,'$.criteria[1]')"} {
		fixtureSQL(t, r.localFixture, "UPDATE tasks SET acceptance_json="+expression+" WHERE id=?", taskOne)
		if o := read(); o.Manual != ports.NoticeStepUnverified {
			t.Fatalf("%s was treated as complete human proof: %+v", expression, o)
		}
		if claim != nil {
			attempt, err := r.store.Begin(r.ctx, *claim, nil)
			must(t, err)
			if attempt == nil {
				t.Fatal("origin did not reproject the incomplete receipt")
			}
			requireUnverifiedDecision(t, attempt.Notice.Body)
			claim = nil
		}
		t.Run(expression, func(t *testing.T) {
			assertManualDecisionReads(t, r, ports.NoticeStepUnverified)
			current, err := r.store.Task(r.ctx, taskOne)
			must(t, err)
			_, _, _, err = r.store.TaskRetirementState(r.ctx, current, ports.TaskRetirementConfirmation{})
			requireCode(t, err, ports.ErrCleanupBlocked)
			if contract.PublicError(err).Message != "manual_acceptance_pending" {
				t.Fatalf("lost the receipt retention fence: %v", err)
			}
			sweep, err := r.store.ExpireCompletions(r.ctx, r.repo, session, time.Now().Add(time.Hour), "", nil, false, 10)
			must(t, err)
			if len(sweep.Expired) != 0 || len(sweep.Preserved) == 0 {
				t.Fatalf("incomplete evidence lost completion retention: %+v", sweep)
			}
			// The same acceptance occurrence is deduplicated per destination,
			// even after the subscription is replaced. Exercise both damaged
			// receipts independently on each channel.
			alternate := []string{"22222222-2222-4333-8444-555555555555", "33333333-3333-4333-8444-555555555555"}[i]
			chat := []string{fixtureChat, "tenant_fixture/cli_fixture/oc_second"}[i]
			board, caller, login := unifiedNoticeBoard(t, r.localFixture, nil, alternate)
			board.ReadCompletionOutcome = r.store.ReadCompletionOutcome
			principal := r.cfg.Principals[caller.Principal]
			principal.NotificationTargets[ports.ChannelFeishu] = []string{chat}
			r.cfg.Principals[caller.Principal] = principal
			ctx := login(r.ctx)
			for _, destination := range []ports.NotificationRoute{
				{Task: taskOne, Channel: ports.ChannelCodex, Target: alternate},
				{Task: taskOne, Channel: ports.ChannelFeishu, Target: chat},
			} {
				destination.Events = []ports.BoardNoticeKind{ports.BoardNoticeAcceptance}
				key := ports.RequestKey("verify-" + string(destination.Channel) + "-" + string(contract.SHA256([]byte(expression)))[:8])
				route, err := board.Subscribe(ctx, caller, key, destination)
				must(t, err)
				t.Cleanup(func() { must(t, board.Revoke(ctx, caller, route.ID)) })
				if destination.Channel == ports.ChannelCodex {
					sender := &actionableSender{unifiedNoticeQueue: &unifiedNoticeQueue{targets: map[string]bool{alternate: true}}}
					must(t, observer.DeliverBoardCodex(ctx, board, caller, login, sender))
					if len(sender.bodies) != 1 {
						t.Fatalf("missing Codex verification summary: %v", sender.bodies)
					}
					requireUnverifiedDecision(t, sender.bodies[0])
				} else {
					rows, err := board.Pending(ctx, caller, route.ID)
					must(t, err)
					if len(rows) != 1 {
						t.Fatalf("missing Feishu verification summary: %+v", rows)
					}
					a, err := board.Begin(ctx, caller, route.Channel, route.ID, rows[0].ID)
					must(t, err)
					n, err := board.VerifyFeishuAttempt(ctx, caller, route.ID, a.ID, a.Attempt)
					must(t, err)
					requireUnverifiedDecision(t, notice.DeliverySummary(n))
				}
			}
			items, err := r.queries.ActionItems(ctx, auth.LocalCaller(), ports.ActionItemsRequest{})
			must(t, err)
			if len(items.Items) != 0 {
				t.Fatalf("incomplete receipt reopened a decision: %+v", items.Items)
			}
			view, err := r.queries.Status(ctx, auth.LocalCaller(), ports.StatusRequest{Target: ports.TaskTarget{TaskID: taskOne}})
			must(t, err)
			pending, err := r.queries.PendingAcceptance(ctx, auth.LocalCaller(), ports.TaskTarget{TaskID: taskOne}, view)
			must(t, err)
			if view.AcceptanceOccurrence != nil || pending != nil {
				t.Fatalf("damaged receipt advertised a new decision: %+v", pending)
			}
			_, err = r.app.Accept(ctx, auth.LocalCaller(), ports.AcceptRequest{Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: taskOne}}})
			requireCode(t, err, ports.ErrInvalidEvidence)
			if o := read(); o.Manual != ports.NoticeStepUnverified {
				t.Fatalf("request replaced the damaged approval: %+v", o)
			}
		})
		fixtureSQL(t, r.localFixture, "UPDATE tasks SET acceptance_json=? WHERE id=?", string(accepted.Detail), taskOne)
	}
	for _, change := range []struct {
		field string
		value any
	}{
		{"product_id", "product-" + strings.Repeat("0", 64)}, {"input_sha256", strings.Repeat("0", 64)}, {"dispatch_id", 0},
	} {
		db := openSQLite(t, r.path)
		var batch string
		must(t, db.QueryRowContext(r.ctx, "SELECT detail_json FROM events WHERE task_id=? AND run_id=? AND kind='checks_finished' ORDER BY id DESC LIMIT 1", taskOne, *b.RunID).Scan(&batch))
		must(t, db.Close())
		fixtureSQL(t, r.localFixture, "UPDATE events SET detail_json=json_set(detail_json,?,?) WHERE task_id=? AND run_id=? AND kind='checks_finished'", "$."+change.field, change.value, taskOne, *b.RunID)
		if o := read(); o.Checks != ports.NoticeStepUnverified || o.Product != row.Product.ID {
			t.Fatalf("unbound check batch %s was accepted: %+v", change.field, o)
		}
		fixtureSQL(t, r.localFixture, "UPDATE events SET detail_json=? WHERE task_id=? AND run_id=? AND kind='checks_finished'", batch, taskOne, *b.RunID)
	}
	fixtureSQL(t, r.localFixture, "DELETE FROM events WHERE task_id=? AND run_id=? AND kind='single_review_applicability'", taskOne, *b.RunID)
	if o := read(); o.Review != ports.NoticeStepUnverified || o.Checks != ports.NoticeStepPassed {
		t.Fatalf("review without its applicability witness was accepted: %+v", o)
	}
}

func requireUnverifiedDecision(t *testing.T, body string) {
	t.Helper()
	requireActionableBody(t, body, "人工验收对象待核实", "暂无需你决定")
	if strings.Contains(body, "决定是否接受") || strings.Contains(body, "人工验收已确认") {
		t.Fatalf("incomplete human evidence prompted a decision or confirmed acceptance: %q", body)
	}
}

func TestActionableNoticeOutcomesManualLandingStatus(t *testing.T) {
	r := newReviewRegression(t, nil, nil, manualNoticeContract)
	fixtureSQL(t, r.localFixture, "UPDATE tasks SET origin_kind='codex',origin_session_id=? WHERE id=?", session, taskOne)
	git := fixtureGit(t, r.localFixture)
	git(r.repo.Root, "branch", "-M", "main")
	remote := filepath.Join(r.root, "receiver.git")
	git(r.root, "clone", "--bare", "--", r.repo.Root, remote)
	git(r.repo.Root, "remote", "add", "origin", remote)
	row := r.run(t, "completed", "")
	r.app.Products, r.app.Worktrees, r.app.Locks = r.engine.Products, r.engine.Worktrees, r.engine.Locks
	status := func() ports.NoticeOutcome {
		t.Helper()
		reply := cliReply(t, r.ctx, cli.Options{Gateway: r.gw}, "status", string(taskOne))
		requireReply(t, reply, "")
		return decode[struct {
			Outcome ports.NoticeOutcome `json:"completion_outcome"`
		}](t, reply.Data).Outcome
	}
	if o := status(); o.Product != row.Product.ID || o.LandingEvent != 0 {
		t.Fatalf("unexpected initial CLI outcome: %+v", o)
	}
	history, err := r.store.NoticeHistory(r.ctx, taskOne)
	must(t, err)
	beginAndFinish(t, r.localFixture, history[0])
	first, err := r.app.Land(r.ctx, auth.LocalCaller(), ports.LandRequest{TaskID: taskOne})
	must(t, err)
	landed := decode[ports.LandingReceipt](t, first.Detail)
	local := status()
	if local.Landed != ports.NoticeStepPassed || local.LandingEvent == 0 || local.LandingHead != landed.Head || local.Push != "" || local.Manual != ports.NoticeStepPending {
		t.Fatalf("CLI lost the local landing receipt: %+v", local)
	}
	history, err = r.store.NoticeHistory(r.ctx, taskOne)
	must(t, err)
	if len(history) != 2 {
		t.Fatalf("pending decision lost its local landing update: %+v", history)
	}
	requireActionableBody(t, history[1].Body, "已集成到本地目标分支", "待人工验收")
	_, err = r.app.Accept(r.ctx, auth.LocalCaller(), ports.AcceptRequest{Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: taskOne}}})
	must(t, err)
	_, err = r.app.Cleanup(r.ctx, auth.LocalCaller(), ports.CleanupRequest{TaskID: taskOne, Confirm: true})
	must(t, err)
	_, err = r.app.Land(r.ctx, auth.LocalCaller(), ports.LandRequest{TaskID: taskOne, Push: true})
	must(t, err)
	pushed := status()
	if pushed.Push != ports.NoticePushSent || pushed.LandingHead != local.LandingHead || pushed.LandingTarget != local.LandingTarget || pushed.LandingEvent <= local.LandingEvent {
		t.Fatalf("CLI lost the pushed landing receipt: %+v", pushed)
	}
}

func TestActionableNoticeOutcomesLandingTargets(t *testing.T) {
	r := newPanelReviewRegression(t, nil, nil, true, false, func(c map[string]any) { c["push_on_completion"] = true })
	git := fixtureGit(t, r.localFixture)
	git(r.repo.Root, "branch", "-M", "fixture-fallback")
	remotePath := filepath.Join(r.root, "receiver.git")
	git(r.root, "clone", "--bare", "--", r.repo.Root, remotePath)
	git(r.repo.Root, "remote", "add", "origin", remotePath)
	row := r.run(t, "completed", "")
	run := row.Product.Run.RunID
	read := func() ports.NoticeOutcome {
		t.Helper()
		o, err := r.store.ReadCompletionOutcome(r.ctx, ports.ExecutionBinding{TaskID: taskOne, RunID: &run})
		must(t, err)
		return o
	}
	if prior := read(); prior.Push != ports.NoticePushSent || prior.LandingTarget != "refs/heads/fixture-fallback" {
		t.Fatalf("fixture lacked an automatic push to its fallback branch: %+v", prior)
	}
	// Feed the local outcome recorder the receipt of a separate main landing.
	// The automatic publication on another branch supplies no push for it.
	receipt := ports.LandingReceipt{Target: "refs/heads/main", Head: *row.HostGit.RefHead}
	must(t, r.store.RecordLandingOutcome(r.ctx, row, run, receipt))
	main := read()
	if main.LandingTarget != receipt.Target || main.LandingHead != receipt.Head || main.LandingEvent == 0 || main.Push != "" {
		t.Fatalf("old branch's push was carried onto the new main receipt: %+v", main)
	}
	must(t, r.store.RecordLandingOutcome(r.ctx, row, run, receipt))
	if again := read(); again != main {
		t.Fatalf("same landing produced a second outcome: %+v", again)
	}
	receipt.Head = ports.GitOID(git(r.repo.Root, "commit-tree", string(row.HostGit.Candidate.Tree), "-p", string(receipt.Head), "-m", "fixture changed landing head"))
	must(t, r.store.RecordLandingOutcome(r.ctx, row, run, receipt))
	if fresh := read(); fresh.LandingHead != receipt.Head || fresh.LandingEvent <= main.LandingEvent || fresh.Push != "" {
		t.Fatalf("different landing head was coalesced: %+v", fresh)
	}
}

func TestActionableNoticeOutcomesDeliveryWhileAcceptancePending(t *testing.T) {
	t.Run("landing sent", func(t *testing.T) { deliveryWhilePending(t, false) })
	t.Run("remote uncertain", func(t *testing.T) { deliveryWhilePending(t, true) })
}

func deliveryWhilePending(t *testing.T, remoteUpdate bool) {
	t.Helper()
	r := newPanelReviewRegression(t, nil, nil, true, false, manualNoticeContract)
	fixtureSQL(t, r.localFixture, "UPDATE tasks SET origin_kind='codex',origin_session_id=? WHERE id=?", session, taskOne)
	git := fixtureGit(t, r.localFixture)
	git(r.repo.Root, "branch", "-M", "main")
	remotePath := filepath.Join(r.root, "receiver.git")
	git(r.root, "clone", "--bare", "--", r.repo.Root, remotePath)
	git(r.repo.Root, "remote", "add", "origin", remotePath)
	row := r.run(t, "completed", "")
	r.app.Products, r.app.Locks = r.engine.Products, r.engine.Locks
	board, caller, login := unifiedNoticeBoard(t, r.localFixture, nil, session)
	board.ReadCompletionOutcome = r.store.ReadCompletionOutcome
	principal := r.cfg.Principals[caller.Principal]
	principal.NotificationTargets[ports.ChannelFeishu] = []string{fixtureChat}
	r.cfg.Principals[caller.Principal] = principal
	ctx := login(r.ctx)
	route, err := board.Subscribe(ctx, caller, "pending-outcome", ports.NotificationRoute{Task: taskOne,
		Channel: ports.ChannelFeishu, Target: fixtureChat, Events: []ports.BoardNoticeKind{ports.BoardNoticeAcceptance, ports.BoardNoticeCompleted}})
	must(t, err)
	pending := func() ports.BoardNotice {
		t.Helper()
		rows, err := board.Pending(ctx, caller, route.ID)
		must(t, err)
		if len(rows) != 1 || rows[0].Outcome == nil || rows[0].Outcome.Manual != ports.NoticeStepPending {
			t.Fatalf("missing current manual notice: %+v", rows)
		}
		return rows[0]
	}
	send := func(n ports.BoardNotice) {
		t.Helper()
		a, err := board.Begin(ctx, caller, route.Channel, route.ID, n.ID)
		must(t, err)
		_, err = board.VerifyFeishuAttempt(ctx, caller, route.ID, a.ID, a.Attempt)
		must(t, err)
		_, err = board.Confirm(ctx, caller, route.Channel, route.ID, a.ID, a.Attempt, "om_fixture")
		must(t, err)
	}
	history, err := r.store.NoticeHistory(ctx, taskOne)
	must(t, err)
	beginAndFinish(t, r.localFixture, history[0])
	listed := pending()
	_, err = r.app.Land(ctx, auth.LocalCaller(), ports.LandRequest{TaskID: taskOne, Push: true})
	must(t, err)
	_, err = board.Begin(ctx, caller, route.Channel, route.ID, listed.ID)
	requireCode(t, err, ports.ErrStaleRequest)
	landing := pending()
	if landing.ID == listed.ID || !landing.OutcomeChanged || landing.Outcome.LandingTarget != "refs/heads/main" || landing.Outcome.Push != ports.NoticePushSent {
		t.Fatalf("landing did not retain its own update: %+v", landing)
	}
	send(landing)
	checkCompletion := func(update ports.BoardNotice, intent *ports.BoardNotice) {
		t.Helper()
		key := ports.RequestKey("fixture-after-delivery")
		req := ports.AcceptRequest{Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: taskOne}, Key: &key}}
		for range 2 {
			_, err := r.app.Accept(ctx, auth.LocalCaller(), req)
			must(t, err)
		}
		var completed ports.BoardNotice
		for range 2 {
			rows, err := board.Pending(ctx, caller, route.ID)
			must(t, err)
			if len(rows) != 1 || rows[0].Kind != ports.BoardNoticeCompleted || rows[0].Outcome == nil ||
				rows[0].Outcome.Manual != ports.NoticeStepPassed || rows[0].Outcome.Update != update.Outcome.Update ||
				rows[0].Incident == update.Incident || rows[0].ID == update.ID || completed.ID != "" && rows[0].ID != completed.ID {
				t.Fatalf("acceptance did not get one independent completion: %+v", rows)
			}
			completed = rows[0]
			requireActionableBody(t, notice.DeliverySummary(completed), "人工验收已确认", "暂无需你决定")
		}
		if intent != nil {
			_, err := board.VerifyFeishuAttempt(ctx, caller, route.ID, intent.ID, intent.Attempt)
			requireCode(t, err, ports.ErrStaleRequest)
			_, err = board.Begin(ctx, caller, route.Channel, route.ID, intent.ID)
			requireCode(t, err, ports.ErrRequestConflict)
		}
		send(completed)
		if intent != nil {
			for range 2 {
				old, err := board.Confirm(ctx, caller, route.Channel, route.ID, intent.ID, intent.Attempt, "om_late")
				must(t, err)
				if old.Kind != ports.BoardNoticeAcceptance || old.State != ports.BoardNoticeSent || old.Receipt != "om_late" {
					t.Fatalf("late receipt lost its original binding: %+v", old)
				}
			}
		}
		for range 2 {
			rows, err := board.Pending(ctx, caller, route.ID)
			must(t, err)
			if len(rows) != 0 {
				t.Fatalf("settled delivery was offered again: %+v", rows)
			}
		}
		must(t, board.Revoke(ctx, caller, route.ID))
		replacement, err := board.Subscribe(ctx, caller, "replacement-route", ports.NotificationRoute{Task: taskOne,
			Channel: route.Channel, Target: route.Target, Events: route.Events})
		must(t, err)
		rows, err := board.Pending(ctx, caller, replacement.ID)
		must(t, err)
		if len(rows) != 0 {
			t.Fatal("a new subscription to the same destination duplicated completion")
		}
	}
	if !remoteUpdate {
		checkCompletion(landing, nil)
		return
	}
	remote := func(name string) ports.RemoteDeliveryScope {
		t.Helper()
		target := ports.RemoteDeliveryTarget{Ref: "refs/heads/" + name, Origin: contract.SHA256([]byte("offline fixture"))}
		receipt, err := r.store.OpenRemoteDelivery(ctx, taskOne, target, "")
		must(t, err)
		return receipt.RemoteDeliveryScope
	}
	observe := func(scope ports.RemoteDeliveryScope, key, state string, head ports.GitOID) {
		t.Helper()
		request := contract.SHA256([]byte(key))
		_, err := r.store.OpenRemoteDelivery(ctx, taskOne, scope.RemoteDeliveryTarget, request)
		must(t, err)
		_, err = r.store.FinishRemoteDelivery(ctx, scope, request, ports.RemoteDeliveryObservation{State: state, Head: head, At: time.Now()})
		must(t, err)
	}
	first := remote("fixture-primary")
	observe(first, "confirmed-negative", "not_contained", row.Spec.Base)
	negative := pending()
	requireActionableBody(t, negative.Summary, "0/1", "1 个目标不含", "决定是否接受")
	// The stale Feishu listing for the first observation cannot take the
	// send intent for the newer proof of containment.
	observe(first, "confirmed-positive", "verified", first.Source)
	_, err = board.Begin(ctx, caller, route.Channel, route.ID, negative.ID)
	requireCode(t, err, ports.ErrStaleRequest)
	confirmed := pending()
	requireActionableBody(t, confirmed.Summary, "1/1", "决定是否接受")
	send(confirmed)
	second := remote("fixture-secondary")
	observe(second, "confirmed-absent", "target_absent", "")
	absent := pending()
	requireActionableBody(t, absent.Summary, "1/2", "1 个目标不存在", "决定是否接受")
	send(absent)
	observe(second, "repeat-absent", "target_absent", "")
	observe(first, "offline", "remote_unavailable", "")
	rows, err := board.Pending(ctx, caller, route.ID)
	must(t, err)
	if len(rows) != 0 {
		t.Fatalf("repeated or unavailable observation produced an update: %+v", rows)
	}
	history, err = r.store.NoticeHistory(ctx, taskOne)
	must(t, err)
	if len(history) != 5 {
		t.Fatalf("origin should retain five material states, got %+v", history)
	}
	requireActionableBody(t, history[1].Body, "refs/heads/main", "待人工验收")
	requireActionableBody(t, history[2].Body, "1 个目标不含", "待人工验收")
	requireActionableBody(t, history[4].Body, "1 个目标不存在", "待人工验收")
	disclose := board.CanDecide
	board.CanDecide = nil
	_, err = board.Receipt(ctx, caller, route.ID, absent.ID)
	requireCode(t, err, ports.ErrNotFound)
	board.CanDecide = disclose
	observe(second, "second-positive", "verified", second.Source)
	final := pending()
	intent, err := board.Begin(ctx, caller, route.Channel, route.ID, final.ID)
	must(t, err)
	_, err = board.VerifyFeishuAttempt(ctx, caller, route.ID, intent.ID, intent.Attempt)
	must(t, err)
	checkCompletion(final, &intent)
}

func TestActionableNoticeOutcomesCurrentDecisionAfterRecheck(t *testing.T) {
	for _, mode := range []string{"ordinary", "published checks-only"} {
		t.Run(mode, func(t *testing.T) {
			published := mode == "published checks-only"
			r := newPanelReviewRegression(t, nil, nil, published, false, manualNoticeContract)
			fixtureSQL(t, r.localFixture, "UPDATE tasks SET origin_kind='codex',origin_session_id=? WHERE id=?", session, taskOne)
			before := r.run(t, "completed", "")
			r.app.Products, r.app.Locks = r.engine.Products, r.engine.Locks
			caller := auth.LocalCaller()
			target := ports.TaskTarget{TaskID: taskOne}
			accept := func(key ports.RequestKey) {
				t.Helper()
				_, err := r.app.Accept(r.ctx, caller, ports.AcceptRequest{Mutation: ports.Mutation{Target: target, Key: &key},
					Binding: &ports.AcceptanceBinding{RunID: r.prep.RunID, ProductID: before.Product.ID}})
				must(t, err)
			}
			accept("first-decision")
			assertManualDecisionReads(t, r, ports.NoticeStepPassed)
			prior := r.prep.RunID
			r.prep.ChecksOnly = published
			r.prepareRecheck(t)
			row := r.run(t, "completed", "")
			if row.Product.ID != before.Product.ID || row.Product.Run.RunID == prior || row.Acceptance == nil {
				t.Fatal("fixture did not preserve the historical decision across a same-product recheck")
			}
			assertManualDecisionReads(t, r, ports.NoticeStepPending)
			board, actor, login := unifiedNoticeBoard(t, r.localFixture, nil, session)
			board.ReadCompletionOutcome = r.store.ReadCompletionOutcome
			ctx := login(r.ctx)
			route, err := board.Subscribe(ctx, actor, "recheck", ports.NotificationRoute{Task: taskOne, Channel: ports.ChannelCodex,
				Target: session, Events: []ports.BoardNoticeKind{ports.BoardNoticeAcceptance, ports.BoardNoticeCompleted}})
			must(t, err)
			checkPending := func(revision bool) {
				t.Helper()
				history, err := r.store.NoticeHistory(ctx, taskOne)
				must(t, err)
				n := history[len(history)-1]
				if strings.Contains(n.Body, string(prior)) || !strings.Contains(n.DedupeKey, string(r.prep.RunID)) {
					t.Fatal("the current notification did not bind the recheck run")
				}
				requireActionableBody(t, n.Body, "待人工验收", string(r.prep.RunID), "决定是否接受")
				if strings.Contains(n.Body, "人工验收已确认") || strings.Contains(n.Body, "人工验收对象待核实") {
					t.Fatalf("prior approval changed the new decision: %q", n.Body)
				}
				beginAndFinish(t, r.localFixture, n)
				view, err := r.queries.Status(ctx, caller, ports.StatusRequest{Target: target})
				must(t, err)
				pending, err := r.queries.PendingAcceptance(ctx, caller, target, view)
				must(t, err)
				items, err := r.queries.ActionItems(ctx, caller, ports.ActionItemsRequest{})
				must(t, err)
				rows, err := board.Pending(ctx, actor, route.ID)
				must(t, err)
				if pending == nil || pending.Run != r.prep.RunID || len(items.Items) != 1 || !ports.Equal(items.Items[0].RunID, &pending.Run) ||
					len(rows) != 1 || rows[0].Kind != ports.BoardNoticeAcceptance || rows[0].Outcome == nil ||
					rows[0].Outcome.Manual != ports.NoticeStepPending || rows[0].OutcomeChanged != revision {
					t.Fatalf("inconsistent recheck decision: %+v %+v %+v", pending, items.Items, rows)
				}
				requireActionableBody(t, notice.DeliverySummary(rows[0]), "待人工验收", "决定是否接受")
				now := time.Now().Add(time.Second)
				stats, err := r.store.NotificationStats(ctx, now.Add(-time.Hour), now, now)
				must(t, err)
				want := int64(1)
				if revision {
					want++
				}
				if stats.Categories[ports.NoticeDecisionCategory][ports.NoticeSent] != want {
					t.Fatalf("wrong decision count after recheck: %+v", stats.Categories)
				}
			}
			checkPending(false)
			if published {
				scope, err := r.store.OpenRemoteDelivery(ctx, taskOne, ports.RemoteDeliveryTarget{
					Ref: "refs/heads/fixture", Origin: contract.SHA256([]byte("offline fixture"))}, "")
				must(t, err)
				request := contract.SHA256([]byte("recheck"))
				_, err = r.store.OpenRemoteDelivery(ctx, taskOne, scope.RemoteDeliveryTarget, request)
				must(t, err)
				_, err = r.store.FinishRemoteDelivery(ctx, scope.RemoteDeliveryScope, request,
					ports.RemoteDeliveryObservation{State: "verified", Head: scope.Source, At: time.Now()})
				must(t, err)
				checkPending(true)
			}
			accept("current-decision")
			assertManualDecisionReads(t, r, ports.NoticeStepPassed)
			o, err := r.store.ReadCompletionOutcome(ctx, ports.ExecutionBinding{TaskID: taskOne, RunID: &r.prep.RunID})
			must(t, err)
			items, err := r.queries.ActionItems(ctx, caller, ports.ActionItemsRequest{})
			must(t, err)
			if o.Manual != ports.NoticeStepPassed || len(items.Items) != 0 {
				t.Fatalf("new decision did not settle the recheck: %+v %+v", o, items.Items)
			}
		})
	}
}

func TestActionableNoticeOutcomesReviewRechecks(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config map[string]any
	}{
		{"single", map[string]any{"agent": map[string]any{"kind": "codex"}}},
		{"panel", regressionGroup(true)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newPanelReviewRegression(t, tc.config, nil, true, false)
			first := r.run(t, "completed", "")
			r.prep.ChecksOnly = true
			r.prepareRecheck(t)
			next := r.run(t, "completed", "")
			read := func() ports.NoticeOutcome {
				t.Helper()
				o, err := r.store.ReadCompletionOutcome(r.ctx, ports.ExecutionBinding{TaskID: taskOne, RunID: &r.prep.RunID})
				must(t, err)
				return o
			}
			if o := read(); first.Product.ID != next.Product.ID || o.Review != ports.NoticeStepPassed || o.Checks != ports.NoticeStepPassed {
				t.Fatalf("checks-only recheck lost its applicable review: %+v", o)
			}
			fixtureSQL(t, r.localFixture, "UPDATE events SET detail_json=json_set(detail_json,'$.checks_only',0) WHERE task_id=? AND run_id=? AND kind='recheck_completed'", taskOne, r.prep.RunID)
			if o := read(); o.Review != ports.NoticeStepUnverified {
				t.Fatalf("recheck inherited an approval without its reuse witness: %+v", o)
			}
		})
	}
}

func TestActionableNoticeOutcomesParentManualAndReview(t *testing.T) {
	g := newGitWorkflowFixture(t, []workflowNode{{name: "verify", manual: true}}, true, map[string]any{"agent": map[string]any{"kind": "codex"}})
	g.executor.Proof = g.store
	g.executor.Packages = verification.Packages{Git: g.repository, Exec: platform.Executor{}, Env: []string{}}
	g.executor.Reviewers = map[ports.ProviderKind]ports.ReviewAdapter{
		ports.ProviderCodex: fixtureReviewFunc(func(req ports.ReviewRequest) ports.ReviewResult {
			return fixtureCoverage(t, req, g.admission.Definition.Spec.Contract.Acceptance, regressionVerdict("approve"))
		}),
	}
	g.queries.Auth = host.LocalTrust{Parents: g.authority, Rows: g.store, Repos: g.queries.Repos}
	const alternate = "11111111-2222-4333-8444-555555555555"
	board, caller, login := unifiedNoticeBoard(t, g.localFixture, g.authority, session, alternate)
	box := sqlite.LocalOutbox{Local: g.store, Parents: g.authority}
	board.ReadParentOutcome, board.ParentResultCovered = box.ReadParentCompletionOutcome, box.ParentResultCovered
	ctx := login(g.ctx)
	g.tick(t)
	g.finish(t, "verify")
	p := g.tick(t)
	member := p.Children[0]
	accept := func(child ports.ChildSnapshot) {
		t.Helper()
		if child.State != "awaiting_acceptance" || child.Artifact == nil {
			t.Fatalf("no current manual decision: %+v", child)
		}
		b := ports.AcceptanceBinding{ProductID: child.Artifact.ProductID, RunID: *child.RunID, Generation: child.Generation, InputSHA256: child.Manifest.Digest}
		must(t, g.engine.ControlLocal(g.ctx, g.parentID, parent.Control{Kind: ports.CommandAccept, Actor: "fixture",
			Fence: ports.ParentFence{ChildName: child.Task.ChildName}, Acceptance: &b, Note: []byte("Inspected the fixture product.")}))
	}
	must(t, box.SampleParentException(ctx, member.Task.ID))
	for _, target := range []string{session, alternate} {
		route, err := board.Subscribe(ctx, caller, ports.RequestKey("member-"+target), ports.NotificationRoute{Root: p.Task.ID, Task: member.Task.ID,
			Channel: ports.ChannelCodex, Target: target, Events: []ports.BoardNoticeKind{ports.BoardNoticeAcceptance}})
		must(t, err)
		pending, err := board.Pending(ctx, caller, route.ID)
		must(t, err)
		if (len(pending) == 1) != (target == alternate) {
			t.Fatalf("wrong destination for the member decision: %+v", pending)
		}
	}
	history := outcomeNotices(t, g.localFixture, member.Task.ID, ports.NoticeParentInput)
	if len(history) != 1 || history[0].Kind != ports.NoticeParentInput {
		t.Fatalf("missing native decision for the member: %+v", history)
	}
	beginAndFinish(t, g.localFixture, history[0])
	accept(member)
	g.tick(t)
	g.finish(t, parent.Final)
	p = g.tick(t)
	accept(p.Final)
	p = g.tick(t)
	history = outcomeNotices(t, g.localFixture, p.Final.Task.ID, ports.NoticeParent)
	if p.Status != "completed" || len(history) != 1 {
		t.Fatalf("parent did not retain its final outcome: state=%s notices=%+v", p.Status, history)
	}
	requireActionableBody(t, history[0].Body, "父任务已通过最终验收", "审阅通过", "人工验收已确认")
	stale := p
	approval := *p.Final.Approval
	approval.Generation++
	stale.Final.Approval = &approval
	outcome, err := g.store.ParentCompletionOutcome(ctx, stale)
	must(t, err)
	if outcome.Manual != ports.NoticeStepUnverified || outcome.Review != ports.NoticeStepPassed {
		t.Fatalf("stale approval contaminated current parent evidence: %+v", outcome)
	}
}

type finalBudgetSettlement struct{ ports.LocalRunTx }

func (f finalBudgetSettlement) SettleRun(ctx context.Context, o ports.RunOutcome) (ports.RunRecord, error) {
	// Model a final stage whose execution authority retained an explicit
	// budget question. Ordinary verification-only rejection opens no question.
	if o.Run.Task.Kind == ports.FinalTask && o.Reason != nil && *o.Reason == "REVIEW_CHANGES_REQUESTED" {
		o.ReviewQuestion = "The final stage requires a decision on additional review rounds."
	}
	return f.LocalRunTx.SettleRun(ctx, o)
}

func TestActionableNoticeOutcomesFinalReviewBudgetStats(t *testing.T) {
	g := newGitWorkflowFixture(t, []workflowNode{{name: "verify"}}, false, map[string]any{
		"agent": map[string]any{"kind": "codex"}, "max_review_rounds": 1,
	})
	g.executor.Proof = g.store
	g.executor.Packages = verification.Packages{Git: g.repository, Exec: platform.Executor{}, Env: []string{}}
	g.executor.Reviewers = map[ports.ProviderKind]ports.ReviewAdapter{
		ports.ProviderCodex: fixtureReviewFunc(func(req ports.ReviewRequest) ports.ReviewResult {
			finding := regressionFinding("F1")
			finding.File = "verify.txt"
			finding.RequiredFix = strings.ReplaceAll(finding.RequiredFix, "app.py", finding.File)
			return fixtureCoverage(t, req, g.admission.Definition.Spec.Contract.Acceptance, regressionVerdict("request_changes", finding))
		}),
	}
	g.tick(t)
	g.finish(t, "verify")
	g.tick(t)
	g.executor.Runs = finalBudgetSettlement{g.store}
	g.finish(t, parent.Final)
	p := g.tick(t)
	finalRun, err := g.store.Run(g.ctx, *p.Final.RunID)
	must(t, err)
	var reason ports.ErrorCode
	if finalRun.Reason != nil {
		reason = *finalRun.Reason
	}
	if p.Final.State != "blocked" || reason != "REVIEW_CHANGES_REQUESTED" {
		t.Fatalf("expected final review rejection, got %s/%s", p.Final.State, reason)
	}
	questions, err := g.store.Questions(g.ctx, &p.Final.Task.ID, new("open"))
	must(t, err)
	if !slices.ContainsFunc(questions, func(q ports.Question) bool {
		return q.Kind == ports.ReviewBudgetQuestion && ports.Equal(q.RunID, p.Final.RunID)
	}) {
		t.Fatal("synthetic final settlement did not retain its run-bound decision")
	}
	box := sqlite.LocalOutbox{Local: g.store, Parents: g.authority}
	must(t, box.SampleParentException(g.ctx, p.Final.Task.ID))
	history := outcomeNotices(t, g.localFixture, p.Final.Task.ID, ports.NoticeParentBlocked)
	if len(history) != 1 || history[0].Kind != ports.NoticeParentBlocked {
		t.Fatalf("missing native final review decision: %+v", history)
	}
	beginAndFinish(t, g.localFixture, history[0])
	reply := cliReply(t, g.ctx, cli.Options{Host: &host.Services{Local: g.store, Queries: g.queries}}, "system", "notification-stats")
	requireReply(t, reply, "")
	stats := decode[sqlite.NotificationStats](t, reply.Data)
	if stats.Categories[ports.NoticeDecisionCategory][ports.NoticeSent] != 1 || stats.Categories[ports.NoticeExceptionCategory][ports.NoticeSent] != 0 {
		t.Fatalf("final decision was misclassified: %s", reply.Data)
	}
}
