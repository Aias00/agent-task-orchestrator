package integrationtests

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/notice"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

func TestActionableNoticeFollowThroughLocalParent(t *testing.T) {
	g := newGitWorkflowFixture(t, []workflowNode{{name: "verify"}}, false)
	complete := g.executor.Workers[ports.ProviderCodex]
	g.executor.Workers[ports.ProviderCodex] = workflowFixtureWorker(func(context.Context, ports.WorkerRequest) (ports.WorkerResult, error) {
		return actionableWorker("missing_evidence", "synthetic receipt absent"), nil
	})
	g.tick(t)
	a := g.launch(t, "verify")
	g.finish(t, "verify")
	p := g.tick(t)
	ctx, member := g.ctx, p.Children[0]
	outbox := sqlite.LocalOutbox{Local: g.store, Parents: g.authority}
	must(t, outbox.SampleParentException(ctx, member.Task.ID))
	pending, err := outbox.Pending(ctx)
	must(t, err)
	i := slices.IndexFunc(pending, func(n ports.Notification) bool { return n.Kind == ports.NoticeParentBlocked })
	if i < 0 {
		t.Fatal("no initial exception")
	}
	claim, err := outbox.Claim(ctx, pending[i])
	must(t, err)
	if claim == nil {
		t.Fatal("no initial claim")
	}
	attempt, err := outbox.Begin(ctx, *claim, nil)
	must(t, err)
	if attempt == nil {
		t.Fatal("no initial intent")
	}
	queue := &unifiedNoticeQueue{targets: map[string]bool{session: true}}
	delivery, err := queue.Send(ctx, *attempt)
	must(t, err)
	sent, err := outbox.Finish(ctx, *attempt, *delivery)
	must(t, err)
	if !sent {
		t.Fatal("initial intent did not settle")
	}

	authority, err := sqlite.OpenParents(ctx, g.path, contract.Codec{}, false)
	must(t, err)
	defer authority.Close()
	current := func(run ports.RunID, state ports.FollowThroughState) ports.NoticeFollowThrough {
		t.Helper()
		rows, err := authority.ReadParentFollowThrough(ctx, g.parentID, p.Task.Owner)
		must(t, err)
		for _, row := range rows {
			if row.Current && ports.Equal(row.RunID, &run) && row.State == state {
				return row
			}
		}
		t.Fatalf("current %s/%s missing: %+v", run, state, rows)
		return ports.NoticeFollowThrough{}
	}
	initial := current(a.RunID, ports.FollowPending)
	if initial.Delivery == nil || initial.Delivery.State != ports.NoticeSent || initial.ClaimedAt != nil {
		t.Fatalf("delivery confused with take-over: %+v", initial)
	}
	box := record.ParentOutbox{Store: authority}
	remind := func(want string) ports.NoticeClaim {
		t.Helper()
		for range 2 {
			must(t, authority.SampleParentFollowThrough(ctx, g.parentID, time.Nanosecond))
		}
		rows, err := box.Pending(ctx)
		must(t, err)
		for _, n := range rows {
			if n.Kind == ports.NoticeParentFollowUp && strings.Contains(n.DedupeKey, ":"+want) {
				c, err := box.Claim(ctx, n)
				must(t, err)
				if c != nil {
					return *c
				}
			}
		}
		t.Fatalf("missing %s reminder: %+v", want, rows)
		return ports.NoticeClaim{}
	}
	unclaimed := remind("unclaimed")
	n, err := box.Begin(ctx, unclaimed, nil)
	must(t, err)
	if n == nil {
		t.Fatal("unclaimed reminder never reached send intent")
	}
	req := ports.ReceiptAckRequest{ParentID: g.parentID, Key: "fixture-take-over",
		FollowThrough: &ports.FollowThroughReceipt{Action: ports.FollowTakeover, Occurrence: initial.ID}}
	first, err := authority.AcknowledgeReceipt(ctx, p.Task.Owner, req)
	must(t, err)
	reopened, err := sqlite.OpenParents(ctx, g.path, contract.Codec{}, false)
	must(t, err)
	defer reopened.Close()
	second, err := reopened.AcknowledgeReceipt(ctx, p.Task.Owner, req)
	must(t, err)
	if first.FollowThrough == nil || second.FollowThrough == nil ||
		!first.FollowThrough.ClaimedAt.Equal(*second.FollowThrough.ClaimedAt) {
		t.Fatal("replayed takeover moved the escalation clock")
	}
	beforeDiagnosis := remind("no_progress")
	diagnose := req
	diagnose.Key = "fixture-diagnosis"
	diagnose.FollowThrough = &ports.FollowThroughReceipt{Action: ports.FollowDiagnose, Occurrence: initial.ID}
	progress, err := authority.AcknowledgeReceipt(ctx, p.Task.Owner, diagnose)
	must(t, err)
	if progress.FollowThrough == nil || progress.FollowThrough.State != ports.FollowDiagnosing || progress.FollowThrough.ProgressAt == nil {
		t.Fatalf("no matching diagnosis receipt: %+v", progress)
	}
	if stale, err := box.Begin(ctx, beforeDiagnosis, nil); err != nil || stale != nil {
		t.Fatalf("new diagnosis failed to stop the old escalation: %+v %v", stale, err)
	}
	stalled := remind("no_progress")
	must(t, g.engine.ControlLocal(ctx, g.parentID, parent.Control{Kind: ports.CommandResume, Fence: ports.ParentFence{ChildName: "verify"}}))
	g.tick(t)
	b := g.launch(t, "verify")
	_, err = authority.AcknowledgeReceipt(ctx, p.Task.Owner, req)
	requireCode(t, err, ports.ErrStaleRequest)
	if stale, err := box.Begin(ctx, stalled, nil); err != nil || stale != nil {
		t.Fatalf("old reminder crossed Begin during the new run: %+v %v", stale, err)
	}
	late, err := queue.Send(ctx, *n)
	must(t, err)
	for range 2 {
		ok, err := box.Finish(ctx, *n, *late)
		must(t, err)
		if !ok {
			t.Fatal("late delivery receipt was lost")
		}
	}
	rows, err := authority.ReadParentFollowThrough(ctx, g.parentID, p.Task.Owner)
	must(t, err)
	if len(rows) != 1 || rows[0].ID != initial.ID || rows[0].Current || rows[0].State != ports.FollowSuperseded {
		t.Fatalf("old delivery reopened the blocker or resolved the running task: %+v", rows)
	}
	g.finish(t, "verify")
	g.tick(t)
	if next := current(b.RunID, ports.FollowPending); next.ID == initial.ID || next.ClaimedAt != nil {
		t.Fatalf("new occurrence inherited handling: %+v", next)
	}
	g.executor.Workers[ports.ProviderCodex] = complete
	must(t, g.engine.ControlLocal(ctx, g.parentID, parent.Control{Kind: ports.CommandResume, Fence: ports.ParentFence{ChildName: "verify"}}))
	g.tick(t)
	g.finish(t, "verify")
	g.tick(t)
	rows, err = authority.ReadParentFollowThrough(ctx, g.parentID, p.Task.Owner)
	must(t, err)
	if len(rows) != 1 || rows[0].State != ports.FollowResolved || rows[0].Current || rows[0].Resolution == nil {
		t.Fatalf("verified replacement did not resolve historical work: %+v", rows)
	}
}

func TestActionableNoticeFollowThroughRuntime(t *testing.T) {
	for _, tc := range []struct {
		name, phase, effect, outcome, recovery string
		reason                                 ports.ErrorCode
		calls                                  int
	}{
		{"recovered", "pre_execution", "none", "completed", "resolved", "", 2},
		{"exhausted", "pre_execution", "none", "blocked", "exhausted", "TEMPORARY", 2},
		{"uncertain", "submitted", "unknown", "blocked", "", ports.ErrExecutionUnknown, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newReviewRegression(t, nil, nil)
			r.onWorker = func(ports.WorkerRequest) ports.WorkerResult {
				if tc.name == "recovered" && r.workerCalls == 2 {
					row, active, err := r.store.WatchdogTarget(r.ctx, taskOne)
					must(t, err)
					status, err := r.store.ReadNoticeFollowThrough(r.ctx, row, &active.Binding.RunID)
					must(t, err)
					if len(status) != 1 || status[0].State != ports.FollowRecovering || status[0].Recovery.Event <= 0 {
						t.Fatalf("missing in-run recovery receipt: %+v", status)
					}
					return ports.WorkerResult{Reported: true, Status: ports.WorkerCompleted}
				}
				raw, err := contract.Encode(map[string]any{"failure": map[string]any{
					"source": "fixture", "code": "TEMPORARY", "category": "network",
					"phase": tc.phase, "execution": tc.effect, "side_effects": tc.effect,
				}})
				must(t, err)
				return ports.WorkerResult{Status: ports.WorkerFailed, Metadata: raw}
			}
			r.run(t, ports.TaskState(tc.outcome), tc.reason)
			run, err := r.store.Run(r.ctx, r.prep.RunID)
			must(t, err)
			got := ""
			if receipt := notice.TransportRecovery(&run); receipt != nil {
				got = receipt.State
			}
			if got != tc.recovery || r.workerCalls != tc.calls {
				t.Fatalf("recovery=%s, dispatch count=%d, want %s/%d", got, r.workerCalls, tc.recovery, tc.calls)
			}
			if tc.outcome == "blocked" {
				current, err := r.queries.Status(r.ctx, auth.LocalCaller(), ports.StatusRequest{Target: ports.TaskTarget{TaskID: taskOne}})
				must(t, err)
				if len(current.FollowThrough) != 1 || current.FollowThrough[0].State != ports.FollowPending {
					t.Fatalf("failure without a route lost its visible action: %+v", current.FollowThrough)
				}
				f := current.FollowThrough[0]
				page, err := r.queries.ActionItems(r.ctx, auth.LocalCaller(), ports.ActionItemsRequest{})
				must(t, err)
				if !slices.ContainsFunc(page.Items, func(item ports.ActionItem) bool {
					return item.FollowThrough != nil && item.FollowThrough.ID == f.ID &&
						(item.Type == ports.ActionNoticeFollowThrough || item.Type == ports.ActionReconciliation)
				}) {
					t.Fatalf("fallback inbox omitted the controller action: %+v", page)
				}
				result := r.gw.Call(r.ctx, auth.LocalCaller(), ports.OpReceiptAck, map[string]any{
					"task_id": string(taskOne), "request_id": "fixture-ack", "follow_through": "claim", "occurrence_id": f.ID,
				})
				if !result.OK {
					t.Fatalf("gateway acknowledgement failed: %+v", result.Error)
				}
				ack := decode[ports.ConsumerPosition](t, result.Data)
				if ack.FollowThrough == nil || ack.FollowThrough.State != ports.FollowClaimed || r.workerCalls != tc.calls {
					t.Fatalf("claim failed to record handling without dispatch: %+v", ack)
				}
			}
		})
	}
}

func TestActionableNoticeFollowThroughParentDecisions(t *testing.T) {
	for _, name := range []string{"question_sent", "acceptance_unknown", "acceptance_sent"} {
		t.Run(name, func(t *testing.T) {
			manual := name != "question_sent"
			g := newGitWorkflowFixture(t, []workflowNode{{name: "verify", manual: manual}}, false)
			if !manual {
				g.executor.Workers[ports.ProviderCodex] = workflowFixtureWorker(func(context.Context, ports.WorkerRequest) (ports.WorkerResult, error) {
					return ports.WorkerResult{Reported: true, Status: ports.WorkerNeedsInput, Summary: "synthetic question"}, nil
				})
			}
			g.tick(t)
			launch := g.launch(t, "verify")
			g.finish(t, "verify")
			p := g.tick(t)
			box := sqlite.LocalOutbox{Local: g.store, Parents: g.authority}
			must(t, box.SampleParentException(g.ctx, launch.Task.ID))
			pending, err := box.Pending(g.ctx)
			must(t, err)
			i := slices.IndexFunc(pending, func(n ports.Notification) bool { return n.Kind == ports.NoticeParentInput })
			if i < 0 {
				t.Fatalf("missing decision delivery: %+v", pending)
			}
			claim, err := box.Claim(g.ctx, pending[i])
			must(t, err)
			if claim == nil {
				t.Fatal("missing decision claim")
			}
			intent, err := box.Begin(g.ctx, *claim, nil)
			must(t, err)
			if intent == nil {
				t.Fatal("missing decision send intent")
			}
			state := ports.NoticeUnknown
			if name != "acceptance_unknown" {
				ok, err := box.Finish(g.ctx, *intent, ports.QueueReceipt{
					AttemptID: intent.AttemptID, Binding: intent.Binding, Target: session, MessageID: observerFixtureReceipt,
				})
				must(t, err)
				if !ok {
					t.Fatal("lost decision delivery receipt")
				}
				state = ports.NoticeSent
			}
			// Expire only the parent observation. The member's question and
			// the delivery ledger still describe the current run.
			db := openSQLite(t, sqlite.ParentPath(g.path))
			defer db.Close()
			_, err = db.ExecContext(g.ctx, `UPDATE workflows SET state_json=json_set(state_json,
				'$.nodes.verify.action_items.observed_at',?) WHERE id=?`,
				time.Now().Add(-2*ports.ActionObservationTTL).UTC().Format(time.RFC3339), g.parentID)
			must(t, err)
			read := func() ports.NoticeFollowThrough {
				t.Helper()
				rows, err := g.authority.ReadParentFollowThrough(g.ctx, g.parentID, p.Task.Owner)
				must(t, err)
				if len(rows) != 1 || !rows[0].Current || !ports.Equal(rows[0].RunID, &launch.RunID) {
					t.Fatalf("missing current member handling: %+v", rows)
				}
				return rows[0]
			}
			waiting := read()
			if waiting.State != ports.FollowWaiting || waiting.Responsible != ports.ResponsibleHuman ||
				waiting.Delivery == nil || waiting.Delivery.State != state || waiting.ClaimedAt != nil {
				t.Fatalf("decision and delivery are independent: %+v", waiting)
			}
			ack := ports.ReceiptAckRequest{ParentID: g.parentID, Key: "fixture-waiting",
				FollowThrough: &ports.FollowThroughReceipt{Action: ports.FollowTakeover, Occurrence: waiting.ID}}
			_, err = g.authority.AcknowledgeReceipt(g.ctx, p.Task.Owner, ack)
			requireCode(t, err, ports.ErrStaleRequest)
			must(t, g.authority.SampleParentFollowThrough(g.ctx, g.parentID, time.Nanosecond))
			pending, err = g.authority.PendingParentNotices(g.ctx)
			must(t, err)
			if slices.ContainsFunc(pending, func(n ports.Notification) bool { return n.Kind == ports.NoticeParentFollowUp }) {
				t.Fatalf("blocked on a human decision but generated follow-up: %+v", pending)
			}
			if manual {
				member := p.Children[0]
				must(t, g.engine.ControlLocal(g.ctx, g.parentID, parent.Control{Kind: ports.CommandAccept, Actor: "fixture",
					Fence: ports.ParentFence{ChildName: member.Task.ChildName},
					Note:  []byte("inspected synthetic acceptance artifact"),
					Acceptance: &ports.AcceptanceBinding{ProductID: member.Artifact.ProductID, RunID: *member.RunID,
						Generation: member.Generation, InputSHA256: member.Manifest.Digest}}))
				rows, err := g.authority.ReadParentFollowThrough(g.ctx, g.parentID, p.Task.Owner)
				must(t, err)
				if slices.ContainsFunc(rows, func(f ports.NoticeFollowThrough) bool { return f.Current && f.ID == waiting.ID }) {
					t.Fatalf("approved product retained the previous delivery: %+v", rows)
				}
				return
			}
			questions, err := g.store.Questions(g.ctx, &launch.Task.ID, new("open"))
			must(t, err)
			if len(questions) != 1 {
				t.Fatalf("open questions: %+v", questions)
			}
			_, err = g.store.RecordAnswer(g.ctx, launch.Task.ID, ports.AnswerRequest{QuestionID: questions[0].ID, Answer: "synthetic answer"})
			must(t, err)
			next := read()
			if next.ID == waiting.ID || next.State != ports.FollowPending || next.Responsible != ports.ResponsibleController ||
				next.Reason != "ANSWER_RECORDED" || next.Delivery != nil {
				t.Fatalf("answer did not hand control back to the parent: %+v", next)
			}
			must(t, g.engine.ControlLocal(g.ctx, g.parentID, parent.Control{Kind: ports.CommandResume, Fence: ports.ParentFence{ChildName: "verify"}}))
			g.tick(t)
			rows, err := g.authority.ReadParentFollowThrough(g.ctx, g.parentID, p.Task.Owner)
			must(t, err)
			if slices.ContainsFunc(rows, func(f ports.NoticeFollowThrough) bool { return f.Current && f.ID == next.ID }) {
				t.Fatalf("explicit resume retained the old answer work: %+v", rows)
			}
		})
	}
}

func TestActionableNoticeFollowThroughStandaloneDecisions(t *testing.T) {
	t.Run("manual completion and checks only", func(t *testing.T) {
		r := newReviewRegression(t, nil, nil, manualNoticeContract)
		r.run(t, "completed", "")
		check := func() string {
			t.Helper()
			row, err := r.queries.Status(r.ctx, auth.LocalCaller(), ports.StatusRequest{Target: ports.TaskTarget{TaskID: taskOne}})
			must(t, err)
			if len(row.FollowThrough) != 1 || row.FollowThrough[0].State != ports.FollowWaiting ||
				row.FollowThrough[0].Responsible != ports.ResponsibleHuman || !ports.Equal(row.FollowThrough[0].RunID, &r.prep.RunID) {
				t.Fatalf("completed product awaiting approval: %+v", row.FollowThrough)
			}
			return row.FollowThrough[0].ID
		}
		first := check()
		r.prep.ChecksOnly = true
		r.prepareRecheck(t)
		product := r.run(t, "completed", "")
		if check() == first {
			t.Fatal("checks-only completion reused the previous acceptance occurrence")
		}
		_, err := r.store.RecordAcceptance(r.ctx, product, ports.AcceptRequest{})
		must(t, err)
		accepted, err := r.store.Task(r.ctx, taskOne)
		must(t, err)
		status, err := r.store.ReadNoticeFollowThrough(r.ctx, accepted, &r.prep.RunID)
		must(t, err)
		if len(status) != 0 {
			t.Fatalf("accepted product retained manual handling: %+v", status)
		}
	})
	t.Run("answer without origin route", func(t *testing.T) {
		r := newReviewRegression(t, nil, nil)
		r.onWorker = func(ports.WorkerRequest) ports.WorkerResult {
			return ports.WorkerResult{Reported: true, Status: ports.WorkerNeedsInput, Summary: "synthetic question"}
		}
		r.run(t, "waiting_input", "NEEDS_INPUT")
		questions, err := r.store.Questions(r.ctx, new(taskOne), new("open"))
		must(t, err)
		if len(questions) != 1 {
			t.Fatalf("open questions: %+v", questions)
		}
		_, err = r.store.RecordAnswer(r.ctx, taskOne, ports.AnswerRequest{QuestionID: questions[0].ID, Answer: "synthetic answer"})
		must(t, err)
		status, err := r.queries.Status(r.ctx, auth.LocalCaller(), ports.StatusRequest{Target: ports.TaskTarget{TaskID: taskOne}})
		must(t, err)
		if len(status.FollowThrough) != 1 || status.FollowThrough[0].Reason != "ANSWER_RECORDED" ||
			status.FollowThrough[0].Responsible != ports.ResponsibleController {
			t.Fatalf("missing responsibility after answer: %+v", status.FollowThrough)
		}
		page, err := r.queries.ActionItems(r.ctx, auth.LocalCaller(), ports.ActionItemsRequest{})
		must(t, err)
		if !slices.ContainsFunc(page.Items, func(it ports.ActionItem) bool {
			return it.Type == ports.ActionNoticeFollowThrough && it.ID == status.FollowThrough[0].ID
		}) || slices.ContainsFunc(page.Items, func(it ports.ActionItem) bool { return it.Type == ports.ActionQuestion }) {
			t.Fatalf("action items retained the old question or lost the answer handoff: %+v", page.Items)
		}
		runs, err := r.store.Runs(r.ctx, taskOne)
		must(t, err)
		if len(runs) != 1 || r.workerCalls != 1 {
			t.Fatalf("answer caused another run: %d runs, %d calls", len(runs), r.workerCalls)
		}
	})
}

func TestActionableNoticeFollowThroughDurableResolution(t *testing.T) {
	r := newReviewRegression(t, nil, nil)
	complete := r.onWorker
	r.onWorker = func(ports.WorkerRequest) ports.WorkerResult {
		return actionableWorker("missing_evidence", "synthetic receipt absent")
	}
	blocked := r.run(t, "blocked", "WORKER_BLOCKED")
	rows, err := r.store.ReadNoticeFollowThrough(r.ctx, blocked, &r.prep.RunID)
	must(t, err)
	if len(rows) != 1 {
		t.Fatalf("missing blocker: %+v", rows)
	}
	original := rows[0]
	_, err = r.store.AcknowledgeNoticeFollowThrough(r.ctx, "@local", ports.ReceiptAckRequest{ParentID: taskOne,
		FollowThrough: &ports.FollowThroughReceipt{Occurrence: original.ID, Action: ports.FollowTakeover}})
	must(t, err)
	r.onWorker = complete
	r.prep.Kind, r.prep.RunID, r.prep.ExpectedRowRevision = ports.RunResume, runTwo, blocked.Revision
	_, err = r.store.PrepareRun(r.ctx, r.prep)
	must(t, err)
	done := r.run(t, "completed", "")
	if done.Product == nil || done.Product.Run.RunID != runTwo {
		t.Fatalf("missing replacement product: %+v", done.Product)
	}
	// There is no intervening status read to materialize the resolution.
	r.prep.ChecksOnly = true
	r.prepareRecheck(t)
	read := func(store *sqlite.Local) {
		t.Helper()
		row, err := store.Task(r.ctx, taskOne)
		must(t, err)
		history, err := store.ReadNoticeFollowThrough(r.ctx, row, &r.prep.RunID)
		must(t, err)
		if !slices.ContainsFunc(history, func(f ports.NoticeFollowThrough) bool {
			return f.ID == original.ID && !f.Current && f.State == ports.FollowResolved && f.Resolution != nil &&
				ports.Equal(f.Resolution.RunID, new(runTwo)) && f.Resolution.ProductID == done.Product.ID
		}) {
			t.Fatalf("recheck changed the first resolution: %+v", history)
		}
	}
	read(r.store)
	r.onCheck = func(ports.ExecRequest) int { return 7 }
	r.run(t, "blocked", "CHECKS_FAILED")
	read(r.store)
	r.prepareRecheck(t)
	r.onCheck = func(ports.ExecRequest) int { return 0 }
	rechecked := r.run(t, "completed", "")
	if rechecked.Product == nil || rechecked.Product.Run.RunID != r.prep.RunID || r.prep.RunID == runTwo {
		t.Fatalf("missing separate recheck evidence: %+v", rechecked.Product)
	}
	reopened, err := sqlite.OpenLocal(r.ctx, r.path, contract.Codec{}, "fixture", false, r.process)
	must(t, err)
	defer reopened.Close()
	read(reopened)
}

func TestActionableNoticeFollowThroughQuotaGrant(t *testing.T) {
	r := newReviewRegression(t, nil, nil, func(w map[string]any) {
		w["quota_recovery"] = true
		w["agent"] = map[string]any{"kind": "codex", "transport": "app_server", "model": "synthetic-model"}
	})
	r.engine.Live = r.store
	reset := time.Now().Add(2 * time.Hour).Truncate(time.Second)
	r.onWorker = func(ports.WorkerRequest) ports.WorkerResult {
		return ports.WorkerResult{Status: ports.WorkerBlocked, FailureCode: new(ports.ErrProviderQuota),
			Quota:    &ports.ProviderQuota{ResetAt: reset, Binding: contract.SHA256([]byte("synthetic quota binding"))},
			Metadata: []byte(`{"failure":{"source":"account_rate_limits","code":"PROVIDER_QUOTA_EXHAUSTED","category":"quota","phase":"pre_execution","execution":"none","side_effects":"none","origin":"external"}}`)}
	}
	row := r.run(t, "blocked", ports.ErrProviderQuota)
	read := func() ports.NoticeFollowThrough {
		t.Helper()
		rows, err := r.store.ReadNoticeFollowThrough(r.ctx, row, &r.prep.RunID)
		must(t, err)
		if len(rows) != 1 {
			t.Fatalf("missing quota follow-through: %+v", rows)
		}
		return rows[0]
	}
	pending := read()
	if pending.State != ports.FollowPending {
		t.Fatalf("quota automation took charge before grant: %+v", pending)
	}
	must(t, r.store.SetQuotaGrant(r.ctx, taskOne, r.prep.RunID, true))
	granted := read()
	if granted.State != ports.FollowRecovering || granted.Responsible != ports.ResponsibleExecutionHost || granted.Recovery == nil ||
		granted.Recovery.State != "quota_waiting" || granted.Recovery.Next == nil || !granted.Recovery.Next.Equal(reset) {
		t.Fatalf("quota grant did not move responsibility: %+v", granted)
	}
	_, err := r.store.AcknowledgeNoticeFollowThrough(r.ctx, "@local", ports.ReceiptAckRequest{ParentID: taskOne,
		FollowThrough: &ports.FollowThroughReceipt{Occurrence: pending.ID, Action: ports.FollowTakeover}})
	requireCode(t, err, ports.ErrStaleRequest)
	must(t, r.store.SetQuotaGrant(r.ctx, taskOne, r.prep.RunID, false))
	if revoked := read(); revoked.State != ports.FollowPending || revoked.ID == granted.ID || revoked.ID == pending.ID || r.workerCalls != 1 {
		t.Fatalf("quota revocation failed to return responsibility: %+v", revoked)
	}
}
