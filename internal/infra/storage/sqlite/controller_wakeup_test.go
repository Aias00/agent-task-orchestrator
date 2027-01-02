package sqlite

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func beginWakeHint(t *testing.T, box ports.Outbox, kind ports.NoticeKind) *ports.NoticeAttempt {
	ctx := t.Context()
	t.Helper()
	n := oneFollowThroughNotice(t, ctx, box, kind)
	claim, err := box.Claim(ctx, n)
	must(t, err)
	if claim == nil {
		t.Fatalf("lost %s claim", kind)
	}
	claim.ControllerWakeup = true
	claim.Mode, claim.StallInterval = ports.NotificationNormal, time.Nanosecond
	a, err := box.Begin(ctx, *claim, nil)
	must(t, err)
	if a == nil {
		t.Fatalf("no send intent for %s", kind)
	}
	return a
}

func checkWakeHint(t *testing.T, box ports.Outbox, a *ports.NoticeAttempt, row ports.NoticeFollowThrough) {
	ctx := t.Context()
	t.Helper()
	var envelope struct {
		Type    string `json:"type"`
		Payload struct {
			Task       ports.TaskID      `json:"task_id"`
			Parent     *ports.TaskID     `json:"parent_task_id"`
			Occurrence string            `json:"occurrence_id"`
			Run        *ports.RunID      `json:"run_id"`
			Generation *ports.Generation `json:"generation"`
			Epoch      *ports.Epoch      `json:"control_epoch"`
		} `json:"payload"`
	}
	must(t, json.Unmarshal([]byte(a.Notice.Body), &envelope))
	got := envelope.Payload
	if envelope.Type != "controller.wakeup" || got.Occurrence != row.ID || got.Task != row.TaskID ||
		!record.Equal(got.Run, row.RunID) || !record.Equal(got.Generation, row.Generation) ||
		!record.Equal(got.Epoch, row.Epoch) || !record.Equal(got.Parent, row.ParentID) {
		t.Fatalf("hint points outside status: %v", got)
	}
	r := ports.QueueReceipt{AttemptID: a.AttemptID, Binding: a.Binding, Target: *a.Notice.Target, MessageID: observerReceipt}
	wrong := *a
	wrong.Notice.Body += " "
	ok, err := box.Finish(ctx, wrong, r)
	must(t, err)
	if ok {
		t.Fatal("changed bytes settled the original intent")
	}
	r.Binding = "other"
	ok, err = box.Finish(ctx, *a, r)
	if ok || err != nil && !record.Is(err, ports.ErrInvalidEvidence) {
		t.Fatal("receipt for another binding was accepted")
	}
	for range 2 {
		finishFollowThroughNotice(t, ctx, box, *a)
	}
}

func TestControllerWakeHintDelivery(t *testing.T) {
	ctx := t.Context()
	t.Run("local_host_check_approval", testLocalWakeApproval)
	for _, scenario := range []string{"policy", "final_policy", "other_run", "other_generation", "other_control_epoch", "missing_evidence", "expired_decision"} {
		t.Run("cluster_"+scenario, func(t *testing.T) { testClusterWakeDecision(t, scenario) })
	}
	t.Run("local_member_and_parent_reminder", func(t *testing.T) {
		f := newR2Fixture(t, false, nil)
		f.claim(t, r2Run)
		code := ports.ErrorCode("WORKER_FAILED")
		_, err := f.SettleRun(ctx, ports.RunOutcome{Run: f.run.Binding, ExpectedRevision: f.current(t).Revision, State: "blocked", Reason: &code})
		must(t, err)
		box := signalMemberOutbox(t, f, code)
		id := ports.TaskID("task-00000000000000000000000000000002")
		box.Parents.execFixture(t, ctx, "UPDATE workflows SET state_json=json_set(state_json,'$.nodes.verify.state_at',?) WHERE id=?",
			time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano), id)
		sampleMemberNotices(t, box, 1)
		rows, err := box.Parents.ReadParentFollowThrough(ctx, id, "fixture")
		must(t, err)
		if len(rows) != 1 {
			t.Fatal("member occurrence missing")
		}
		hint := beginWakeHint(t, box, ports.NoticeParentBlocked)
		checkWakeHint(t, box, hint, rows[0])
		sampleMemberNotices(t, box, 1)
		must(t, box.Parents.SampleParentFollowThrough(ctx, id, time.Nanosecond))
		parent := record.ParentOutbox{Store: box.Parents}
		reminder := beginWakeHint(t, parent, ports.NoticeParentFollowUp)
		checkWakeHint(t, parent, reminder, rows[0])
	})

	for _, human := range []bool{false, true} {
		name := "cluster_blocker"
		if human {
			name = "cluster_review_question"
		}
		t.Run(name, func(t *testing.T) {
			s := noticeController(t)
			p, caller := noticeParentWithQuestion(t, "cluster", "blocked", "codex", r2Run, "request-00000000000000000000000000000001")
			if !human {
				node := p.Nodes["verify"]
				delete(node, "action_items")
				delete(node, "notice_evidence")
				must(t, node.Set("error", "REVIEW_BLOCKED"))
				must(t, p.State.Set("nodes", p.Nodes))
				p.Notifications = nil
				p.CaptureParentNotifications(fixtureCodec{}, time.Now())
			}
			seedDecisionParent(t, s, p)
			box := record.ParentOutbox{Store: s}
			rows, err := s.ReadParentFollowThrough(ctx, p.Task.ID, caller.Principal)
			must(t, err)
			if len(rows) != 1 {
				t.Fatal("cluster occurrence missing")
			}
			before := oneFollowThroughNotice(t, ctx, box, ports.NoticeParentBlocked)
			a := beginWakeHint(t, box, before.Kind)
			if human {
				if rows[0].State != ports.FollowWaiting || a.Notice.Body != before.Body {
					t.Fatal("review decision was replaced")
				}
				return
			}
			checkWakeHint(t, box, a, rows[0])
			status, err := s.ReadParentFollowThrough(ctx, p.Task.ID, caller.Principal)
			must(t, err)
			if len(status) != 1 || status[0].Delivery == nil || status[0].Delivery.State != ports.NoticeSent ||
				status[0].ReadAt != nil || status[0].ClaimedAt != nil {
				t.Fatal("queue receipt changed controller handling")
			}
		})
	}
}

func testLocalWakeApproval(t *testing.T) {
	ctx := t.Context()
	f := newR2Fixture(t, false, nil)
	f.claim(t, r2Run)
	q, err := f.OpenQuestion(ctx, ports.Question{TaskID: fixtureTask, RunID: &f.run.Binding.RunID,
		Kind: "action_policy", Text: "Fixture approval", Reason: "ACTION_POLICY_APPROVAL:" + string(ports.PolicyHostCheck)}, nil)
	must(t, err)
	code := ports.ErrForbidden
	_, err = f.SettleRun(ctx, ports.RunOutcome{Run: f.run.Binding, ExpectedRevision: f.current(t).Revision, State: "blocked", Reason: &code})
	must(t, err)
	box := signalMemberOutbox(t, f, code)
	root := ports.TaskID("task-00000000000000000000000000000002")
	box.Parents.execFixture(t, ctx, "UPDATE workflows SET state_json=json_set(state_json,'$.nodes.verify.state_at',?) WHERE id=?",
		time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano), root)
	before := sampleMemberNotices(t, box, 1)[0]
	first := beginWakeHint(t, box, before.Kind)
	if first.Notice.Body != before.Body {
		t.Fatal("host approval changed the original local blocker text")
	}
	finishFollowThroughNotice(t, ctx, box, *first)
	parent := record.ParentOutbox{Store: box.Parents}
	must(t, box.Parents.SampleParentFollowThrough(ctx, root, time.Nanosecond))
	before = oneFollowThroughNotice(t, ctx, parent, ports.NoticeParentFollowUp)
	reminder := beginWakeHint(t, parent, before.Kind)
	if reminder.Notice.Body != before.Body {
		t.Fatal("open approval received a local controller reminder")
	}
	sampleMemberNotices(t, box, 1)
	must(t, box.Parents.SampleParentFollowThrough(ctx, root, time.Nanosecond))
	pending, err := parent.Pending(ctx)
	must(t, err)
	if len(pending) != 0 {
		t.Fatal("unknown reminder was requeued")
	}
	finishFollowThroughNotice(t, ctx, parent, *reminder)
	_, err = f.RecordAnswer(ctx, fixtureTask, ports.AnswerRequest{QuestionID: q.ID, Answer: "approve", Actor: ports.Caller{Principal: "fixture"}})
	must(t, err)
	must(t, box.Parents.SampleParentFollowThrough(ctx, root, time.Nanosecond))
	pending, err = parent.Pending(ctx)
	must(t, err)
	if len(pending) != 0 {
		t.Fatal("settled reminder was replayed after the approval")
	}
}

func testClusterWakeDecision(t *testing.T, scenario string) {
	ctx := t.Context()
	s := noticeController(t)
	q := ports.RequestID("request-00000000000000000000000000000001")
	p, caller := noticeParentWithQuestion(t, "cluster", "blocked", "codex", r2Run, q)
	member := p.Children[0]
	if scenario == "final_policy" {
		must(t, p.Nodes[member.Task.ChildName].Set("state", "passed"))
		member = p.Final
	}
	node := p.Nodes[member.Task.ChildName]
	now := time.Now().UTC()
	must(t, node.Set("state", "blocked"))
	must(t, node.Set("state_at", now.Add(-time.Minute)))
	must(t, node.Set("run_id", r2Run))
	o := ports.ActionObservation{RunID: new(r2Run), Generation: &member.Generation, ObservedAt: &now, Questions: []ports.RequestID{q}}
	switch scenario {
	case "missing_evidence":
		delete(node, "notice_evidence")
		o.ReviewBudgetID = q
	case "expired_decision":
		o.ReviewBudgetID = q
		o.ObservedAt = new(now.Add(-2 * ports.ActionObservationTTL))
	default:
		delete(node, "notice_evidence")
		must(t, node.Set("error", ports.ErrForbidden))
		must(t, node.Set("run_error", ports.ErrForbidden))
		switch scenario {
		case "other_run":
			o.RunID = new(r2Next)
		case "other_generation":
			o.Generation = new(member.Generation + 1)
		}
	}
	must(t, node.Set("action_items", o))
	must(t, p.State.Set("nodes", p.Nodes))
	var err error
	p.Children[0], err = p.Child("verify")
	must(t, err)
	p.Final, err = p.Child(record.Final)
	must(t, err)
	p.Notifications = nil
	p.CaptureParentNotifications(fixtureCodec{}, now)
	seedDecisionParent(t, s, p)
	box := record.ParentOutbox{Store: s}
	before := oneFollowThroughNotice(t, ctx, box, ports.NoticeParentBlocked)
	answer := func() {
		t.Helper()
		epoch := p.Epoch
		if scenario == "other_control_epoch" {
			epoch++
		}
		args, err := record.JSON(map[string]any{"node_id": member.Task.ChildName, "_generation": member.Generation,
			"_run_id": r2Run, "_control_epoch": epoch, "question_id": q})
		must(t, err)
		detail, err := record.JSON(map[string]any{"request_id": q, "state": "answered", "answered_at": record.Now()})
		must(t, err)
		result, err := record.JSON(map[string]any{"ok": true, "data": ports.ControlReceipt{
			Task: member.Task, RunID: new(r2Run), State: ports.EffectApplied, Detail: record.Document(detail),
		}})
		must(t, err)
		s.db.execFixture(t, ctx, `INSERT INTO workflow_commands(id,workflow_id,operation,principal,arguments,state,result)
			VALUES('fixture-answer',?,'answer',?,?,'acknowledged',?)`, p.Task.ID, caller.Principal, args, result)
	}
	if scenario == "missing_evidence" {
		answer()
	}
	claim, err := box.Claim(ctx, before)
	must(t, err)
	if claim == nil {
		t.Fatal("missing initial blocker claim")
	}
	if scenario == "expired_decision" || scenario == "other_control_epoch" {
		answer()
	}
	claim.ControllerWakeup = true
	a, err := box.Begin(ctx, *claim, nil)
	must(t, err)
	if a == nil {
		t.Fatal("original blocker was dropped")
	}
	read := func() ports.NoticeFollowThrough {
		t.Helper()
		rows, err := s.ReadParentFollowThrough(ctx, p.Task.ID, caller.Principal)
		must(t, err)
		if len(rows) != 1 || rows[0].TaskID != member.Task.ID {
			t.Fatalf("lost bound member: %+v", rows)
		}
		return rows[0]
	}
	if scenario == "other_run" || scenario == "other_generation" {
		checkWakeHint(t, box, a, read())
		return
	}
	if a.Notice.Body != before.Body {
		t.Fatal("old prompt or pending approval received an initial hint")
	}
	for range 2 {
		finishFollowThroughNotice(t, ctx, box, *a)
	}
	if scenario == "policy" || scenario == "final_policy" || scenario == "other_control_epoch" {
		must(t, s.SampleParentFollowThrough(ctx, p.Task.ID, time.Nanosecond))
		prompt := oneFollowThroughNotice(t, ctx, box, ports.NoticeParentFollowUp)
		if scenario == "policy" {
			answer()
			checkWakeHint(t, box, beginWakeHint(t, box, prompt.Kind), read())
		} else {
			reminder := beginWakeHint(t, box, prompt.Kind)
			if reminder.Notice.Body != prompt.Body {
				t.Fatal("open approval received a controller reminder")
			}
			finishFollowThroughNotice(t, ctx, box, *reminder)
		}
	} else {
		current := read()
		if current.Reason != "ANSWER_RECORDED" || current.Delivery != nil || current.Since == nil {
			t.Fatal("old notice became the initial delivery for a recorded answer")
		}
		must(t, s.SampleParentFollowThrough(ctx, p.Task.ID, time.Hour))
		waiting, err := box.Pending(ctx)
		must(t, err)
		if len(waiting) != 0 {
			t.Fatal("the answer handoff inherited the old reminder clock")
		}
		must(t, s.SampleParentFollowThrough(ctx, p.Task.ID, time.Nanosecond))
		checkWakeHint(t, box, beginWakeHint(t, box, ports.NoticeParentFollowUp), current)
	}
	must(t, s.SampleParentFollowThrough(ctx, p.Task.ID, time.Nanosecond))
	pending, err := box.Pending(ctx)
	must(t, err)
	if len(pending) != 0 {
		t.Fatal("a settled notification was requeued")
	}
}
