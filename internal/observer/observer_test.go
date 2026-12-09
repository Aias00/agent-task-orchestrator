package observer

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

const (
	session = "11111111-1111-4111-8111-111111111111"
	message = "22222222-2222-4222-8222-222222222222"
)

type memoryOutbox struct {
	ports.Outbox
	row        ports.Notification
	chain      []string
	witness    *ports.ParentNoticeWitness
	closed     bool
	finishLost bool
}

func (m *memoryOutbox) Pending(context.Context) ([]ports.Notification, error) {
	if m.row.State != ports.NoticePending {
		return nil, nil
	}
	return []ports.Notification{m.row}, nil
}

func (m *memoryOutbox) Claim(_ context.Context, n ports.Notification) (*ports.NoticeClaim, error) {
	m.chain = append(m.chain, "claim")
	if m.row.State != ports.NoticePending || n.ID != m.row.ID {
		return nil, nil
	}
	m.row.State = ports.NoticeClaimed
	return &ports.NoticeClaim{Notice: m.row, Token: "claim-1", Binding: "binding"}, nil
}

func (m *memoryOutbox) Begin(_ context.Context, c ports.NoticeClaim, w *ports.ParentNoticeWitness) (*ports.NoticeAttempt, error) {
	m.chain = append(m.chain, "begin")
	m.witness = w
	if m.closed {
		m.row.State = ports.NoticeCancelled
		return nil, nil
	}
	if c.Notice.Kind == ports.NoticeParent && w == nil {
		m.row.State = ports.NoticePending
		return nil, nil
	}
	m.row.State = ports.NoticeUnknown
	return &ports.NoticeAttempt{Notice: m.row, AttemptID: "attempt-1", Binding: c.Binding}, nil
}

func (m *memoryOutbox) Finish(_ context.Context, a ports.NoticeAttempt, r ports.QueueReceipt) (bool, error) {
	m.chain = append(m.chain, "finish")
	if m.finishLost {
		return false, errors.New("injected I/O failure")
	}
	if m.row.State != ports.NoticeUnknown || !validReceipt(a, &r) {
		return false, nil
	}
	m.row.State = ports.NoticeSent
	return true, nil
}

func (m *memoryOutbox) DisposeBeforeSend(_ context.Context, _ ports.NoticeClaim, state ports.NoticeState, _ *ports.ErrorCode) (bool, error) {
	m.chain = append(m.chain, "dispose")
	if m.row.State != ports.NoticeClaimed {
		return false, nil
	}
	m.row.State = state
	return true, nil
}

type senderFunc func(context.Context, ports.NoticeAttempt) (*ports.QueueReceipt, error)

func (f senderFunc) Send(ctx context.Context, a ports.NoticeAttempt) (*ports.QueueReceipt, error) {
	return f(ctx, a)
}

type taskFixture struct {
	TaskReader
	row ports.TaskRecord
}

func (f taskFixture) Task(context.Context, ports.TaskID) (ports.TaskRecord, error) { return f.row, nil }

type parentFixture struct {
	p ports.ParentSnapshot
}

func (f parentFixture) ResolveMember(_ context.Context, id ports.TaskID) (*ports.TaskBinding, error) {
	return &ports.TaskBinding{ID: id, ParentID: &f.p.Task.ID}, nil
}

func (f parentFixture) Parent(context.Context, ports.TaskID) (ports.ParentSnapshot, error) {
	return f.p, nil
}

type watchdogFixture struct {
	ports.WatchdogTx
	s ports.WatchdogSample
	a ports.WatchdogAlert
}

func (f watchdogFixture) ReadWatchdog(context.Context, ports.TaskID) (*ports.WatchdogSample, []ports.WatchdogAlert, error) {
	return &f.s, []ports.WatchdogAlert{f.a}, nil
}

func TestDeliveryGatesAndRestart(t *testing.T) {
	cases := []struct {
		name                             string
		kind                             ports.NoticeKind
		badTarget, muted, questionClosed bool
		parentStop, mirror, badProduct   bool
		notifying                        bool
		ambiguous, finishLost            bool
		state                            ports.NoticeState
		chain                            []string
	}{
		{name: "completion", kind: ports.NoticeCompletion, state: ports.NoticeSent, chain: []string{"claim", "begin", "send", "finish"}},
		{name: "failure", kind: ports.NoticeFailure, state: ports.NoticeSent, chain: []string{"claim", "begin", "send", "finish"}},
		{name: "question", kind: ports.NoticeQuestion, state: ports.NoticeSent, chain: []string{"claim", "begin", "send", "finish"}},
		{name: "question closed at begin", kind: ports.NoticeQuestion, questionClosed: true, state: ports.NoticeCancelled, chain: []string{"claim", "begin"}},
		{name: "watchdog", kind: ports.NoticeWatchdog, state: ports.NoticeSent, chain: []string{"claim", "begin", "send", "finish"}},
		{name: "parent current product", kind: ports.NoticeParent, state: ports.NoticeSent, chain: []string{"claim", "begin", "send", "finish"}},
		{name: "parent notifying before restart", kind: ports.NoticeParent, notifying: true, state: ports.NoticeSent, chain: []string{"claim", "dispose", "claim", "begin", "send", "finish"}},
		{name: "parent STOP", kind: ports.NoticeParent, parentStop: true, state: ports.NoticeCancelled, chain: []string{"claim", "begin"}},
		{name: "mirror parent", kind: ports.NoticeParent, mirror: true, state: ports.NoticeCancelled, chain: []string{"claim", "dispose"}},
		{name: "parent product changed", kind: ports.NoticeParent, badProduct: true, state: ports.NoticeCancelled, chain: []string{"claim", "begin"}},
		{name: "wrong valid session", kind: ports.NoticeCompletion, badTarget: true, state: ports.NoticeUnsupported, chain: []string{"claim", "dispose"}},
		{name: "muted repo", kind: ports.NoticeFailure, muted: true, state: ports.NoticeMuted, chain: []string{"claim", "dispose"}},
		{name: "receipt for wrong attempt", kind: ports.NoticeCompletion, ambiguous: true, state: ports.NoticeUnknown, chain: []string{"claim", "begin", "send"}},
		{name: "lost finish", kind: ports.NoticeFailure, finishLost: true, state: ports.NoticeUnknown, chain: []string{"claim", "begin", "send", "finish"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target, origin := session, session
			if tc.badTarget {
				target = message
			}
			n := ports.Notification{ID: "notice", TaskID: "final", Kind: tc.kind, Target: &target,
				Repository: ports.Repository{Key: "fixture"}, State: ports.NoticePending,
				Origin: ports.SubmissionOrigin{Kind: "codex", SessionID: &origin}}
			p := ports.ParentSnapshot{Task: ports.TaskBinding{ID: "parent"}, Epoch: 8, Status: "completed", Stop: tc.parentStop,
				Final:    ports.ChildSnapshot{Task: ports.TaskBinding{ID: n.TaskID}, State: "passed", Artifact: &ports.DependencyProduct{Commit: "commit"}},
				Document: []byte(`{"backend":"local","origin":["codex","11111111-1111-4111-8111-111111111111"],"product":{"commit":"commit"}}`)}
			role := LocalAuthority
			switch n.Kind {
			case ports.NoticeParent:
				n.Origin.Kind = "child_task"
				n.DedupeKey = "task-completed:parent:commit"
				if tc.notifying {
					p.Status = "notifying"
				}
				if tc.badProduct {
					p.Final.Artifact.Commit = "other"
				}
				if tc.mirror {
					role = NodeAuthority
				}
			case ports.NoticeQuestion:
				n.DedupeKey = "question:request-1"
			case ports.NoticeWatchdog:
				n.DedupeKey = "watchdog:alert-1"
			}
			box := &memoryOutbox{row: n, closed: tc.questionClosed || tc.parentStop || tc.badProduct, finishLost: tc.finishLost}
			now := time.Now()
			d := Dependencies{Role: role, Parents: parentFixture{p}, Outbox: box,
				Rows: taskFixture{row: ports.TaskRecord{Summary: ports.TaskSummary{State: "completed"}}},
				Watchdog: watchdogFixture{s: ports.WatchdogSample{At: now, Detail: []byte(`{"observer_progress":"fixture"}`)},
					a: ports.WatchdogAlert{ID: "alert-1", State: "active", LastSeenAt: now}},
				Policy: func(context.Context, *ports.RepoKey) (ports.NotificationPolicy, error) {
					p := ports.NotificationPolicy{Enabled: true}
					if tc.muted {
						p.Muted = []ports.RepoKey{"fixture"}
					}
					return p, nil
				},
				Sender: senderFunc(func(_ context.Context, a ports.NoticeAttempt) (*ports.QueueReceipt, error) {
					box.chain = append(box.chain, "send")
					if box.row.State != ports.NoticeUnknown {
						t.Fatal("sender ran before durable begin")
					}
					r := &ports.QueueReceipt{AttemptID: a.AttemptID, Binding: a.Binding, Target: *a.Notice.Target, MessageID: message}
					if tc.ambiguous {
						r.AttemptID = "another-attempt"
					}
					return r, nil
				})}
			s := Schedule{ReadTimeout: time.Second, SendTimeout: time.Second, Sample: time.Minute}
			o := &Observer{d: d, s: s, report: ports.ObserverReport{Counts: make(map[ports.NoticeState]int64)}}
			o.dispatch(context.Background())
			if tc.notifying {
				if box.row.State != ports.NoticePending {
					t.Fatalf("notifying completion was consumed: %s", box.row.State)
				}
				p.Status = "completed"
				d.Parents = parentFixture{p}
			}
			restarted := &Observer{d: d, s: s, report: ports.ObserverReport{Counts: make(map[ports.NoticeState]int64)}}
			if tc.notifying {
				restarted.dispatch(context.Background())
			}
			restarted.dispatch(context.Background())
			if !slices.Equal(box.chain, tc.chain) || box.row.State != tc.state {
				t.Fatalf("chain %v, state %s", box.chain, box.row.State)
			}
			if tc.kind == ports.NoticeParent && tc.state == ports.NoticeSent &&
				!reflect.DeepEqual(box.witness, &ports.ParentNoticeWitness{ParentID: "parent", FinalID: "final", Commit: "commit", Target: target, Epoch: 8}) {
				t.Fatal("missing exact parent witness")
			}
			if (tc.parentStop || tc.badProduct) && box.witness != nil {
				t.Fatalf("stale parent completion produced a witness: %+v", box.witness)
			}
		})
	}
}

type execFunc func(context.Context, ports.ExecRequest, ports.ExecHooks) (ports.ProcessResult, error)

func (f execFunc) Run(ctx context.Context, r ports.ExecRequest, h ports.ExecHooks) (ports.ProcessResult, error) {
	return f(ctx, r, h)
}

func TestQueueReceipt(t *testing.T) {
	const line = "Queued message " + message + " for thread " + session
	const other = "Queued message " + session + " for thread " + message
	for _, tc := range []struct {
		name, out string
		exit      int
		ok        bool
	}{
		{name: "valid", out: line + ".\n", ok: true},
		{name: "empty"},
		{name: "duplicate", out: line + "\n" + line},
		{name: "same-message-and-target", out: "Queued message " + session + " for thread " + session},
		{name: "wrong-target", out: other},
		{name: "mixed-targets", out: line + "\n" + other},
		{name: "malformed-id", out: "Queued message broken for thread " + session},
		{name: "nonzero-with-receipt", out: line, exit: 1},
		{name: "prose", out: "acknowledged"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := session
			sender, err := NewQueueSender(QueueConfig{Binary: "/fixture/codex", CodexHome: "/fixture/home", Directory: "/fixture",
				VerifySession: func(_ context.Context, home, id string) (bool, error) {
					return home == "/fixture/home" && id == session, nil
				},
				Exec: execFunc(func(_ context.Context, req ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
					if !slices.Equal(req.Env, []string{"CODEX_HOME=/fixture/home"}) || req.Argv[3] != session {
						t.Fatalf("unexpected queue invocation: %v", req.Argv)
					}
					return ports.ProcessResult{Stdout: []byte(tc.out), ExitCode: &tc.exit}, nil
				})})
			if err != nil {
				t.Fatal(err)
			}
			got, err := sender.Send(t.Context(), ports.NoticeAttempt{Notice: ports.Notification{Target: &target, State: ports.NoticeUnknown},
				AttemptID: "attempt-1", Binding: "binding"})
			if tc.ok {
				if err != nil || got == nil || got.Target != target || got.MessageID != message || got.AttemptID != "attempt-1" || got.Binding != "binding" {
					t.Fatalf("wrong confirmation: %+v, %v", got, err)
				}
			} else if err == nil || got != nil {
				t.Fatalf("invalid queue reply confirmed: %+v, %v", got, err)
			}
		})
	}
}

func TestAlertReductionPreservesHistory(t *testing.T) {
	run := ports.RunID("run-1")
	v := ports.WatchdogSample{Task: ports.TaskBinding{ID: "task-fixture"}, Run: &ports.RunBinding{RunID: run},
		At: time.Unix(100, 0), State: ports.ObservationUnavailable}
	history := []ports.WatchdogAlert{
		{ID: "scope", Kind: scopeChanged, State: "active", RunID: &run},
		{ID: "old", Kind: executionUnverified, State: "resolved", RunID: &run},
	}
	first := reduceAlerts(v, sampleDetail{}, history, map[string]bool{unhandledFailure: true}, true)
	if len(first) != 1 || first[0].Kind != unhandledFailure || first[0].ID == "old" {
		t.Fatal("failed evidence must leave historical alerts alone")
	}
	history = append(history, first...)
	v.At = v.At.Add(time.Second)
	second := reduceAlerts(v, sampleDetail{}, history, map[string]bool{unhandledFailure: true}, false)
	if len(second) != 1 || second[0].ID != first[0].ID || string(second[0].Detail) != string(first[0].Detail) {
		t.Fatal("repeat must preserve the original alert and baseline disposition")
	}
	v.State = ports.ObservationWitnessed
	third := reduceAlerts(v, sampleDetail{}, history, map[string]bool{}, false)
	if len(third) != 2 || third[0].ID != "scope" || third[0].State != "resolved" {
		t.Fatal("complete negative evidence must resolve the scope alert")
	}
}

type lockFunc func(context.Context, string, bool) (ports.FileLease, error)

func (f lockFunc) Acquire(ctx context.Context, path string, exclusive bool) (ports.FileLease, error) {
	return f(ctx, path, exclusive)
}

type leaseFunc func() error

func (f leaseFunc) Release() error { return f() }

type blockingOutbox struct {
	ports.Outbox
	enter chan struct{}
}

func (b blockingOutbox) Pending(ctx context.Context) ([]ports.Notification, error) {
	b.enter <- struct{}{}
	<-ctx.Done()
	return nil, ctx.Err()
}

type rowsWithoutTasks struct{ TaskReader }

func (rowsWithoutTasks) Tasks(context.Context, *ports.RepoKey) ([]ports.TaskRecord, error) {
	return nil, nil
}

type unusedInspector struct{ ProcessReader }
type unusedDiff struct{ DiffReader }
type unusedHistory struct{ HistoryReader }

func TestLifecycleOwnsCancellationAndLease(t *testing.T) {
	life, cancelLife := context.WithCancel(context.Background())
	defer cancelLife()
	enter := make(chan struct{}, 2)
	acquired := 0
	released := make(chan struct{}, 2)
	o, err := New(Dependencies{
		Role: NodeAuthority, Lifetime: life, LockPath: "/fixture/observer.lock",
		Process: ports.ProcessIdentity{PID: 11, Birth: "synthetic"},
		Locks: lockFunc(func(_ context.Context, path string, exclusive bool) (ports.FileLease, error) {
			if !exclusive || path != "/fixture/observer.lock" {
				return nil, errors.New("wrong lease binding")
			}
			acquired++
			return leaseFunc(func() error { released <- struct{}{}; return nil }), nil
		}),
		Rows: rowsWithoutTasks{}, Outbox: blockingOutbox{enter: enter}, History: unusedHistory{},
		Watchdog: watchdogFixture{}, Inspect: unusedInspector{}, Diff: unusedDiff{},
		Activity: func(ports.TaskID, ports.RunID) *time.Time { return nil },
		Policy: func(context.Context, *ports.RepoKey) (ports.NotificationPolicy, error) {
			return ports.NotificationPolicy{}, nil
		},
	}, Schedule{Poll: time.Hour, Sample: time.Hour, ReadTimeout: time.Hour, SendTimeout: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 2; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		v, err := o.StartObserver(ctx)
		cancel()
		if err != nil || !v.Current {
			t.Fatal("observer did not start")
		}
		if _, err = o.StartObserver(context.Background()); err != nil || acquired != i {
			t.Fatal("duplicate start acquired another lease")
		}
		select {
		case <-enter:
		case <-time.After(time.Second):
			t.Fatal("request cancellation stopped background polling")
		}
		stop, cancel := context.WithTimeout(context.Background(), time.Second)
		v, err = o.StopObserver(stop)
		cancel()
		if err != nil || v.Current || len(released) != i {
			t.Fatal("observer did not cancel and release before reporting stopped")
		}
	}
}

func TestAuthorityParentNoticeRoutesWithoutMemberAndUnknownIsNeverRetried(t *testing.T) {
	ctx := t.Context()
	target := session
	box := &memoryOutbox{row: ports.Notification{ID: "notice-1", TaskID: "parent", Kind: ports.NoticeParentBlocked,
		Target: &target, Origin: ports.SubmissionOrigin{Kind: "codex", SessionID: &target}, State: ports.NoticePending}}
	sends := 0
	o := &Observer{d: Dependencies{ParentOutbox: box,
		ParentPolicy: func(context.Context, ports.Repository) (ports.NotificationPolicy, error) {
			return ports.NotificationPolicy{Enabled: true}, nil
		},
		Sender: senderFunc(func(_ context.Context, a ports.NoticeAttempt) (*ports.QueueReceipt, error) {
			sends++
			if a.Notice.TaskID != "parent" || a.Notice.State != ports.NoticeUnknown {
				t.Fatalf("attempt %+v", a)
			}
			return nil, errors.New("lost reply")
		})}, s: Schedule{ReadTimeout: time.Second, SendTimeout: time.Second},
		report: ports.ObserverReport{Counts: map[ports.NoticeState]int64{}}}
	o.dispatchOutbox(ctx, box, true)
	o.dispatchOutbox(ctx, box, true)
	if sends != 1 || box.row.State != ports.NoticeUnknown || !slices.Equal(box.chain, []string{"claim", "begin"}) {
		t.Fatalf("parent dispatch sends=%d state=%s calls=%v", sends, box.row.State, box.chain)
	}
	box.row.State = ports.NoticePending
	box.row.Origin.Kind = "child_task"
	o.dispatchOutbox(ctx, box, true)
	if sends != 1 || box.row.State != ports.NoticeUnsupported {
		t.Fatalf("unbound origin sends=%d state=%s", sends, box.row.State)
	}
}

func TestAuthorityCodexQueueRecoversFromPreflightOutage(t *testing.T) {
	ctx := t.Context()
	target := session
	box := &memoryOutbox{row: ports.Notification{ID: "notice-queue", TaskID: "parent", Kind: ports.NoticeParentUnknown,
		Target: &target, Origin: ports.SubmissionOrigin{Kind: "codex", SessionID: &target}, State: ports.NoticePending}}
	ready, reachable, sends := false, true, 0
	queue, err := NewQueueSender(QueueConfig{Binary: "/fixture/codex", CodexHome: "/fixture/codex-home", Directory: "/fixture",
		VerifySession: func(_ context.Context, home, id string) (bool, error) {
			if home != "/fixture/codex-home" || id != target {
				t.Fatalf("verification addressed a different session: %s %s", home, id)
			}
			if !ready {
				return false, errors.New("synthetic index outage")
			}
			return reachable, nil
		}, Exec: execFunc(func(_ context.Context, req ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
			sends++
			if box.row.State != ports.NoticeUnknown || !slices.Equal(req.Argv[1:4], []string{"queue", "--thread", target}) {
				t.Fatalf("unexpected handoff: %v, state %s", req.Argv, box.row.State)
			}
			zero := 0
			return ports.ProcessResult{ExitCode: &zero, Stdout: []byte("Queued message " + message + " for thread " + session)}, nil
		})})
	if err != nil {
		t.Fatal(err)
	}
	d := Dependencies{ParentOutbox: box, Sender: queue,
		ParentPolicy: func(context.Context, ports.Repository) (ports.NotificationPolicy, error) {
			return ports.NotificationPolicy{Enabled: true}, nil
		}}
	s := Schedule{ReadTimeout: time.Second, SendTimeout: time.Second}
	o := &Observer{d: d, s: s, report: ports.ObserverReport{Counts: make(map[ports.NoticeState]int64)}}
	o.dispatchOutbox(ctx, box, true)
	if box.row.State != ports.NoticePending || !slices.Equal(box.chain, []string{"claim", "dispose"}) || sends != 0 {
		t.Fatalf("index outage made an attempt: %s %v %d", box.row.State, box.chain, sends)
	}
	ready = true
	o = &Observer{d: d, s: s, report: ports.ObserverReport{Counts: make(map[ports.NoticeState]int64)}}
	o.dispatchOutbox(ctx, box, true)
	o.dispatchOutbox(ctx, box, true)
	if box.row.State != ports.NoticeSent || sends != 1 {
		t.Fatalf("recovered queue state=%s sends=%d", box.row.State, sends)
	}
	box.row.State, reachable = ports.NoticePending, false
	o.dispatchOutbox(ctx, box, true)
	if box.row.State != ports.NoticeUnsupported || sends != 1 {
		t.Fatalf("unroutable target state=%s sends=%d", box.row.State, sends)
	}
	box.row.State, box.row.Origin.Kind, reachable = ports.NoticePending, "dsh", true
	o.dispatchOutbox(ctx, box, true)
	if box.row.State != ports.NoticeUnsupported || sends != 1 {
		t.Fatalf("DSH origin reached the Codex route: state=%s sends=%d", box.row.State, sends)
	}
}

type occupiedQueue struct {
	occupied map[string]bool
	leased   bool
	probes   int
	failed   bool
}
type testSlot struct{ queue *occupiedQueue }

func (l testSlot) Release() error { l.queue.leased = false; return nil }

func (q *occupiedQueue) AcquireQueueSlot(_ context.Context, target string) (ports.FileLease, error) {
	q.probes++
	if q.failed {
		return nil, errors.New("queue read failed")
	}
	if q.occupied[target] {
		return nil, nil
	}
	q.leased = true
	return testSlot{q}, nil
}

func (q *occupiedQueue) Send(_ context.Context, a ports.NoticeAttempt) (*ports.QueueReceipt, error) {
	target := *a.Notice.Target
	if !q.leased || q.occupied[target] {
		return nil, errors.New("attempted to stack queued messages")
	}
	q.occupied[target] = true
	return &ports.QueueReceipt{AttemptID: a.AttemptID, Binding: a.Binding, Target: target, MessageID: "33333333-3333-4333-8333-333333333333"}, nil
}

type multipleOutbox struct {
	*memoryOutbox
	rows []*memoryOutbox
}

func (m *multipleOutbox) Pending(ctx context.Context) (out []ports.Notification, err error) {
	for _, b := range m.rows {
		rows, _ := b.Pending(ctx)
		out = append(out, rows...)
	}
	return
}
func (m *multipleOutbox) Claim(ctx context.Context, n ports.Notification) (*ports.NoticeClaim, error) {
	for _, b := range m.rows {
		if b.row.ID == n.ID {
			m.memoryOutbox = b
			return b.Claim(ctx, n)
		}
	}
	return nil, nil
}

func TestBusyQueueDrainsOnlyCurrentNotices(t *testing.T) {
	q := &occupiedQueue{occupied: map[string]bool{session: true}}
	box := &multipleOutbox{}
	for i, target := range []string{session, session, session, message} {
		n := ports.Notification{ID: ports.NoticeID(string(rune('a' + i))), TaskID: "task", Target: &target,
			State: ports.NoticePending, Kind: ports.NoticeCompletion, Origin: ports.SubmissionOrigin{Kind: "codex", SessionID: &target}}
		box.rows = append(box.rows, &memoryOutbox{row: n, closed: i == 0})
	}
	o := Observer{d: Dependencies{Outbox: box, Sender: q, Policy: func(context.Context, *ports.RepoKey) (ports.NotificationPolicy, error) {
		return ports.NotificationPolicy{Enabled: true}, nil
	}}, s: Schedule{ReadTimeout: time.Second, SendTimeout: time.Second}, report: ports.ObserverReport{Counts: map[ports.NoticeState]int64{}}}
	for range 3 {
		o.dispatch(t.Context())
	}
	if q.probes != 4 || box.rows[3].row.State != ports.NoticeSent || box.rows[1].row.State != ports.NoticePending || q.leased {
		t.Fatalf("busy target interfered with dispatch: probes %d, rows %v", q.probes, box.rows)
	}
	delete(q.occupied, session)
	q.failed = true
	o.dispatch(t.Context())
	if box.rows[0].row.State != ports.NoticePending {
		t.Fatal("probe failure crossed Begin")
	}
	q.failed = false
	o.dispatch(t.Context())
	if box.rows[0].row.State != ports.NoticeCancelled || box.rows[1].row.State != ports.NoticeSent || box.rows[2].row.State != ports.NoticePending {
		t.Fatal("queue becoming available did not revalidate the old notice and send one current notice")
	}
	delete(q.occupied, session)
	o.dispatch(t.Context())
	if box.rows[2].row.State != ports.NoticeSent || q.leased {
		t.Fatal("second current notice lost")
	}
}
