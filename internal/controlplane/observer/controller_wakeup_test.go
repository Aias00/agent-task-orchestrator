package observer

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type wakeQueue struct {
	*QueueSender
	slot        occupiedQueue
	messages    []string
	loseReceipt bool
	beforeBegin func()
}

func (q *wakeQueue) AcquireQueueSlot(ctx context.Context, target string) (ports.FileLease, error) {
	if q.beforeBegin != nil {
		q.beforeBegin()
		q.beforeBegin = nil
	}
	return q.slot.AcquireQueueSlot(ctx, target)
}

func newWakeQueue(t *testing.T) *wakeQueue {
	t.Helper()
	q := &wakeQueue{slot: occupiedQueue{occupied: map[string]bool{}}}
	var err error
	q.QueueSender, err = NewQueueSender(QueueConfig{Binary: "/fixture/codex", CodexHome: "/fixture/home", Directory: "/fixture",
		VerifySession: func(_ context.Context, _, id string) (bool, error) { return id == session, nil },
		Exec: execFunc(func(_ context.Context, req ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
			if !q.slot.leased || len(req.Argv) != 6 || req.Argv[3] != session || req.Argv[4] != "--message" {
				t.Fatal("invalid queue handoff")
			}
			q.messages = append(q.messages, req.Argv[5])
			res := ports.ProcessResult{ExitCode: new(int)}
			if !q.loseReceipt {
				res.Stdout = []byte("Queued message " + message + " for thread " + session)
			}
			return res, nil
		})})
	if err != nil {
		t.Fatal(err)
	}
	return q
}

func (q *wakeQueue) check(t *testing.T, f ports.NoticeFollowThrough, reason string) {
	t.Helper()
	if len(q.messages) != 1 || q.slot.leased {
		t.Fatalf("queue sends=%d lease=%t", len(q.messages), q.slot.leased)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(q.messages[0]), &got); err != nil {
		t.Fatal(err)
	}
	payload := map[string]any{"task_id": string(f.TaskID), "occurrence_id": f.ID, "run_id": string(*f.RunID),
		"reason": reason, "action_required": "refresh_status"}
	if f.ParentID != nil {
		payload["parent_task_id"], payload["child_task_id"] = string(*f.ParentID), string(f.TaskID)
		payload["generation"], payload["control_epoch"] = float64(*f.Generation), float64(*f.Epoch)
	}
	want := map[string]any{"version": float64(1), "type": "controller.wakeup", "payload": payload}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("queue message differs from public occurrence: %v", got)
	}
}

func TestControllerWakeHintDelivery(t *testing.T) {
	ctx := t.Context()
	repo := ports.Repository{Root: "/fixture/private-repo", Key: "repo"}
	enabled := ports.NotificationPolicy{Enabled: true, ControllerWakeup: true, Mode: ports.NotificationNormal, StallInterval: time.Nanosecond}
	for _, name := range []string{"blocked", "disabled", "muted", "occupied", "probe_error", "ambiguous", "stale_run", "completion", "invalid_target"} {
		t.Run(name, func(t *testing.T) {
			f := newCompletionFixture(t)
			kind := ports.NoticeFailure
			if name == "completion" {
				kind = ports.NoticeCompletion
			}
			target := session
			if name == "invalid_target" {
				target = message
			}
			n := f.settle(f.task(repo, target, false), kind)
			task, err := f.store.Task(ctx, n.TaskID)
			f.check(err)
			run := ports.RunID("run-00000000000000000000000000000001")
			rows, err := f.store.ReadNoticeFollowThrough(ctx, task, &run)
			f.check(err)
			policy, q := enabled, newWakeQueue(t)
			want := ports.NoticeSent
			switch name {
			case "disabled":
				policy.ControllerWakeup = false
			case "muted":
				policy.Muted, want = []ports.RepoKey{repo.Key}, ports.NoticeMuted
			case "occupied":
				q.slot.occupied[session], want = true, ports.NoticePending
			case "probe_error":
				q.slot.failed, want = true, ports.NoticePending
			case "invalid_target":
				want = ports.NoticeUnsupported
			case "ambiguous":
				q.loseReceipt, want = true, ports.NoticeUnknown
			case "stale_run":
				q.beforeBegin = func() {
					_, err := f.store.PrepareRun(ctx, ports.RunPreparation{Task: task.Summary.Task, RunID: "run-00000000000000000000000000000002",
						Kind: ports.RunResume, ExpectedRowRevision: task.Revision, Frozen: task.Spec})
					f.check(err)
				}
				want = ports.NoticeCancelled
			}
			f.observer(q, policy).dispatch(ctx)
			f.reopen()
			f.observer(q, policy).dispatch(ctx)
			history := f.notice(n.TaskID, n.Kind)
			if history.State != want || history.Body != n.Body || q.slot.leased {
				t.Fatalf("history state=%s, changed body=%t", history.State, history.Body != n.Body)
			}
			if want != ports.NoticeSent && want != ports.NoticeUnknown {
				if len(q.messages) != 0 {
					t.Fatal("crossed a delivery gate")
				}
				return
			}
			if !policy.ControllerWakeup || kind == ports.NoticeCompletion {
				if len(q.messages) != 1 || q.messages[0] != n.Body {
					t.Fatal("legacy notice changed or repeated")
				}
				return
			}
			if len(rows) != 1 {
				t.Fatalf("missing current occurrence: %v", rows)
			}
			q.check(t, rows[0], string(n.Kind))
			current, err := f.store.ReadNoticeFollowThrough(ctx, task, &run)
			f.check(err)
			if len(current) != 1 || current[0].ID != rows[0].ID || current[0].ReadAt != nil || current[0].ClaimedAt != nil {
				t.Fatal("delivery changed controller handling")
			}
		})
	}

	t.Run("standalone_reminder", func(t *testing.T) {
		f := newCompletionFixture(t)
		blocker := f.settle(f.task(repo, session, false), ports.NoticeFailure)
		q := newWakeQueue(t)
		f.observer(q, enabled).dispatch(ctx)
		task, err := f.store.Task(ctx, blocker.TaskID)
		f.check(err)
		run := ports.RunID("run-00000000000000000000000000000001")
		rows, err := f.store.ReadNoticeFollowThrough(ctx, task, &run)
		f.check(err)
		if len(rows) != 1 || rows[0].Delivery == nil || rows[0].Delivery.State != ports.NoticeSent {
			t.Fatal("missing initial delivery")
		}
		q.check(t, rows[0], string(blocker.Kind))
		q.messages = nil
		for range 2 {
			f.check(f.store.SampleNoticeFollowThrough(ctx, task, time.Now().UTC(), enabled))
			f.observer(q, enabled).dispatch(ctx)
		}
		q.check(t, rows[0], record.FollowThroughPhase(rows[0]))
	})

	for _, name := range []string{"unbound", "waiting_user"} {
		t.Run(name, func(t *testing.T) {
			f := newCompletionFixture(t)
			task := f.task(repo, session, false)
			id := task.Summary.Task.ID
			kind := ports.NoticeFailure
			if name == "waiting_user" {
				kind = ports.NoticeQuestion
				_, err := f.store.OpenQuestion(ctx, ports.Question{TaskID: id, Kind: "question", Text: "Synthetic question?", Reason: "fixture"}, nil)
				f.check(err)
			} else {
				_, err := f.store.EnqueueNotice(ctx, ports.Notification{TaskID: id, Kind: ports.NoticeFailure, Target: new(session),
					DedupeKey: "legacy", Body: "worker failed · /fixture/private-repo · fixture-secret"})
				f.check(err)
			}
			n := f.notice(id, kind)
			q := newWakeQueue(t)
			for range 2 {
				f.observer(q, enabled).dispatch(ctx)
			}
			if len(q.messages) != 1 || q.messages[0] != n.Body || f.notice(id, n.Kind).State != ports.NoticeSent {
				t.Fatal("notification without a controller occurrence changed or repeated")
			}
		})
	}

	for _, scenario := range []string{"local", "cluster", "epoch_changed", "member_resolved", "route_revoked"} {
		t.Run(scenario+"_parent", func(t *testing.T) {
			backend := "cluster"
			if scenario == "local" {
				backend = "local"
			}
			run := ports.RunID("run-00000000000000000000000000000003")
			root := ports.TaskID("task-00000000000000000000000000000002")
			child := ports.TaskID("task-00000000000000000000000000000003")
			p := record.Parent{Backend: backend, State: record.Object{"origin": record.Document(`["codex","` + session + `"]`)},
				ParentSnapshot: ports.ParentSnapshot{Task: ports.TaskBinding{ID: root, Owner: "fixture", Repository: repo}, Status: "running", Epoch: 2},
				Nodes:          map[string]record.Object{record.Final: {"error": record.Document(`"WORKER_FAILED"`)}}}
			p.Final = ports.ChildSnapshot{Task: ports.TaskBinding{ID: child, ChildName: record.Final, ParentID: &root}, Generation: 3, RunID: &run, State: "blocked"}
			now := time.Now().UTC()
			if err := p.Nodes[record.Final].Set("state_at", now.Add(-time.Minute)); err != nil {
				t.Fatal(err)
			}
			p.CaptureParentNotifications(nil, now)
			if backend == "local" {
				if !p.CaptureFollowThrough(now, time.Nanosecond) {
					t.Fatal("missing final reminder")
				}
			}
			box := record.ParentOutbox{Store: activityOutbox{&p}}
			current := p.FollowThroughStatus(now)
			if len(current) != 1 || len(p.Notifications) != 1 {
				t.Fatalf("occurrences=%d notices=%d", len(current), len(p.Notifications))
			}
			if scenario == "cluster" {
				for id, n := range p.Notifications {
					n.Notice.Body = "private text /fixture/private-repo fixture-secret " + session
					p.Notifications[id] = n
				}
			}
			q := newWakeQueue(t)
			switch scenario {
			case "epoch_changed":
				q.beforeBegin = func() { p.Epoch++ }
			case "member_resolved":
				q.beforeBegin = func() { p.Final.State = "passed" }
			case "route_revoked":
				q.beforeBegin = func() { delete(p.State, "origin") }
			}
			o := &Observer{d: Dependencies{ParentOutbox: box, Sender: q, ParentPolicy: func(context.Context, ports.Repository) (ports.NotificationPolicy, error) {
				return enabled, nil
			}}, s: Schedule{ReadTimeout: time.Second, SendTimeout: time.Second}, report: ports.ObserverReport{Counts: map[ports.NoticeState]int64{}}}
			for range 2 {
				o.dispatchOutbox(ctx, box, true)
			}
			if scenario != backend {
				for _, n := range p.Notifications {
					if n.Notice.State != ports.NoticeCancelled || n.Attempt != "" || len(q.messages) != 0 || q.slot.leased {
						t.Fatal("superseded parent intent reached queue")
					}
				}
				return
			}
			reason := string(ports.NoticeParentBlocked)
			if backend == "local" {
				reason = record.FollowThroughPhase(current[0])
			}
			q.check(t, current[0], reason)
			for _, n := range p.Notifications {
				if n.Notice.State != ports.NoticeSent || n.Notice.ReceiptID == nil || *n.Notice.ReceiptID != message || n.Wakeup != q.messages[0] {
					t.Fatal("missing bound parent queue receipt")
				}
			}
		})
	}
}
