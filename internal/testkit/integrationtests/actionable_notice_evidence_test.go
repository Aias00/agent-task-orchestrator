package integrationtests

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/observer"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/verification"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func requireActionableBody(t *testing.T, got string, want ...string) {
	t.Helper()
	for _, phrase := range want {
		if !strings.Contains(got, phrase) {
			t.Fatalf("missing %q in notice %q", phrase, got)
		}
	}
	for _, private := range []string{"PRIVATE_FIXTURE", "private-step", "private-owner", "private.py", "blocker_details", "run unsafe", session} {
		if strings.Contains(got, private) {
			t.Fatalf("private text reached delivery: %q", got)
		}
	}
}

func actionableWorker(category, gap string) ports.WorkerResult {
	return ports.WorkerResult{Reported: true, Status: ports.WorkerBlocked,
		Blocker: "PRIVATE_FIXTURE", NextStep: "private-step", BlockerDetails: &ports.WorkerBlockerDetails{
			Version: 1, Category: category, Missing: []string{gap},
			Evidence:       []ports.WorkerBlockerEvidence{{Path: "internal/private.py", Observation: "PRIVATE_FIXTURE"}},
			SuggestedOwner: "private-owner", NextStep: "run unsafe",
		},
	}
}

func TestActionableNoticeEvidenceStandalone(t *testing.T) {
	r := newReviewRegression(t, nil, nil)
	for i, tc := range []struct {
		label  string
		worker ports.WorkerResult
		want   []string
	}{
		{"scope", actionableWorker("permission", "protected installer needs a scope decision"), []string{"权限不足", "授权对象未知", "Worker", "主控", "需要新增授权"}},
		{"evidence", actionableWorker("missing_evidence", "PostgreSQL environment verification"), []string{"缺少验证证据", "缺失回执未知", "Worker", "主控", "复验", "暂无需"}},
		{"legacy", ports.WorkerResult{Status: ports.WorkerBlocked, Reported: true}, []string{"未知", "主控"}},
		{"overlong admitted detail", actionableWorker("permission", "protected "+strings.Repeat("y", 144)+" installer"), []string{"未知", "主控"}},
		{"wrong type", actionableWorker("missing_evidence", "installer alteration"), []string{"Worker", "主控"}},
		{"negated installer", actionableWorker("permission", "installer is not protected"), []string{"权限", "主控"}},
		{"unrelated scope", actionableWorker("permission", "installer mentioned, protected configuration"), []string{"权限", "主控"}},
		{"verified database", actionableWorker("missing_evidence", "PostgreSQL verified, missing HTTP proof"), []string{"Worker", "主控"}},
		{"ready database", actionableWorker("dependency", "PostgreSQL ready but missing another dependency"), []string{"Worker", "主控"}},
		{"oversize", actionableWorker("permission", "installer"+strings.Repeat("x", 300)), []string{"未知", "主控"}},
		{"private", actionableWorker("missing_evidence", "PostgreSQL PRIVATE_FIXTURE"), []string{"未知", "主控"}},
	} {
		if i > 0 {
			retryPrepareKind(t, r, ports.RunResume)
		}
		if tc.label == "private" {
			r.engine.Redact = func(s string) string { return strings.ReplaceAll(s, "PRIVATE_FIXTURE", "[redacted]") }
		}
		r.onWorker = func(ports.WorkerRequest) ports.WorkerResult { return tc.worker }
		r.run(t, "blocked", "WORKER_BLOCKED")
		rows, err := r.store.NoticeHistory(r.ctx, taskOne)
		must(t, err)
		found := 0
		for _, n := range rows {
			if n.Kind == ports.NoticeFailure && strings.Contains(n.Body, string(r.prep.RunID)) {
				found++
				requireActionableBody(t, n.Body, tc.want...)
				if strings.Contains(n.Body, "安装器") || strings.Contains(n.Body, "PostgreSQL") {
					t.Fatalf("%s reused another run's report: %q", tc.label, n.Body)
				}
			}
		}
		if found != 1 {
			t.Fatalf("%s: expected one bound notice, got %d", tc.label, found)
		}
	}
}

type actionableSender struct {
	*unifiedNoticeQueue
	bodies []string
}

func (q *actionableSender) Send(ctx context.Context, attempt ports.NoticeAttempt) (*ports.QueueReceipt, error) {
	q.bodies = append(q.bodies, attempt.Notice.Body)
	return q.unifiedNoticeQueue.Send(ctx, attempt)
}

func TestActionableNoticeEvidenceParent(t *testing.T) {
	t.Setenv("ATO_INTEGRATION_GIT", "1")
	g := newGitWorkflowFixture(t, []workflowNode{{name: "verify"}}, false)
	g.queries.Auth = host.LocalTrust{Parents: g.authority, Rows: g.store, Repos: g.queries.Repos}
	s, c, login := unifiedNoticeBoard(t, g.localFixture, g.authority, session)
	ctx := login(g.ctx)
	sub, err := s.Subscribe(ctx, c, "actionable-stage", ports.NotificationRoute{Root: g.parentID, Task: g.parentID, Channel: ports.ChannelCodex, Target: session, Events: []ports.BoardNoticeKind{ports.BoardNoticeBlocked}})
	must(t, err)
	var receipt ports.WorkerResult
	g.executor.Workers[ports.ProviderCodex] = workflowFixtureWorker(func(ctx context.Context, r ports.WorkerRequest) (ports.WorkerResult, error) {
		return receipt, nil
	})
	outbox := sqlite.LocalOutbox{Local: g.store, Parents: g.authority}
	queue := &unifiedNoticeQueue{targets: map[string]bool{session: true}}
	scope := actionableWorker("permission", "protected installer change")
	scope.BlockerDetails.Missing = []string{"修改受保护的安装器需要批准", "另需 PostgreSQL 实库验证"}
	database := actionableWorker("missing_evidence", "缺少 PostgreSQL 实测回执")
	database.BlockerDetails.Evidence[0].Observation = "安装器的修改已结束"
	var prior ports.RunID
	for i, tc := range []struct {
		worker ports.WorkerResult
		want   []string
	}{
		{actionableWorker("permission", "protected installer change"), []string{"权限不足", "授权对象未知", "主控", "需要新增授权"}},
		{actionableWorker("missing_evidence", "PostgreSQL reproduction required"), []string{"缺少验证证据", "缺失回执未知", "主控", "复验", "暂无需"}},
		{scope, []string{"权限不足", "授权对象未知", "主控", "需要新增授权"}},
		{database, []string{"缺少验证证据", "缺失回执未知", "主控", "复验", "暂无需"}},
	} {
		if i > 0 {
			must(t, g.engine.ControlLocal(g.ctx, g.parentID, parent.Control{Kind: ports.CommandResume, Fence: ports.ParentFence{ChildName: "verify"}}))
		}
		g.tick(t)
		launch := g.launch(t, "verify")
		if launch.RunID == prior {
			t.Fatal("expected a new run for the same member")
		}
		prior = launch.RunID
		receipt = tc.worker
		g.finish(t, "verify")
		p := g.tick(t)
		if p.Children[0].State != "blocked" || p.Children[0].RunID == nil || *p.Children[0].RunID != launch.RunID {
			t.Fatalf("unbound member: %+v", p.Children[0])
		}
		must(t, outbox.SampleParentException(g.ctx, launch.Task.ID))
		rows, err := outbox.Pending(g.ctx)
		must(t, err)
		found := 0
		for _, n := range rows {
			if n.Kind != ports.NoticeParentBlocked || n.TaskID != launch.Task.ID {
				continue
			}
			claim, err := outbox.Claim(g.ctx, n)
			must(t, err)
			if claim == nil {
				continue
			}
			intent, err := outbox.Begin(g.ctx, *claim, nil)
			must(t, err)
			if intent == nil {
				t.Fatal("missing current delivery intent")
			}
			found++
			requireActionableBody(t, intent.Notice.Body, append(tc.want, "父任务", "verify")...)
			if strings.Contains(intent.Notice.Body, "安装器") || strings.Contains(intent.Notice.Body, "PostgreSQL") {
				t.Fatalf("stale facts: %s", intent.Notice.Body)
			}
			ack, err := queue.Send(ctx, *intent)
			must(t, err)
			confirmed, err := outbox.Finish(ctx, *intent, *ack)
			must(t, err)
			if !confirmed {
				t.Fatal("origin claim was not confirmed")
			}
		}
		if found != 1 {
			t.Fatalf("run %d has %d current member notices", i, found)
		}
		routed, err := s.Pending(ctx, c, sub.ID)
		must(t, err)
		if len(routed) != 1 || routed[0].Incident == "" {
			t.Fatalf("parent projection: %+v", routed)
		}
		requireActionableBody(t, routed[0].Summary, tc.want...)
		if strings.Contains(routed[0].Summary, "安装器") || strings.Contains(routed[0].Summary, "PostgreSQL") {
			t.Fatal("old cause crossed the checkpoint")
		}
		sender := &actionableSender{unifiedNoticeQueue: queue}
		must(t, observer.DeliverBoardCodex(ctx, s, c, login, sender))
		if len(sender.bodies) != 1 {
			t.Fatalf("expected one board send, got %d", len(sender.bodies))
		}
		requireActionableBody(t, sender.bodies[0], routed[0].Summary)
		must(t, observer.DeliverBoardCodex(ctx, s, c, login, sender))
		if len(sender.bodies) != 1 {
			t.Fatal("confirmed board receipt was sent twice")
		}
	}
}

func TestActionableNoticeEvidenceReviewFeedback(t *testing.T) {
	r := newReviewRegression(t, regressionGroup(false), nil)
	r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
		findings := make([]ports.Finding, 0, 128)
		for i := range 128 {
			f := regressionFinding(fmt.Sprintf("F%d", i))
			f.RequiredFix = fmt.Sprintf("item input%d | app.py#handle | fix input", i) + fixtureCases
			f.Title, f.Evidence = fmt.Sprintf("Issue %d", i), *req.Binding.MemberID+strings.Repeat("x", 1000)
			findings = append(findings, f)
		}
		return regressionVerdict("request_changes", findings...)
	}
	r.run(t, "blocked", "REVIEW_FEEDBACK_TOO_LARGE")
	history, err := r.store.NoticeHistory(r.ctx, taskOne)
	must(t, err)
	if len(history) != 1 {
		t.Fatalf("failure notices: %d", len(history))
	}
	requireActionableBody(t, history[0].Body, "宿主检查通过", "反馈超限", "交接", "主控")
	if strings.Contains(history[0].Body, "检查未通过") || strings.Contains(history[0].Body, strings.Repeat("x", 32)) {
		t.Fatal("review payload or wrong outcome in notice")
	}
}

func TestActionableNoticeEvidenceChecksAndReviewDecision(t *testing.T) {
	t.Run("failed host checks", func(t *testing.T) {
		r := newReviewRegression(t, nil, nil, func(worker map[string]any) { worker["max_attempts"] = 1 })
		r.onCheck = func(ports.ExecRequest) int { return 1 }
		r.run(t, "blocked", "CHECKS_FAILED")
		rows, err := r.store.NoticeHistory(r.ctx, taskOne)
		must(t, err)
		if len(rows) != 1 {
			t.Fatalf("check notices: %+v", rows)
		}
		requireActionableBody(t, rows[0].Body, "宿主", "失败", "主控", "复验")
		if strings.Contains(rows[0].Body, "宿主检查通过") || strings.Contains(rows[0].Body, "追加审阅") {
			t.Fatal("check failure was attributed to review")
		}
	})
	t.Run("authorized review question", func(t *testing.T) {
		review := map[string]any{"agent": map[string]any{"kind": "codex"}, "max_review_rounds": 1}
		r := newReviewRegression(t, review, nil)
		r.onReview = func(ports.ReviewRequest) ports.ReviewResult {
			return regressionVerdict("request_changes", regressionFinding("F1"))
		}
		r.run(t, "blocked", "REVIEW_CHANGES_REQUESTED")
		q := pendingReviewBudget(t, r)
		rows, err := r.store.NoticeHistory(r.ctx, taskOne)
		must(t, err)
		if len(rows) != 1 {
			t.Fatalf("review notices: %+v", rows)
		}
		requireActionableBody(t, rows[0].Body, "宿主检查通过", "需要你", "追加", "显式恢复")
		if strings.Contains(rows[0].Body, "Wrong branch") || strings.Contains(rows[0].Body, q.Text) {
			t.Fatal("raw review feedback reached notice")
		}
		s, c, login := unifiedNoticeBoard(t, r.localFixture, nil, session)
		usePanelsLauncher(r)
		ctx := login(r.ctx)
		route, err := s.Subscribe(ctx, c, "review-visibility", ports.NotificationRoute{Task: taskOne, Channel: ports.ChannelCodex, Target: session, Events: []ports.BoardNoticeKind{ports.BoardNoticeQuestion, ports.BoardNoticeBlocked}})
		must(t, err)
		open, err := s.Pending(ctx, c, route.ID)
		must(t, err)
		if len(open) != 2 {
			t.Fatalf("decision and read-only summaries: %+v", open)
		}
		for _, event := range open {
			requireActionableBody(t, event.Summary, "宿主检查通过")
			if strings.Contains(event.Summary, q.Text) {
				t.Fatal("raw findings reached the route")
			}
			switch event.Kind {
			case ports.BoardNoticeQuestion:
				requireActionableBody(t, event.Summary, "追加", "1 至 50", "显式恢复")
			case ports.BoardNoticeBlocked:
				if strings.Contains(event.Summary, "追加") || strings.Contains(event.Summary, "1 至 50") {
					t.Fatalf("blocker disclosed pending decision: %q", event.Summary)
				}
			default:
				t.Fatalf("unexpected delivery: %s", event.Kind)
			}
		}
	})
	t.Run("unverified execution", func(t *testing.T) {
		r := newReviewRegression(t, nil, nil)
		r.onWorker = func(ports.WorkerRequest) ports.WorkerResult {
			result := actionableWorker("permission", "protected installer")
			result.Reported = false
			return result
		}
		r.run(t, "blocked", ports.ErrExecutionUnknown)
		rows, err := r.store.NoticeHistory(r.ctx, taskOne)
		must(t, err)
		if len(rows) != 1 {
			t.Fatalf("unverified notices: %+v", rows)
		}
		requireActionableBody(t, rows[0].Body, "执行结果不明", "主控", "副作用", "重试")
		if strings.Contains(rows[0].Body, "安装器") {
			t.Fatal("unverified execution inherited a worker diagnosis")
		}
	})
}

func TestActionableNoticeEvidenceHumanConfirmation(t *testing.T) {
	t.Run("installer clarification", func(t *testing.T) {
		r := newReviewRegression(t, nil, nil)
		fixtureSQL(t, r.localFixture, "UPDATE tasks SET origin_kind='codex',origin_session_id=? WHERE id=?", session, taskOne)
		r.onWorker = func(ports.WorkerRequest) ports.WorkerResult {
			return ports.WorkerResult{Reported: true, Status: ports.WorkerNeedsInput, Summary: "May I modify the installer?", Blocker: "PRIVATE_FIXTURE"}
		}
		r.run(t, "waiting_input", "NEEDS_INPUT")
		h, err := r.store.NoticeHistory(r.ctx, taskOne)
		must(t, err)
		if len(h) != 1 || h[0].Kind != ports.NoticeQuestion {
			t.Fatalf("question notifications: %+v", h)
		}
		requireActionableBody(t, h[0].Body, "等待人工确认", "问题对象待核实", "答复")
		s, c, login := unifiedNoticeBoard(t, r.localFixture, nil, session)
		usePanelsLauncher(r)
		ctx := login(r.ctx)
		route, err := s.Subscribe(ctx, c, "authorized-clarification", ports.NotificationRoute{Task: taskOne, Channel: ports.ChannelCodex, Target: session, Events: []ports.BoardNoticeKind{ports.BoardNoticeQuestion}})
		must(t, err)
		open, err := s.Pending(ctx, c, route.ID)
		must(t, err)
		if len(open) != 1 {
			t.Fatalf("missing routed decision: %+v", open)
		}
		requireActionableBody(t, open[0].Summary, "等待人工确认", "问题对象待核实", "答复")
		if strings.Contains(open[0].Summary+h[0].Body, "May I") || strings.Contains(open[0].Summary+h[0].Body, "安装器") {
			t.Fatal("raw question in notice")
		}
	})
	t.Run("clarification", func(t *testing.T) {
		r := newReviewRegression(t, nil, nil)
		fixtureSQL(t, r.localFixture, "UPDATE tasks SET origin_kind='codex',origin_session_id=? WHERE id=?", session, taskOne)
		r.onWorker = func(ports.WorkerRequest) ports.WorkerResult {
			return ports.WorkerResult{Reported: true, Status: ports.WorkerNeedsInput, Summary: "PRIVATE_FIXTURE", Blocker: "private-step"}
		}
		r.run(t, "waiting_input", "NEEDS_INPUT")
		rows, err := r.store.NoticeHistory(r.ctx, taskOne)
		must(t, err)
		if len(rows) != 1 || rows[0].Kind != ports.NoticeQuestion {
			t.Fatalf("missing question notice: %+v", rows)
		}
		requireActionableBody(t, rows[0].Body, "等待人工确认", "答复", "恢复", "inbox", "answer")
	})
	t.Run("approval", func(t *testing.T) {
		r := newReviewRegression(t, nil, nil)
		fixtureSQL(t, r.localFixture, "UPDATE tasks SET origin_kind='codex',origin_session_id=? WHERE id=?", session, taskOne)
		_, err := r.store.OpenQuestion(r.ctx, ports.Question{TaskID: taskOne, Kind: "action_policy", Text: "PRIVATE_FIXTURE",
			Reason: "ACTION_POLICY_APPROVAL:" + string(ports.PolicyHostCheck), PurposeRef: new("private-step")}, nil)
		must(t, err)
		rows, err := r.store.NoticeHistory(r.ctx, taskOne)
		must(t, err)
		if len(rows) != 1 {
			t.Fatalf("missing approval notice: %+v", rows)
		}
		requireActionableBody(t, rows[0].Body, "宿主检查", "批准或拒绝", "本次请求")
	})
	t.Run("acceptance", func(t *testing.T) {
		r := newReviewRegression(t, nil, nil, func(c map[string]any) {
			c["acceptance"] = []map[string]any{
				{"id": "probe", "kind": "command", "description": "fixture", "checks": [][]string{{"go", "test", "./..."}}},
				{"id": "manual", "kind": "manual", "description": "PRIVATE_FIXTURE"},
			}
		})
		r.run(t, "completed", "")
		rows, err := r.store.NoticeHistory(r.ctx, taskOne)
		must(t, err)
		if len(rows) != 1 || rows[0].Kind != ports.NoticeCompletion {
			t.Fatalf("missing manual notice: %+v", rows)
		}
		requireActionableBody(t, rows[0].Body, "宿主检查通过", "1 项待人工验收", "决定是否接受")
	})
}

func TestActionableNoticeEvidenceDecisionFences(t *testing.T) {
	for _, when := range []string{"before claim", "after claim", "after begin"} {
		t.Run("review/"+when, func(t *testing.T) {
			r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "codex"}, "max_review_rounds": 1}, nil)
			fixtureSQL(t, r.localFixture, "UPDATE tasks SET origin_kind='codex',origin_session_id=? WHERE id=?", session, taskOne)
			r.onReview = func(ports.ReviewRequest) ports.ReviewResult {
				return regressionVerdict("request_changes", regressionFinding("F1"))
			}
			r.run(t, "blocked", "REVIEW_CHANGES_REQUESTED")
			q := pendingReviewBudget(t, r)
			usePanelsLauncher(r)
			checkDecisionFence(t, r, when, ports.NoticeFailure, func() {
				requireReply(t, panelsCLI(t, r, "answer", string(q.ID), "--answer", "+2", "--request-id", "answer-after-sample"), "")
			})
		})
		if when != "after begin" {
			t.Run("damaged review/"+when, func(t *testing.T) {
				r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "codex"}, "max_review_rounds": 1}, nil)
				fixtureSQL(t, r.localFixture, "UPDATE tasks SET origin_kind='codex',origin_session_id=? WHERE id=?", session, taskOne)
				r.onReview = func(ports.ReviewRequest) ports.ReviewResult {
					return regressionVerdict("request_changes", regressionFinding("F1"))
				}
				r.run(t, "blocked", "REVIEW_CHANGES_REQUESTED")
				q := pendingReviewBudget(t, r)
				fixtureSQL(t, r.localFixture, `UPDATE tasks SET stage_json=json_set(stage_json,'$.notice_evidence.checks',json_array()) WHERE id=?`, taskOne)
				usePanelsLauncher(r)
				checkDecisionFence(t, r, when, ports.NoticeFailure, func() {
					requireReply(t, panelsCLI(t, r, "answer", string(q.ID), "--answer", "+2", "--request-id", "answer-after-sample"), "")
				})
			})
		}
		t.Run("acceptance/"+when, func(t *testing.T) {
			r := newReviewRegression(t, nil, nil, manualNoticeContract)
			fixtureSQL(t, r.localFixture, "UPDATE tasks SET origin_kind='codex',origin_session_id=? WHERE id=?", session, taskOne)
			row := r.run(t, "completed", "")
			checkDecisionFence(t, r, when, ports.NoticeCompletion, func() {
				_, err := r.store.RecordAcceptance(r.ctx, row, ports.AcceptRequest{})
				must(t, err)
			})
		})
	}
}

func checkDecisionFence(t *testing.T, r *reviewRegression, when string, kind ports.NoticeKind, decide func()) {
	t.Helper()
	outbox := sqlite.LocalOutbox{Local: r.store}
	rows, err := outbox.Pending(r.ctx)
	must(t, err)
	if len(rows) != 1 || rows[0].Kind != kind {
		t.Fatalf("missing live decision: %+v", rows)
	}
	decisionID := rows[0].ID
	if when == "before claim" {
		decide()
	}
	claim, err := outbox.Claim(r.ctx, rows[0])
	must(t, err)
	if when == "before claim" && kind == ports.NoticeFailure && claim != nil {
		t.Fatal("closed budget was claimed")
	}
	if claim == nil {
		if when != "before claim" {
			t.Fatal("live decision was not claimed")
		}
	} else {
		if when == "after claim" {
			decide()
		}
		intent, err := outbox.Begin(r.ctx, *claim, nil)
		must(t, err)
		if when == "after begin" {
			if intent == nil || intent.Notice.Target == nil {
				t.Fatal("no durable intent for the live decision")
			}
			decide()
			receipt := ports.QueueReceipt{AttemptID: intent.AttemptID, Binding: intent.Binding, Target: *intent.Notice.Target, MessageID: "00000000-0000-0000-0000-000000000006"}
			bad := receipt
			bad.Binding = ""
			if ok, err := outbox.Finish(r.ctx, *intent, bad); err != nil || ok {
				t.Fatalf("unbound late receipt: %v, %v", ok, err)
			}
			for range 2 {
				ok, err := outbox.Finish(r.ctx, *intent, receipt)
				must(t, err)
				if !ok {
					t.Fatal("lost the matching late acknowledgement")
				}
			}
		} else if intent != nil {
			t.Fatalf("resolved decision crossed the send fence: %s", intent.Notice.Body)
		}
	}
	rows, err = outbox.Pending(r.ctx)
	must(t, err)
	if kind == ports.NoticeCompletion {
		if len(rows) != 1 || rows[0].ID == decisionID || rows[0].Kind != ports.NoticeCompletion {
			t.Fatalf("expected one result to replace the resolved decision: %+v", rows)
		}
		requireActionableBody(t, rows[0].Body, "人工验收已确认", "暂无需你决定")
		return
	}
	if len(rows) != 0 {
		t.Fatalf("answered decision returned to the pending queue: %+v", rows)
	}
}

// The host can encounter the same conflict while preparing a checkout,
// before running checks, or after checking the product and before publishing.
type landingNoticeFixture struct {
	ports.Products
	remaining int
	repair    bool
}

func (f *landingNoticeFixture) RepairLanding(context.Context, ports.Worktree, *ports.GitCandidate, bool) (bool, error) {
	f.remaining--
	if f.remaining == 0 {
		if f.repair {
			return true, nil
		}
		return false, contract.ErrorDetail(ports.ErrLandingRepairBlocked, nil, "PRIVATE_FIXTURE")
	}
	return false, nil
}

func (f *landingNoticeFixture) RequireLandingResolution(context.Context, ports.Worktree) error {
	return nil
}

func TestActionableNoticeEvidenceLandingStages(t *testing.T) {
	for i, stage := range []string{"派发阶段", "检查前", "发布前"} {
		t.Run(stage, func(t *testing.T) {
			r := newReviewRegression(t, nil, nil, retryOptIn)
			host := &landingNoticeFixture{Products: r.engine.Products, remaining: i + 1}
			r.engine.Products = host
			checks := 0
			r.onCheck = func(ports.ExecRequest) int { checks++; return 0 }
			r.run(t, "blocked", ports.ErrLandingRepairBlocked)
			rows, err := r.store.NoticeHistory(r.ctx, taskOne)
			must(t, err)
			if len(rows) != 1 || host.remaining != 0 || (checks > 0) != (i == 2) {
				t.Fatalf("unexpected stage, checks=%d notices=%d remaining=%d", checks, len(rows), host.remaining)
			}
			requireActionableBody(t, rows[0].Body, stage, "主控")
		})
	}
}

func TestActionableNoticeEvidenceLandingWorker(t *testing.T) {
	for _, tc := range []struct {
		name   string
		worker ports.WorkerResult
		want   string
	}{
		{"undisclosed", ports.WorkerResult{Reported: true, Status: ports.WorkerBlocked}, "未知"},
		{"installer", actionableWorker("permission", "protected installer change"), "授权对象未知"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newReviewRegression(t, nil, nil, retryOptIn)
			r.engine.Products = &landingNoticeFixture{Products: r.engine.Products, repair: true, remaining: 1}
			r.onWorker = func(ports.WorkerRequest) ports.WorkerResult { return tc.worker }
			r.run(t, "blocked", ports.ErrLandingRepairBlocked)
			rows, err := r.store.NoticeHistory(r.ctx, taskOne)
			must(t, err)
			if r.workerCalls != 1 || len(rows) != 1 || strings.Contains(rows[0].Body, "派发阶段") {
				t.Fatalf("repair execution lost: %d calls, %+v", r.workerCalls, rows)
			}
			requireActionableBody(t, rows[0].Body, "修复执行受阻", "阻塞回执", tc.want)
			s, c, auth := unifiedNoticeBoard(t, r.localFixture, nil, session)
			ctx := auth(r.ctx)
			route, err := s.Subscribe(ctx, c, "landing-worker", ports.NotificationRoute{Task: taskOne, Channel: ports.ChannelCodex, Target: session, Events: []ports.BoardNoticeKind{ports.BoardNoticeBlocked}})
			must(t, err)
			pending, err := s.Pending(ctx, c, route.ID)
			must(t, err)
			if len(pending) != 1 || strings.Contains(pending[0].Summary, "派发阶段") {
				t.Fatalf("wrong routed repair stage: %+v", pending)
			}
			requireActionableBody(t, pending[0].Summary, "修复执行受阻", tc.want)
		})
	}
}

func TestActionableNoticeEvidenceKnownBlocks(t *testing.T) {
	t.Run("recheck cannot cover new input", func(t *testing.T) {
		r := newReviewRegression(t, nil, nil)
		r.onCheck = func(ports.ExecRequest) int { return 1 }
		r.run(t, "blocked", "CHECKS_FAILED")
		key := ports.RequestKey("additional-material")
		_, err := r.store.AppendInput(r.ctx, r.prep.Task, "fixture", ports.OriginCLI, ports.InputAddRequest{
			Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: taskOne}, Key: &key}, Text: "PRIVATE_FIXTURE",
		})
		must(t, err)
		r.prepareRecheck(t)
		r.onCheck = func(ports.ExecRequest) int { return 0 }
		r.run(t, "blocked", ports.ErrInputPending)
		rows, err := r.store.NoticeHistory(r.ctx, taskOne)
		must(t, err)
		for _, n := range rows {
			if strings.Contains(n.Body, string(r.prep.RunID)) {
				requireActionableBody(t, n.Body, "未覆盖的输入", "重新验证", "主控")
				return
			}
		}
		t.Fatal("missing prompt for uncovered input")
	})
	for _, tc := range []struct {
		action ports.PolicyAction
		want   string
	}{
		{ports.PolicyHostCheck, "宿主检查"},
		{ports.PolicyGitPublication, "发布"},
	} {
		t.Run(string(tc.action), func(t *testing.T) {
			r := newPanelReviewRegression(t, nil, nil, true, false)
			policy, err := contract.ParseActionPolicy(ports.JSONDocument(fmt.Sprintf(`{"version":1,"actions":{"%s":"DENY"}}`, tc.action)))
			must(t, err)
			r.engine.ActionPolicy = policy
			r.run(t, "blocked", ports.ErrForbidden)
			rows, err := r.store.NoticeHistory(r.ctx, taskOne)
			must(t, err)
			if len(rows) != 1 {
				t.Fatalf("wrong policy notices: %+v", rows)
			}
			requireActionableBody(t, rows[0].Body, tc.want, "授权策略限制", "主控")
		})
	}
	t.Run("review mutation", func(t *testing.T) {
		r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "codex"}}, nil)
		r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
			must(t, os.WriteFile(filepath.Join(req.Worktree, "unexpected.txt"), nil, 0600))
			return regressionVerdict("approve")
		}
		r.run(t, "blocked", "MUTATION_VIOLATION")
		rows, err := r.store.NoticeHistory(r.ctx, taskOne)
		must(t, err)
		if len(rows) != 1 {
			t.Fatalf("missing mutation notice: %+v", rows)
		}
		requireActionableBody(t, rows[0].Body, "审阅期间", "指纹发生变化", "违规变更", "主控")
	})
}

func TestActionableNoticeEvidenceMemberMutation(t *testing.T) {
	g := newGitWorkflowFixture(t, []workflowNode{{name: "verify"}}, false, regressionGroup(false))
	g.executor.Proof = g.store
	g.executor.Packages = verification.Packages{Git: g.repository, Exec: platform.Executor{}, Env: []string{}}
	g.executor.Reviewers = map[ports.ProviderKind]ports.ReviewAdapter{
		ports.ProviderCodex: fixtureReviewFunc(func(req ports.ReviewRequest) ports.ReviewResult {
			must(t, os.WriteFile(filepath.Join(req.Worktree, "unexpected.txt"), nil, 0600))
			return regressionVerdict("approve")
		}),
	}
	g.tick(t)
	g.finish(t, "verify")
	g.tick(t)
	g.finish(t, parent.Final)
	p := g.tick(t)
	outbox := sqlite.LocalOutbox{Local: g.store, Parents: g.authority}
	must(t, outbox.SampleParentException(g.ctx, p.Final.Task.ID))
	pending, err := outbox.Pending(g.ctx)
	must(t, err)
	if len(pending) != 1 {
		t.Fatalf("status=%s checkpoint=%s notices=%+v", p.Status, p.Final.Document, pending)
	}
	requireActionableBody(t, pending[0].Body, "审阅期间", "指纹发生变化", "违规变更", "父任务", "主控")
	g.queries.Auth = host.LocalTrust{Parents: g.authority, Rows: g.store, Repos: g.queries.Repos}
	s, c, login := unifiedNoticeBoard(t, g.localFixture, g.authority, session)
	ctx := login(g.ctx)
	sub, err := s.Subscribe(ctx, c, "member-mutation", ports.NotificationRoute{Root: g.parentID, Task: p.Final.Task.ID, Channel: ports.ChannelCodex, Target: session, Events: []ports.BoardNoticeKind{ports.BoardNoticeBlocked}})
	must(t, err)
	routed, err := s.Pending(ctx, c, sub.ID)
	must(t, err)
	if len(routed) != 1 || routed[0].Reason != "MUTATION_VIOLATION" {
		t.Fatalf("missing scoped mutation: %+v", routed)
	}
	requireActionableBody(t, routed[0].Summary, "审阅期间", "指纹发生变化", "违规变更", "主控")
}

func manualNoticeContract(c map[string]any) {
	c["acceptance"] = []map[string]any{
		{"id": "probe", "kind": "command", "description": "fixture", "checks": [][]string{{"go", "test", "./..."}}},
		{"id": "manual", "kind": "manual", "description": "PRIVATE_FIXTURE"},
	}
}

func TestActionableNoticeEvidenceAcceptanceRoutes(t *testing.T) {
	t.Setenv("ATO_INTEGRATION_GIT", "1")
	for _, tc := range []struct {
		name             string
		member, commands bool
	}{
		{"manual", false, false}, {"member manual", true, false}, {"command", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var f *localFixture
			var parents *sqlite.Parents
			root, task := taskOne, taskOne
			if tc.member {
				g := newGitWorkflowFixture(t, []workflowNode{{name: "verify", manual: true}}, false)
				g.queries.Auth = host.LocalTrust{Parents: g.authority, Rows: g.store, Repos: g.queries.Repos}
				g.tick(t)
				g.finish(t, "verify")
				task = g.tick(t).Children[0].Task.ID
				f, parents, root = g.localFixture, g.authority, g.parentID
			} else {
				r := newReviewRegression(t, nil, nil, func(c map[string]any) {
					manualNoticeContract(c)
					if !tc.commands {
						c["acceptance"] = c["acceptance"].([]map[string]any)[1:]
					}
				})
				r.run(t, "completed", "")
				f = r.localFixture
			}
			s, c, login := unifiedNoticeBoard(t, f, parents, session)
			ctx := login(f.ctx)
			route, err := s.Subscribe(ctx, c, "acceptance-receipt", ports.NotificationRoute{Root: root, Task: task, Channel: ports.ChannelCodex, Target: session, Events: []ports.BoardNoticeKind{ports.BoardNoticeAcceptance}})
			must(t, err)
			check := func(where, body string) {
				t.Helper()
				if !strings.Contains(body, "人工验收") || strings.Contains(body, "宿主检查通过") != tc.commands {
					t.Fatalf("%s: %q", where, body)
				}
			}
			pending, err := s.Pending(ctx, c, route.ID)
			must(t, err)
			if len(pending) != 1 {
				t.Fatalf("missing acceptance: %+v", pending)
			}
			check("pending", pending[0].Summary)
			row, err := s.Receipt(ctx, c, route.ID, pending[0].ID)
			must(t, err)
			check("receipt", row.Summary)
			sender := &actionableSender{unifiedNoticeQueue: &unifiedNoticeQueue{targets: map[string]bool{session: true}}}
			must(t, observer.DeliverBoardCodex(ctx, s, c, login, sender))
			if len(sender.bodies) != 1 {
				t.Fatalf("missing Codex send: %v", sender.bodies)
			}
			check("Codex", sender.bodies[0])
		})
	}
}

func TestActionableNoticeEvidenceDamagedSummary(t *testing.T) {
	r := newReviewRegression(t, nil, nil)
	r.onWorker = func(ports.WorkerRequest) ports.WorkerResult {
		return actionableWorker("missing_evidence", "PostgreSQL reproduction required")
	}
	r.run(t, "blocked", "WORKER_BLOCKED")
	s, c, login := unifiedNoticeBoard(t, r.localFixture, nil, session)
	ctx := login(r.ctx)
	route, err := s.Subscribe(ctx, c, "damaged-summary", ports.NotificationRoute{Task: taskOne, Channel: ports.ChannelCodex, Target: session, Events: []ports.BoardNoticeKind{ports.BoardNoticeBlocked}})
	must(t, err)
	list, err := s.Pending(ctx, c, route.ID)
	must(t, err)
	if len(list) != 1 {
		t.Fatalf("missing live notice %+v", list)
	}
	id := list[0].ID
	breakSummary := func() {
		fixtureSQL(t, r.localFixture, `UPDATE notification_outbox SET event=json_set(event,'$.summary',json_object('private','PRIVATE_FIXTURE')) WHERE id=?`, id)
	}
	breakSummary()
	saved, err := s.Store.BoardNotice(ctx, route.ID, id)
	must(t, err)
	if saved.ID != id || saved.TaskID != taskOne || saved.Summary != "" || !saved.InvalidSummary {
		t.Fatalf("damaged row affected binding: %+v", saved)
	}
	list, err = s.Pending(ctx, c, route.ID)
	must(t, err)
	if len(list) != 1 || list[0].ID != id || list[0].InvalidSummary {
		t.Fatalf("projection was not rebuilt: %+v", list)
	}
	requireActionableBody(t, list[0].Summary, "缺少验证证据", "缺失回执未知")
	begin, err := s.Begin(ctx, c, route.Channel, route.ID, id)
	must(t, err)
	requireActionableBody(t, begin.Summary, "缺少验证证据", "缺失回执未知")
	breakSummary()
	_, err = s.VerifyAttempt(ctx, c, route.Channel, route.ID, id, begin.Attempt)
	requireCode(t, err, ports.ErrStaleRequest)
	_, err = s.Confirm(ctx, c, route.Channel, route.ID, id, "claim-"+strings.Repeat("a", 32), observerFixtureReceipt)
	requireCode(t, err, ports.ErrRequestConflict)
	for range 2 {
		done, err := s.Confirm(ctx, c, route.Channel, route.ID, id, begin.Attempt, observerFixtureReceipt)
		must(t, err)
		if done.State != ports.BoardNoticeSent || done.Receipt != observerFixtureReceipt {
			t.Fatalf("confirmation lost: %+v", done)
		}
	}
	breakSummary()
	page, err := s.Receipts(ctx, c, route.ID, ports.BoardNoticeSent, "")
	must(t, err)
	if len(page.Deliveries) != 1 || page.Deliveries[0].ID != id || page.Deliveries[0].Summary != "" || page.Deliveries[0].Attempt != begin.Attempt {
		t.Fatalf("unreadable history: %+v", page)
	}
}

func TestActionableNoticeEvidenceRecheck(t *testing.T) {
	r := newReviewRegression(t, nil, nil, manualNoticeContract)
	prior := r.run(t, "completed", "")
	r.prepareRecheck(t)
	row := r.run(t, "completed", "")
	if prior.Product == nil || row.Product == nil || prior.Product.ID != row.Product.ID || row.Product.Run.RunID != r.prep.RunID {
		t.Fatalf("recheck not bound to the same product")
	}
	history, err := r.store.NoticeHistory(r.ctx, taskOne)
	must(t, err)
	if len(history) != 2 {
		t.Fatalf("manual prompts across recheck: %+v", history)
	}
	for _, n := range history {
		if strings.Contains(n.Body, string(r.prep.RunID)) {
			requireActionableBody(t, n.Body, "宿主检查通过", "待人工验收")
			return
		}
	}
	t.Fatal("the recheck did not use its own receipt")
}

func TestActionableNoticeEvidencePushAcceptance(t *testing.T) {
	t.Setenv("ATO_INTEGRATION_GIT", "1")
	r := newPanelReviewRegression(t, nil, nil, true, false, func(c map[string]any) {
		retryOptIn(c)
		manualNoticeContract(c)
		c["push_on_completion"] = true
	})
	git := fixtureGit(t, r.localFixture)
	git(r.repo.Root, "branch", "-M", "main")
	localRemote := filepath.Join(r.root, "receiver.git")
	git(r.root, "clone", "--bare", "--", r.repo.Root, localRemote)
	git(r.repo.Root, "remote", "add", "origin", localRemote)
	row := r.run(t, "completed", "")
	if row.HostGit == nil || row.HostGit.Landing == nil || row.HostGit.Landing.Push != "pushed" {
		t.Fatal("missing local synthetic landing receipt")
	}
	history, err := r.store.NoticeHistory(r.ctx, taskOne)
	must(t, err)
	if len(history) != 1 {
		t.Fatalf("missing push completion: %+v", history)
	}
	requireActionableBody(t, history[0].Body, "宿主检查通过", "待人工验收")
}

func TestActionableNoticeEvidencePublishedAcceptance(t *testing.T) {
	t.Setenv("ATO_INTEGRATION_GIT", "1")
	r := newPanelReviewRegression(t, nil, nil, true, false, manualNoticeContract)
	r.run(t, "completed", "")
	rows, err := r.store.NoticeHistory(r.ctx, taskOne)
	must(t, err)
	if len(rows) != 1 || rows[0].Kind != ports.NoticeCompletion {
		t.Fatalf("publication notices: %+v", rows)
	}
	requireActionableBody(t, rows[0].Body, "宿主检查通过", "待人工验收")
}

func TestActionableNoticeOutcomesPublicationCheckSource(t *testing.T) {
	requireGitIntegration(t)
	r := newPanelReviewRegression(t, nil, nil, true, false, manualNoticeContract)
	base := r.engine.Products
	r.engine.Products = retryPublicationFault{Products: base, beforePrepare: func(ports.Worktree) error {
		return contract.Error(ports.ErrHostGitFailed, nil)
	}}
	requireCode(t, r.engine.Execute(r.ctx, r.prep), ports.ErrHostGitFailed)
	verified := r.prep.RunID
	retryPrepareKind(t, r, ports.RunHostGit)
	caller := auth.LocalCaller()
	req := ports.StatusRequest{Target: ports.TaskTarget{TaskID: taskOne}}
	check := func(reason ports.ErrorCode, bound bool) {
		t.Helper()
		view, err := r.queries.Status(r.ctx, caller, req)
		must(t, err)
		if view.Task.State != "blocked" || view.Task.Blocker == nil || *view.Task.Blocker != reason || view.Run == nil ||
			view.Run.Kind != ports.RunHostGit || view.Run.Binding.RunID != r.prep.RunID || view.AcceptanceOccurrence != nil {
			t.Fatalf("retry reason=%v want=%s, phase=%s run=%+v", view.Task.Blocker, reason, view.Task.State, view.Run)
		}
		if len(view.Criteria) != 2 {
			t.Fatalf("missing status criteria: %+v", view.Criteria)
		}
		for _, c := range view.Criteria {
			if c.Criterion.Kind == ports.CommandCriterion && bound {
				if c.State != "passed" || c.Source == nil || c.Source.Event == nil ||
					!ports.Equal(c.Source.Binding.RunID, &verified) || !ports.Equal(c.Source.Event.RunID, &verified) {
					t.Fatalf("%s lost the original command source: %+v", reason, c)
				}
			} else if c.State == "passed" {
				t.Fatalf("%s inherited ineligible evidence: %+v", reason, c)
			}
		}
		assertNoPublicationDecision(t, r, view)
	}
	check(ports.ErrHostFinalizationPending, true)
	// A failure before opening a candidate retains the pending publication.
	requireCode(t, r.engine.Execute(r.ctx, r.prep), ports.ErrHostGitFailed)
	check(ports.ErrHostFinalizationPending, true)
	retryPrepareKind(t, r, ports.RunHostGit)
	git := fixtureGit(t, r.localFixture)
	r.engine.Products = retryPublicationFault{Products: base, beforeCAS: func(c ports.GitCandidate) {
		tree := string(git(r.repo.Root, "rev-parse", string(c.Expected)+"^{tree}"))
		other := string(git(r.repo.Root, "commit-tree", tree, "-p", string(c.Expected), "-m", "synthetic competing ref"))
		git(r.repo.Root, "update-ref", c.Ref, other, string(c.Expected))
	}}
	r.run(t, "blocked", ports.ErrHostGitConflict)
	check(ports.ErrHostGitConflict, true)
	row, err := r.store.Task(r.ctx, taskOne)
	must(t, err)
	for _, update := range []string{
		"json_set(product_json,'$.host_finalization.verified_run_id',active_run_id)",
		"json_set(product_json,'$.host_finalization.product_id','product-'||lower(hex(zeroblob(32))))",
		"json_set(product_json,'$.host_finalization.run_id',json_extract(product_json,'$.run_id'))",
		"json_set(product_json,'$.checks_sha256',lower(hex(zeroblob(32))))",
	} {
		fixtureSQL(t, r.localFixture, "UPDATE tasks SET product_json="+update+" WHERE id=?", taskOne)
		check(ports.ErrHostGitConflict, false)
		fixtureSQL(t, r.localFixture, "UPDATE tasks SET product_json=? WHERE id=?", string(row.Product.Document), taskOne)
	}
	fixtureSQL(t, r.localFixture, "UPDATE events SET detail_json=json_set(detail_json,'$.dispatch_id',0) WHERE run_id=? AND kind='checks_finished'", verified)
	check(ports.ErrHostGitConflict, false)
}

func assertNoPublicationDecision(t *testing.T, r *reviewRegression, view ports.StatusView) {
	t.Helper()
	caller := auth.LocalCaller()
	pending, err := r.queries.PendingAcceptance(r.ctx, caller, ports.TaskTarget{TaskID: taskOne}, view)
	must(t, err)
	items, err := r.queries.ActionItems(r.ctx, caller, ports.ActionItemsRequest{})
	must(t, err)
	if pending != nil || view.AcceptanceOccurrence != nil || slices.ContainsFunc(items.Items, func(i ports.ActionItem) bool { return i.Type == ports.ActionAcceptance }) {
		t.Fatalf("unsettled or mismatched publication offered a decision: %+v %+v", pending, items.Items)
	}
}

func TestActionableNoticeOutcomesPublicationDecisionBinding(t *testing.T) {
	requireGitIntegration(t)
	r := newPanelReviewRegression(t, nil, nil, true, false, manualNoticeContract)
	base := r.engine.Products
	r.engine.Products = retryPublicationFault{Products: base, beforePrepare: func(ports.Worktree) error {
		return contract.Error(ports.ErrHostGitFailed, nil)
	}}
	requireCode(t, r.engine.Execute(r.ctx, r.prep), ports.ErrHostGitFailed)
	verified := r.prep.RunID
	r.engine.Products = base
	retryPrepareKind(t, r, ports.RunHostGit)
	row := r.run(t, "completed", "")
	r.app.Products, r.app.Locks = r.engine.Products, r.engine.Locks
	target := ports.TaskTarget{TaskID: taskOne}
	caller := auth.LocalCaller()
	binding := ports.AcceptanceBinding{RunID: r.prep.RunID, ProductID: row.Product.ID}
	req := ports.AcceptRequest{Mutation: ports.Mutation{Target: target}, Binding: &binding}
	status := func() ports.StatusView {
		t.Helper()
		view, err := r.queries.Status(r.ctx, caller, ports.StatusRequest{Target: target})
		must(t, err)
		return view
	}
	for _, tc := range []struct{ name, change string }{
		{"non-push wrong verification run", "json_set(product_json,'$.host_finalization.verified_run_id',active_run_id)"},
		{"legacy wrong product", "json_set(json_remove(product_json,'$.host_finalization.landing','$.host_finalization.send'),'$.host_finalization.product_id','product-'||lower(hex(zeroblob(32))))"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixtureSQL(t, r.localFixture, "UPDATE tasks SET product_json="+tc.change+" WHERE id=?", taskOne)
			t.Cleanup(func() {
				fixtureSQL(t, r.localFixture, "UPDATE tasks SET product_json=? WHERE id=?", string(row.Product.Document), taskOne)
			})
			o, err := r.store.ReadCompletionOutcome(r.ctx, ports.ExecutionBinding{TaskID: taskOne, RunID: &r.prep.RunID})
			must(t, err)
			if o.Manual != ports.NoticeStepUnverified || o.Commit == ports.NoticeStepPassed {
				t.Fatalf("unbound host receipt offered acceptance: %+v", o)
			}
			view := status()
			assertNoPublicationDecision(t, r, view)
			assertManualDecisionReads(t, r, ports.NoticeStepUnverified)
			for _, c := range view.Criteria {
				if c.State == "passed" {
					t.Fatalf("invalid binding reused check evidence: %+v", c)
				}
			}
			_, err = r.app.Accept(r.ctx, caller, req)
			requireCode(t, err, ports.ErrProductChanged)
			if current, err := r.store.Task(r.ctx, taskOne); err != nil || current.Acceptance != nil {
				t.Fatalf("invalid decision changed receipt: %+v %v", current.Acceptance, err)
			}
		})
	}
	fixtureSQL(t, r.localFixture, "UPDATE runs SET kind=? WHERE task_id=? AND id=?", ports.RunResume, taskOne, r.prep.RunID)
	assertNoPublicationDecision(t, r, status())
	assertManualDecisionReads(t, r, ports.NoticeStepUnverified)
	_, err := r.app.Accept(r.ctx, caller, req)
	requireCode(t, err, ports.ErrProductChanged)
	fixtureSQL(t, r.localFixture, "UPDATE runs SET kind=? WHERE task_id=? AND id=?", ports.RunHostGit, taskOne, r.prep.RunID)
	fixtureSQL(t, r.localFixture, "UPDATE tasks SET stop_requested=1 WHERE id=?", taskOne)
	assertNoPublicationDecision(t, r, status())
	if _, err = r.app.Accept(r.ctx, caller, req); err == nil {
		t.Fatal("stop allowed a new decision")
	}
	fixtureSQL(t, r.localFixture, "UPDATE tasks SET stop_requested=0 WHERE id=?", taskOne)
	binding.ProductID = ports.ProductID("product-" + strings.Repeat("a", 64))
	_, err = r.app.Accept(r.ctx, caller, req)
	requireCode(t, err, ports.ErrProductChanged)
	binding.ProductID, binding.RunID = row.Product.ID, verified
	_, err = r.app.Accept(r.ctx, caller, req)
	requireCode(t, err, ports.ErrProductChanged)
	binding.RunID = r.prep.RunID
	assertManualDecisionReads(t, r, ports.NoticeStepPending)
	_, err = r.app.Accept(r.ctx, caller, req)
	must(t, err)
	assertManualDecisionReads(t, r, ports.NoticeStepPassed)
	for _, c := range status().Criteria {
		expected := verified
		if c.Criterion.Kind == ports.ManualCriterion {
			expected = binding.RunID
		}
		if c.State != "passed" || c.Source == nil || !ports.Equal(c.Source.Binding.RunID, &expected) {
			t.Fatalf("wrong evidence for %s: %+v", c.Criterion.ID, c)
		}
	}
}

func TestActionableNoticeEvidencePublicationRetry(t *testing.T) {
	requireGitIntegration(t)
	r := newPanelReviewRegression(t, nil, nil, true, false, manualNoticeContract)
	base := r.engine.Products
	r.engine.Products = retryPublicationFault{Products: base, beforePrepare: func(ports.Worktree) error {
		return contract.Error(ports.ErrHostGitFailed, nil)
	}}
	r.onCheck = func(ports.ExecRequest) int {
		if r.workerCalls == 1 {
			return 1
		}
		return 0
	}
	requireCode(t, r.engine.Execute(r.ctx, r.prep), ports.ErrHostGitFailed)
	verified := r.prep.RunID
	r.engine.Products = base
	retryPrepareKind(t, r, ports.RunHostGit)
	row := r.run(t, "completed", "")
	if row.Product == nil || row.Product.Run.RunID != verified || r.workerCalls != 2 {
		t.Fatalf("publication lost the verifying run: %+v", row.Product)
	}
	history, err := r.store.NoticeHistory(r.ctx, taskOne)
	must(t, err)
	if len(history) != 1 {
		t.Fatalf("expected one manual prompt, got %d", len(history))
	}
	requireActionableBody(t, history[0].Body, "第 2 轮宿主检查通过", "待人工验收", string(r.prep.RunID))
	r.app.Products, r.app.Locks = r.engine.Products, r.engine.Locks
	caller := auth.LocalCaller()
	req := ports.StatusRequest{Target: ports.TaskTarget{TaskID: taskOne}}
	status := func() ports.StatusView {
		t.Helper()
		view, err := r.queries.Status(r.ctx, caller, req)
		must(t, err)
		return view
	}
	view := status()
	pending, err := r.queries.PendingAcceptance(r.ctx, caller, req.Target, view)
	must(t, err)
	items, err := r.queries.ActionItems(r.ctx, caller, ports.ActionItemsRequest{})
	must(t, err)
	if pending == nil || pending.Run != r.prep.RunID || pending.Product != row.Product.ID ||
		len(items.Items) != 1 || items.Items[0].Type != ports.ActionAcceptance || !ports.Equal(items.Items[0].RunID, &r.prep.RunID) ||
		items.Items[0].Occurrence == nil || items.Items[0].Occurrence.ID != pending.Occurrence {
		t.Fatalf("manual action did not bind the publication run: status=%+v items=%+v", pending, items.Items)
	}
	binding := ports.AcceptanceBinding{RunID: verified, ProductID: row.Product.ID}
	accept := ports.AcceptRequest{Mutation: ports.Mutation{Target: req.Target}, Binding: &binding}
	_, err = r.app.Accept(r.ctx, caller, accept)
	requireCode(t, err, ports.ErrProductChanged)
	binding.RunID = r.prep.RunID
	accept.OccurrenceID = pending.Occurrence
	_, err = r.app.Accept(r.ctx, caller, accept)
	must(t, err)
	view = status()
	for _, c := range view.Criteria {
		want := verified
		if c.Criterion.Kind == ports.ManualCriterion {
			want = r.prep.RunID
		}
		if c.State != "passed" || c.Source == nil || !ports.Equal(c.Source.Binding.RunID, &want) {
			t.Fatalf("status lost the evidence run for %s: %+v", c.Criterion.ID, c)
		}
	}
	items, err = r.queries.ActionItems(r.ctx, caller, ports.ActionItemsRequest{})
	must(t, err)
	pending, err = r.queries.PendingAcceptance(r.ctx, caller, req.Target, view)
	must(t, err)
	if pending != nil || len(items.Items) != 0 {
		t.Fatalf("recorded acceptance left a pending action: %+v %+v", pending, items.Items)
	}
}

func TestActionableNoticeEvidenceRecheckPublication(t *testing.T) {
	requireGitIntegration(t)
	for _, name := range []string{"commit", "push"} {
		t.Run(name, func(t *testing.T) {
			r := newPanelReviewRegression(t, nil, nil, true, false, manualNoticeContract, func(c map[string]any) {
				c["push_on_completion"] = name == "push"
			})
			if name == "push" {
				git := fixtureGit(t, r.localFixture)
				git(r.repo.Root, "branch", "-M", "main")
				remote := filepath.Join(r.root, "receiver.git")
				git(r.root, "clone", "--bare", "--", r.repo.Root, remote)
				git(r.repo.Root, "remote", "add", "origin", remote)
			}
			write := r.onWorker
			r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
				result := write(req)
				result.Status = ports.WorkerBlocked
				return result
			}
			r.run(t, "blocked", "WORKER_BLOCKED")
			initial := r.prep.RunID
			r.prepareRecheck(t)
			row := r.run(t, "completed", "")
			if row.Product == nil || row.Product.Run.RunID != r.prep.RunID ||
				row.HostGit == nil || row.HostGit.State != ports.EffectApplied || r.workerCalls != 1 {
				t.Fatal("publication lost the recheck receipt")
			}
			if name == "push" && (row.HostGit.Landing == nil || row.HostGit.Landing.Push != "pushed") {
				t.Fatal("missing synthetic push receipt")
			}
			prior, err := r.store.CurrentChecks(r.ctx, taskOne, &initial)
			must(t, err)
			fresh, err := r.store.CurrentChecks(r.ctx, taskOne, &r.prep.RunID)
			must(t, err)
			if len(prior) != 0 || len(fresh) != 1 || fresh[0].State != "passed" {
				t.Fatal("expected check proof from the recheck alone")
			}
			rows, err := r.store.NoticeHistory(r.ctx, taskOne)
			must(t, err)
			for _, n := range rows {
				if n.Kind == ports.NoticeCompletion {
					requireActionableBody(t, n.Body, "第 1 轮宿主检查通过", "待人工验收", string(r.prep.RunID))
					return
				}
			}
			t.Fatal("missing manual decision after recheck")
		})
	}
}

func TestActionableNoticeEvidenceRepeatedStages(t *testing.T) {
	for _, tc := range []struct{ phase, want string }{
		{"execution_failure", "执行反复失败"},
		{"guardrail", "保护规则"},
		{"checks", "检查反复失败"},
		{"review_blocker", "审阅阻塞项"},
	} {
		t.Run(tc.phase, func(t *testing.T) {
			var rules, review map[string]any
			if tc.phase == "guardrail" {
				rules = map[string]any{"protected_paths": []string{"app.py"}}
			}
			if tc.phase == "review_blocker" {
				review = map[string]any{"agent": map[string]any{"kind": "codex"}, "max_review_rounds": 4}
			}
			r := newReviewRegression(t, review, rules, func(c map[string]any) {
				c["max_attempts"], c["max_no_progress_rounds"] = 4, 1
			})
			if tc.phase == "review_blocker" {
				r.onReview = func(ports.ReviewRequest) ports.ReviewResult {
					return regressionVerdict("request_changes", regressionFinding("R1"))
				}
			} else {
				r.onCheck = func(ports.ExecRequest) int { return 1 }
				r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
					if tc.phase == "execution_failure" {
						return ports.WorkerResult{Reported: true, Status: ports.WorkerFailed, Summary: "PRIVATE_FIXTURE", Blocker: "FIXTURE_FAILURE"}
					}
					if tc.phase == "guardrail" {
						must(t, os.WriteFile(filepath.Join(req.Worktree, "app.py"), []byte("different"), 0600))
					}
					return ports.WorkerResult{Reported: true, Status: ports.WorkerCompleted}
				}
			}
			r.run(t, "blocked", "REPEATED_NO_PROGRESS")
			n, err := r.store.NoticeHistory(r.ctx, taskOne)
			must(t, err)
			if len(n) != 1 {
				t.Fatalf("unexpected history: %+v", n)
			}
			requireActionableBody(t, n[0].Body, tc.want, "主控", "重试")
			if strings.Contains(n[0].Body, "app.py") || strings.Contains(n[0].Body, "Wrong branch") {
				t.Fatal("repeated item leaked")
			}
		})
	}
}

func TestActionableNoticeEvidenceParentInput(t *testing.T) {
	t.Setenv("ATO_INTEGRATION_GIT", "1")
	g := newGitWorkflowFixture(t, []workflowNode{{name: "verify"}}, false)
	g.executor.Workers[ports.ProviderCodex] = workflowFixtureWorker(func(context.Context, ports.WorkerRequest) (ports.WorkerResult, error) {
		return ports.WorkerResult{Reported: true, Status: ports.WorkerNeedsInput, Summary: "May I modify the installer?", Blocker: "PRIVATE_FIXTURE"}, nil
	})
	g.tick(t)
	launch := g.launch(t, "verify")
	g.finish(t, "verify")
	g.tick(t)
	outbox := sqlite.LocalOutbox{Local: g.store, Parents: g.authority}
	must(t, outbox.SampleParentException(g.ctx, launch.Task.ID))
	must(t, outbox.SampleParentException(g.ctx, launch.Task.ID))
	rows, err := outbox.Pending(g.ctx)
	must(t, err)
	if len(rows) != 1 || rows[0].Kind != ports.NoticeParentInput {
		t.Fatalf("missing current question: %+v", rows)
	}
	requireActionableBody(t, rows[0].Body, "等待人工确认", "问题对象待核实", "答复", "父任务")
	claim, err := outbox.Claim(g.ctx, rows[0])
	must(t, err)
	if claim == nil {
		t.Fatal("unclaimed clarification")
	}
	state := "open"
	questions, err := g.store.Questions(g.ctx, &launch.Task.ID, &state)
	must(t, err)
	if len(questions) != 1 {
		t.Fatalf("pending questions: %+v", questions)
	}
	_, err = g.store.RecordAnswer(g.ctx, launch.Task.ID, ports.AnswerRequest{QuestionID: questions[0].ID, Answer: "keep current scope"})
	must(t, err)
	intent, err := outbox.Begin(g.ctx, *claim, nil)
	must(t, err)
	if intent != nil {
		t.Fatal("answered member question entered send intent")
	}
	must(t, outbox.SampleParentException(g.ctx, launch.Task.ID))
	pending, err := outbox.Pending(g.ctx)
	must(t, err)
	if len(pending) != 0 {
		t.Fatalf("answered question returned on sampling: %+v", pending)
	}
}
