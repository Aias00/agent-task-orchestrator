package record

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestActionableNoticeSignalParentProgressAndDecision(t *testing.T) {
	const session = "00000000-0000-0000-0000-000000000001"
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	run, generation := ports.RunID("run-current"), ports.Generation(1)
	p := Parent{Backend: "cluster", ParentSnapshot: ports.ParentSnapshot{
		Task: ports.TaskBinding{ID: "parent", Owner: "fixture"}, Status: "running", Epoch: 1,
	}, State: Object{"origin": Document(`["codex","` + session + `"]`)}, Nodes: map[string]Object{"verify": {}}}
	child := ports.ChildSnapshot{Task: ports.TaskBinding{ID: "child", ChildName: "verify"}, State: "running",
		RunID: &run, Generation: generation}
	p.Children = []ports.ChildSnapshot{child, {Task: ports.TaskBinding{ID: "b"}, State: "pending"},
		{Task: ports.TaskBinding{ID: "c"}, State: "pending"}, {Task: ports.TaskBinding{ID: "d"}, State: "pending"}}
	p.Final.State = "pending"

	put := func(key string, value any) {
		t.Helper()
		if err := p.Nodes["verify"].Set(key, value); err != nil {
			t.Fatal(err)
		}
	}
	put("state", "running")
	put("notice_check", ports.MemberNoticeCheck{Run: run, Generation: &generation, Attempt: 1, Event: 7})
	if err := p.State.Set("receipt_outbox", map[string]any{"events": []ReceiptEvent{{At: Unix(now.Add(-time.Hour))}}}); err != nil {
		t.Fatal(err)
	}
	store := &activityNoticeStore{parent: &p, now: now, allow: true}
	box := ParentOutbox{Store: store}
	begin := func(kind ports.NoticeKind, want ...string) ports.NoticeAttempt {
		t.Helper()
		var intent *ports.NoticeAttempt
		for _, row := range p.Notifications {
			if row.Notice.Kind != kind {
				continue
			}
			claim, err := box.Claim(t.Context(), row.Notice)
			if err != nil {
				t.Fatal(err)
			}
			if claim == nil {
				continue
			}
			got, err := box.Begin(t.Context(), *claim, nil)
			if err != nil || got == nil || intent != nil {
				t.Fatalf("unexpected intent: %+v, prior=%+v, err=%v", got, intent, err)
			}
			intent = got
		}
		if intent == nil {
			t.Fatalf("no delivery intent for %s", kind)
		}
		for _, phrase := range want {
			if !strings.Contains(intent.Notice.Body, phrase) {
				t.Fatalf("missing %q in %q", phrase, intent.Notice.Body)
			}
		}
		return *intent
	}

	created := now.Add(-10 * time.Minute)
	if !p.CaptureProgress(created, now, time.Minute, ports.NotificationNormal, nil) {
		t.Fatal("missing current review milestone")
	}
	progress := begin(ports.NoticeProgress, "0/4", "本轮宿主检查通过", "审阅结论待定")
	if strings.Contains(progress.Notice.Body, "回执时间") || strings.Contains(progress.Notice.Body, "已创建") {
		t.Fatalf("historical activity leaked into progress: %s", progress.Notice.Body)
	}
	// Simulate a restart after send intent and before the delivery receipt.
	restart := func() {
		t.Helper()
		raw, err := json.Marshal(p.Notifications)
		if err != nil {
			t.Fatal(err)
		}
		p.Notifications = nil
		if err := json.Unmarshal(raw, &p.Notifications); err != nil {
			t.Fatal(err)
		}
	}
	restart()
	now = now.Add(time.Minute)
	store.now = now
	put("notice_check", ports.MemberNoticeCheck{Run: run, Generation: &generation, Attempt: 2, Event: 11})
	if p.CaptureProgress(created, now, time.Minute, ports.NotificationNormal, nil) ||
		p.Notifications[progress.Notice.ID].Notice.State != ports.NoticeUnknown {
		t.Fatal("elapsed time or receipt counters reopened an uncertain milestone")
	}

	p.Children[0].State, p.Status = "waiting_input", "waiting_input"
	put("state", "waiting_input")
	put("error", "NEEDS_INPUT")
	put("state_at", now)
	put("notice_topic", "host_check")
	a, b, c := ports.RequestID("request-a"), ports.RequestID("request-b"), ports.RequestID("request-c")
	observe := func(ids ...ports.RequestID) {
		t.Helper()
		put("action_items", ports.ActionObservation{RunID: &run, Generation: &generation, ObservedAt: &now, Questions: ids})
		p.CaptureParentNotifications(nil, now)
	}
	observe(a, b)
	first := begin(ports.NoticeParentInput, "等待人工确认")
	restart()
	observe(b, a)
	if len(p.Notifications) != 2 || p.Notifications[first.Notice.ID].Notice.State != ports.NoticeUnknown {
		t.Fatal("reordered facts repeated an uncertain delivery")
	}
	observe(a, c)
	second := begin(ports.NoticeParentInput, "等待人工确认")
	if second.Notice.Body != first.Notice.Body {
		t.Fatal("this substitution should change the facts while preserving the summary")
	}
	observe(a)
	third := begin(ports.NoticeParentInput, "宿主检查", "批准或拒绝")
	if third.Notice.ID == second.Notice.ID {
		t.Fatal("removing a request retained the old signal")
	}
	now = now.Add(time.Minute)
	store.now = now
	put("state_at", now) // A new authoritative transition, with identical facts.
	observe(a)
	fourth := begin(ports.NoticeParentInput, "宿主检查", "批准或拒绝")
	if fourth.Notice.ID == third.Notice.ID {
		t.Fatal("reopened decision was consumed by an earlier occurrence")
	}
}

func TestActionableNoticeSignalParentLegacyReceipts(t *testing.T) {
	for _, state := range []ports.NoticeState{ports.NoticeSent, ports.NoticeUnknown} {
		for _, tc := range []struct {
			name            string
			initialInterval time.Duration
			previous        bool
		}{
			{"fixed_interval", time.Minute, false},
			{"shortened_after_upgrade", 10 * time.Minute, false},
			{"overlapping_legacy_windows", time.Minute, true},
		} {
			t.Run(string(state)+"/"+tc.name, func(t *testing.T) {
				testParentLegacyReceipts(t, state, tc.initialInterval, tc.previous)
			})
		}
	}
}

func testParentLegacyReceipts(t *testing.T, state ports.NoticeState, initialInterval time.Duration, previous bool) {
	const session = "00000000-0000-0000-0000-000000000001"
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	start := now.Add(-time.Hour)
	p := Parent{Backend: "local", ParentSnapshot: ports.ParentSnapshot{
		Task: ports.TaskBinding{ID: "parent", Owner: "fixture"}, Status: "running", Epoch: 1,
		Children: []ports.ChildSnapshot{{Task: ports.TaskBinding{ID: "child", ChildName: "build"}, State: "running", RunID: new(ports.RunID("run-one"))}},
	}, State: Object{"origin": Document(`["codex","00000000-0000-0000-0000-000000000001"]`)}}
	p.Final.State = "pending"
	body := "ATO 父任务 parent。子任务已通过 0/1，运行 1，排队 0，受阻或待处理 0，未知 0。最终验收 pending。"
	store := &activityNoticeStore{parent: &p, now: now, allow: true}
	box := ParentOutbox{Store: store}
	finish := func(a ports.NoticeAttempt, message string) {
		t.Helper()
		ok, err := box.Finish(t.Context(), a, ports.QueueReceipt{AttemptID: a.AttemptID, Binding: a.Binding,
			Target: session, MessageID: message})
		if err != nil || !ok {
			t.Fatalf("legacy receipt: %t, %v", ok, err)
		}
	}
	p.Notifications = make(map[ports.NoticeID]ParentNotification)
	origin := p.noticeOrigin()
	sendLegacy := func(interval time.Duration, summary, message string) ports.NoticeAttempt {
		t.Helper()
		key := ports.ProgressKey("parent", start, store.now, interval) + ":" + string(Digest([]byte(summary)))
		id := ports.NoticeID("notice-" + string(Digest([]byte(key)))[:32])
		p.Notifications[id] = ParentNotification{
			Owner: p.Task.Owner, Epoch: p.Epoch, Progress: &ParentProgress{Created: start},
			Notice: ports.Notification{ID: id, Kind: ports.NoticeProgress, TaskID: p.Task.ID, DedupeKey: key,
				Target: origin.SessionID, Origin: origin, Repository: p.noticeRepository(""), Body: summary, State: ports.NoticePending},
		}
		claim, err := box.Claim(t.Context(), p.Notifications[id].Notice)
		if err != nil || claim == nil {
			t.Fatalf("legacy claim: %+v, %v", claim, err)
		}
		a, err := box.Begin(t.Context(), *claim, nil)
		if err != nil || a == nil || a.Notice.Body != summary || !a.Notice.CreatedAt.IsZero() || !a.StartedAt.Equal(store.now) {
			t.Fatalf("legacy send intent: %+v, %v", a, err)
		}
		if state == ports.NoticeSent {
			finish(*a, message)
		}
		return *a
	}
	var older ports.NoticeID
	if previous {
		p.Children[0].State = "queued"
		queued := "ATO 父任务 parent。子任务已通过 0/1，运行 0，排队 1，受阻或待处理 0，未知 0。最终验收 pending。"
		older = sendLegacy(10*time.Minute, queued, "00000000-0000-0000-0000-000000000003").Notice.ID
		store.now = store.now.Add(time.Minute)
		p.Children[0].State = "running"
	}
	const receipt = "00000000-0000-0000-0000-000000000002"
	a := sendLegacy(initialInterval, body, receipt)
	id, legacyCount := a.Notice.ID, len(p.Notifications)
	var saved string
	sample := func() {
		t.Helper()
		reader := func(context.Context, ports.ParentSnapshot) []ports.MemberActivity { return nil }
		err := SampleParentProgress(t.Context(), time.Minute, ports.NotificationNormal, nil, []ports.ParentActivityReader{reader},
			func(_ context.Context, write bool, visit func(*Parent, time.Time, time.Time, func(*Parent) error) error) error {
				return visit(&p, start, store.now, func(current *Parent) error {
					if !write {
						t.Fatal("saved a checkpoint during the read preflight")
					}
					var err error
					saved, err = current.EncodeState()
					return err
				})
			})
		if err != nil {
			t.Fatal(err)
		}
	}
	restart := func() {
		t.Helper()
		state, err := Decode[Object](saved)
		if err != nil {
			t.Fatal(err)
		}
		p.Notifications = Get[map[ports.NoticeID]ParentNotification](Get[Object](state, "receipt_outbox"), ParentNoticeField)
	}
	store.now = store.now.Add(time.Minute)
	sample()
	if saved == "" || len(p.Notifications) != legacyCount || p.Notifications[id].Notice.State != state {
		t.Fatal("first compatible capture must persist a checkpoint without repeating delivery")
	}
	restart()
	if p.Notifications[id].ProgressBaseline != p.progressCheckpoint() ||
		older != "" && (p.Notifications[older].ProgressBaseline != "" || p.Notifications[older].Notice.State != state) {
		t.Fatal("the baseline must bind to the latest legacy attempt")
	}
	if p.CaptureProgress(start, store.now, time.Minute, ports.NotificationNormal, nil) || p.Notifications[id].Notice.State != state {
		t.Fatal("upgrading the checkpoint repeated the previous parent delivery")
	}
	store.now = store.now.Add(time.Minute)
	p.Children[0].RunID = new(ports.RunID("run-two"))
	sample()
	restart()
	if len(p.Notifications) != legacyCount+1 || p.Notifications[id].Notice.State != state {
		t.Fatal("new member run with unchanged aggregate was absorbed by the legacy delivery")
	}
	for nextID, next := range p.Notifications {
		if nextID == id || nextID == older {
			continue
		}
		claim, err := box.Claim(t.Context(), next.Notice)
		if err != nil || claim == nil {
			t.Fatalf("replacement run claim: %+v, %v", claim, err)
		}
		newAttempt, err := box.Begin(t.Context(), *claim, nil)
		if err != nil || newAttempt == nil || newAttempt.Notice.Body != body {
			t.Fatalf("replacement run intent: %+v, %v", newAttempt, err)
		}
	}
	store.now = store.now.Add(time.Minute)
	if state == ports.NoticeUnknown {
		finish(a, receipt)
	}
	sample()
	if len(p.Notifications) != legacyCount+1 {
		t.Fatal("same replacement run repeated its uncertain delivery")
	}
	p.Children[0].State = "passed"
	if !p.CaptureProgress(start, store.now, time.Minute, ports.NotificationNormal, nil) {
		t.Fatal("a real member transition did not supersede the legacy checkpoint")
	}
}

func TestActionableNoticeSignalReviewProducts(t *testing.T) {
	for _, name := range []string{"build", Final} {
		t.Run(name, func(t *testing.T) {
			now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
			at := now.Add(-time.Hour)
			run, gen := ports.RunID("run-same"), ports.Generation(2)
			member := ports.ChildSnapshot{Task: ports.TaskBinding{ID: "task-member", ChildName: name}, Generation: gen, RunID: &run, State: "running"}
			p := Parent{Backend: "local", ParentSnapshot: ports.ParentSnapshot{
				Task: ports.TaskBinding{ID: "parent", Owner: "fixture"}, Status: "running", Epoch: 1,
			}, State: Object{"origin": Document(`["codex","00000000-0000-0000-0000-000000000001"]`)}, Nodes: map[string]Object{name: {}}}
			if name == Final {
				p.Final = member
			} else {
				p.Children = []ports.ChildSnapshot{member}
			}
			store := &activityNoticeStore{parent: &p, now: now, allow: true}
			box := ParentOutbox{Store: store}
			check := ports.MemberNoticeCheck{Run: run, Generation: &gen, Event: 10, Attempt: 1}
			var last ports.NoticeAttempt
			capture := func(product string, want bool) {
				t.Helper()
				store.now = store.now.Add(time.Minute)
				check.Product = ports.ProductID("product-" + strings.Repeat(product, 64))
				check.Event++
				check.Attempt++
				if err := p.Nodes[name].Set("notice_check", check); err != nil {
					t.Fatal(err)
				}
				if p.CaptureProgress(at, store.now, time.Minute, ports.NotificationNormal, nil) != want {
					t.Fatalf("capture %s, expected %t", product, want)
				}
				if !want {
					return
				}
				for _, n := range p.Notifications {
					if n.Notice.State != ports.NoticePending {
						continue
					}
					c, err := box.Claim(t.Context(), n.Notice)
					if err != nil || c == nil {
						t.Fatalf("product claim: %v", err)
					}
					a, err := box.Begin(t.Context(), *c, nil)
					if err != nil || a == nil || !strings.Contains(a.Notice.Body, "宿主检查通过") || a.Notice.ID == last.Notice.ID {
						t.Fatalf("product intent: %+v, %v", a, err)
					}
					last = *a
					return
				}
				t.Fatal("missing product intent")
			}
			capture("a", true)
			first := last
			capture("a", false)
			capture("b", true)
			capture("b", false)
			if len(p.Notifications) != 2 || p.Notifications[first.Notice.ID].Notice.State != ports.NoticeUnknown {
				t.Fatal("new product superseded the first uncertain receipt")
			}
		})
	}
}

func TestActionableNoticeSignalClusterHostLease(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	run := ports.RunID("run-host")
	child := ports.ChildSnapshot{Task: ports.TaskBinding{ID: "member", ChildName: "verify"}, State: "blocked", RunID: &run}
	node := Object{}
	p := Parent{Backend: "cluster", ParentSnapshot: ports.ParentSnapshot{
		Task: ports.TaskBinding{ID: "root", Owner: "fixture"}, Status: "blocked", Epoch: 1, Children: []ports.ChildSnapshot{child},
	}, State: Object{"origin": Document(`["codex","00000000-0000-0000-0000-000000000001"]`)}, Nodes: map[string]Object{"verify": node}}
	p.Final.State = "pending"
	if err := node.Set("error", ports.ErrHostCheckHandoffPending); err != nil {
		t.Fatal(err)
	}
	store := &activityNoticeStore{parent: &p, now: now, allow: true}
	box := ParentOutbox{Store: store}
	h := ports.HostCheckGuidance{State: ports.HostHandoffPending, Open: 23, OriginRun: &run, Phase: "waiting_host", Owner: ports.ProcessCheck}
	sample := func(count int) ports.Notification {
		t.Helper()
		if err := node.Set("host_check_guidance", h); err != nil {
			t.Fatal(err)
		}
		p.CaptureParentNotifications(nil, store.now)
		if len(p.Notifications) != count {
			t.Fatalf("handoff state %s: got %d notices, want %d", h.State, len(p.Notifications), count)
		}
		for _, n := range p.Notifications {
			if n.Notice.State == ports.NoticePending {
				return n.Notice
			}
		}
		return ports.Notification{}
	}
	waiting := sample(1)
	claim, err := box.Claim(t.Context(), waiting)
	if err != nil || claim == nil {
		t.Fatalf("waiting claim: %+v %v", claim, err)
	}
	h.State, h.Phase = ports.HostHandoffClaimed, "host_check_claimed"
	h.LeaseUntil, h.Assignee = new(now.Add(time.Minute)), &ports.NodeBinding{Node: "checker"}
	claimed := sample(2)
	h.Phase = "host_check_running"
	if current := sample(2); current.ID != claimed.ID {
		t.Fatal("process start changed the incident")
	}
	leaseClaim, err := box.Claim(t.Context(), claimed)
	if err != nil || leaseClaim == nil {
		t.Fatalf("lease claim: %+v %v", leaseClaim, err)
	}
	if a, err := box.Begin(t.Context(), *leaseClaim, nil); err != nil || a == nil {
		t.Fatalf("current lease intent: %+v %v", a, err)
	}
	store.now = now.Add(time.Minute)
	if a, err := box.Begin(t.Context(), *claim, nil); err != nil || a != nil {
		t.Fatalf("expired initial instruction reached send intent: %+v %v", a, err)
	}
	current := sample(3)
	if current.ID == waiting.ID || !strings.Contains(current.Body, "prior execution reconciliation") {
		t.Fatalf("missing reconciliation: %s", current.Body)
	}
	claim, err = box.Claim(t.Context(), current)
	if err != nil || claim == nil {
		t.Fatalf("expired lease claim: %+v %v", claim, err)
	}
	a, err := box.Begin(t.Context(), *claim, nil)
	if err != nil || a == nil || !strings.Contains(a.Notice.Body, "Reconcile the expired execution") {
		t.Fatalf("expired lease intent: %+v %v", a, err)
	}
	h = h.At(store.now)
	sample(3)
}
