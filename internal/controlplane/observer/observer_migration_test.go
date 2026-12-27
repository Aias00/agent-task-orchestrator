package observer

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
)

type observerSampleRows struct {
	TaskReader
	inventory []ports.TaskRecord
	row       ports.TaskRecord
	run       *ports.RunRecord
	checks    ports.CheckProgress
	readRuns  []ports.TaskID
}

func (r *observerSampleRows) Tasks(context.Context, *ports.RepoKey) ([]ports.TaskRecord, error) {
	return r.inventory, nil
}

func (r *observerSampleRows) Task(_ context.Context, id ports.TaskID) (ports.TaskRecord, error) {
	if r.row.Summary.Task.ID != id {
		return ports.TaskRecord{}, errors.New("unexpected fixture task")
	}
	return r.row, nil
}

func (r *observerSampleRows) Runs(_ context.Context, id ports.TaskID) ([]ports.RunRecord, error) {
	r.readRuns = append(r.readRuns, id)
	if id == r.row.Summary.Task.ID && r.run != nil {
		return []ports.RunRecord{*r.run}, nil
	}
	return nil, nil
}

func (*observerSampleRows) Events(context.Context, ports.TaskID, *ports.EventID, int) ([]ports.Event, error) {
	return nil, nil
}

func (r *observerSampleRows) ReadCheckProgress(context.Context, ports.TaskID, ports.RunID) (ports.CheckProgress, error) {
	return r.checks, nil
}

type observerSampleLedger struct {
	sample  *ports.WatchdogSample
	alerts  []ports.WatchdogAlert
	notices []ports.Notification
}

func (s *observerSampleLedger) ReadWatchdog(context.Context, ports.TaskID) (*ports.WatchdogSample, []ports.WatchdogAlert, error) {
	return s.sample, slices.Clone(s.alerts), nil
}

func (s *observerSampleLedger) SaveWatchdog(_ context.Context, v ports.WatchdogSample, updates []ports.WatchdogAlert) error {
	s.sample = &v
	for _, update := range updates {
		i := slices.IndexFunc(s.alerts, func(a ports.WatchdogAlert) bool { return a.ID == update.ID })
		if i < 0 {
			update.NotificationState = "pending" // SQLite default before an outbox row exists.
			s.alerts = append(s.alerts, update)
		} else {
			s.alerts[i] = update
		}
	}
	return nil
}

func (s *observerSampleLedger) NoticeHistory(context.Context, ports.TaskID) ([]ports.Notification, error) {
	return slices.Clone(s.notices), nil
}

type observerAlertOutbox struct {
	ports.Outbox
	ledger *observerSampleLedger
}

func (s observerAlertOutbox) Enqueue(_ context.Context, n ports.Notification) error {
	s.ledger.notices = append(s.ledger.notices, n)
	return nil
}

type observerInspect func(context.Context, ports.ProcessIdentity) (ports.ProcessObservation, error)

func (f observerInspect) Inspect(ctx context.Context, id ports.ProcessIdentity) (ports.ProcessObservation, error) {
	return f(ctx, id)
}

type observerDiff func(context.Context, ports.Worktree, bool) (ports.DiffView, error)

func (f observerDiff) Diff(ctx context.Context, w ports.Worktree, full bool) (ports.DiffView, error) {
	return f(ctx, w, full)
}

func observerSampleFixture() (*Observer, *observerSampleRows, *observerSampleLedger) {
	task := ports.TaskBinding{ID: "task-fixture", Kind: ports.StandaloneTask}
	owner, started, target := ports.ProcessIdentity{PID: 211, Birth: "fixture"}, time.Now().Add(-time.Hour), session
	rows := &observerSampleRows{row: ports.TaskRecord{Revision: 1, Summary: ports.TaskSummary{Task: task, State: "running", Updated: started},
		Origin: ports.SubmissionOrigin{Kind: "codex", SessionID: &target}},
		run: &ports.RunRecord{Binding: ports.RunBinding{Task: task, RunID: "run-fixture"}, State: ports.RunRunning, Executor: &owner, StartedAt: &started}}
	ledger := &observerSampleLedger{}
	o := &Observer{d: Dependencies{Rows: rows, Watchdog: ledger, History: ledger, Outbox: observerAlertOutbox{ledger: ledger},
		Policy: func(context.Context, *ports.RepoKey) (ports.NotificationPolicy, error) {
			return ports.NotificationPolicy{}, nil
		},
		Inspect: observerInspect(func(_ context.Context, id ports.ProcessIdentity) (ports.ProcessObservation, error) {
			return ports.ProcessObservation{Identity: id, Disposition: ports.ProcessLive}, nil
		}), Activity: func(ports.TaskID, ports.RunID) *time.Time { return nil },
	}, s: Schedule{Sample: 30 * time.Second, ReadTimeout: time.Second}}
	return o, rows, ledger
}

func TestObserverSamplesChildAndSkipsRetiredWorkflow(t *testing.T) {
	o, rows, ledger := observerSampleFixture()
	rows.row.Summary.Task.Kind, rows.row.Origin.Kind = ports.ChildTask, "child_task"
	retired := ports.TaskRecord{Summary: ports.TaskSummary{Task: ports.TaskBinding{ID: "retired"}}, Origin: ports.SubmissionOrigin{Kind: "workflow"}}
	rows.inventory = []ports.TaskRecord{retired, rows.row}
	o.d.Role = LocalAuthority
	o.sample(t.Context(), time.Now())
	if ledger.sample == nil || ledger.sample.Task.ID != rows.row.Summary.Task.ID || !slices.Equal(rows.readRuns, []ports.TaskID{ledger.sample.Task.ID, ledger.sample.Task.ID}) {
		t.Fatalf("sampling included retired workflow or missed child: sample=%+v reads=%+v", ledger.sample, rows.readRuns)
	}
}

func TestObserverQuietDayAndRestartAreReadOnly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o, rows, ledger := observerSampleFixture()
		start := time.Now()
		rows.inventory = []ports.TaskRecord{rows.row}
		check := func(want string) sampleDetail {
			t.Helper()
			d := readSampleDetail(ledger.sample)
			if d.Execution != want || len(ledger.alerts) != 0 || len(ledger.notices) != 0 || rows.run.State != ports.RunRunning || rows.row.Stop {
				t.Fatalf("unexpected sample or execution: detail=%+v alerts=%+v notices=%+v", d, ledger.alerts, ledger.notices)
			}
			rows.readRuns = nil
			return d
		}
		o.sample(t.Context(), start)
		check("active")
		const polls = 4
		for range polls {
			time.Sleep(o.s.Sample)
			o.sample(t.Context(), start)
			before := ledger.sample
			o.sample(t.Context(), start)
			if ledger.sample != before {
				t.Fatal("same sample timestamp rewrote observation")
			}
			check("quiet")
		}
		if d := readSampleDetail(ledger.sample); d.ActiveTime == nil || *d.ActiveTime != (polls*o.s.Sample).Seconds() {
			t.Fatalf("observed duration: %+v", d)
		}
		time.Sleep(30 * time.Minute)
		restart := time.Now()
		o = &Observer{d: o.d, s: o.s}
		o.sample(t.Context(), restart)
		check("active")
		time.Sleep(o.s.Sample)
		out := time.Now()
		o.d.Activity = func(ports.TaskID, ports.RunID) *time.Time { return &out }
		o.sample(t.Context(), restart)
		check("progressing")
	})
}

func TestObserverOwnerLossStaysUnknownAcrossRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o, rows, ledger := observerSampleFixture()
		start := time.Now()
		o.d.Inspect = observerInspect(func(_ context.Context, id ports.ProcessIdentity) (ports.ProcessObservation, error) {
			return ports.ProcessObservation{Identity: id, Disposition: ports.ProcessAbsent}, nil
		})
		sample := func(start time.Time) {
			t.Helper()
			if err := o.sampleTask(t.Context(), rows.row, start); err != nil {
				t.Fatal(err)
			}
		}
		sample(start)
		if len(ledger.alerts) != 0 {
			t.Fatal("single missed owner confirmed a loss")
		}
		time.Sleep(o.s.Sample)
		sample(start)
		if len(ledger.alerts) != 1 || ledger.alerts[0].Kind != executionUnverified || len(ledger.notices) != 1 {
			t.Fatalf("consecutive owner loss did not produce one notice: %+v %+v", ledger.alerts, ledger.notices)
		}
		id := ledger.alerts[0].ID
		ledger.alerts[0].NotificationState = string(ports.NoticeUnknown)
		ledger.notices[0].State = ports.NoticeUnknown
		time.Sleep(time.Hour)
		start = time.Now()
		o = &Observer{d: o.d, s: o.s}
		sample(start)
		now := time.Now()
		service := ports.ObserverReport{Current: true, StartedAt: &start, Heartbeat: &now}
		doc := presentation.Watchdog(rows.row, rows.run, ledger.sample, ledger.alerts, service, now)
		obs := doc["observation"].(map[string]any)
		last := obs["last_sample"].(map[string]any)
		if obs["state"] != "exited" || last["execution_verified"] != false || rows.run.State != ports.RunRunning || rows.row.Stop {
			t.Fatalf("owner exit was treated as verified execution or mutated the run: %+v", obs)
		}
		if len(ledger.alerts) != 1 || ledger.alerts[0].ID != id || ledger.alerts[0].NotificationState != "unknown" || len(ledger.notices) != 1 {
			t.Fatalf("restart duplicated or rewrote uncertain history: %+v %+v", ledger.alerts, ledger.notices)
		}
	})
}

func TestObserverDiffErrorRetryAlertAndHistoricalBaseline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o, rows, ledger := observerSampleFixture()
		start := time.Now()
		rows.row.Worktree = &ports.Worktree{Task: rows.row.Summary.Task}
		rows.run.Stage = json.RawMessage(`{"steps":[{"stage_id":"implement","step_id":"worker","state":"running","attempts":3}]}`)
		o.d.Inspect = observerInspect(func(_ context.Context, id ports.ProcessIdentity) (ports.ProcessObservation, error) {
			return ports.ProcessObservation{Identity: id, Disposition: ports.ProcessAbsent}, nil
		})
		o.d.Diff = observerDiff(func(context.Context, ports.Worktree, bool) (ports.DiffView, error) {
			return ports.DiffView{}, errors.New("synthetic diff failure")
		})
		sample := func() {
			t.Helper()
			if err := o.sampleTask(t.Context(), rows.row, start); err != nil {
				t.Fatal(err)
			}
		}
		sample()
		doc := presentation.Watchdog(rows.row, rows.run, ledger.sample, ledger.alerts, ports.ObserverReport{}, time.Now())
		if doc["sample_error"] != nil || doc["diff_error"] != "DIFF_UNAVAILABLE" || len(ledger.alerts) != 1 || ledger.alerts[0].Kind != "EXECUTION_FAILURE_RETRY" {
			t.Fatalf("an unavailable diff erased valid sample facts: %+v", doc)
		}
		time.Sleep(time.Minute)
		sample()
		if len(ledger.alerts) != 2 || ledger.alerts[1].Kind != executionUnverified {
			t.Fatalf("second sample should confirm owner loss: %+v", ledger.alerts)
		}
		rows.row.Summary.State, rows.run.State = "blocked", ports.RunSettled
		rows.run.Stage = nil
		*ledger = observerSampleLedger{}
		sample()
		if len(ledger.alerts) != 1 || ledger.alerts[0].Kind != unhandledFailure || len(ledger.notices) != 0 {
			t.Fatalf("historical baseline: alerts %+v notices %+v", ledger.alerts, ledger.notices)
		}
		doc = presentation.Watchdog(rows.row, rows.run, ledger.sample, ledger.alerts, ports.ObserverReport{}, time.Now())
		notification := doc["alerts"].([]map[string]any)[0]["notification"].(map[string]any)
		if notification["state"] != "baseline_only" {
			t.Fatalf("incorrect baseline notification: %+v", notification)
		}
	})
}

type observerParentReadError struct{ parentFixture }

func (observerParentReadError) Parent(context.Context, ports.TaskID) (ports.ParentSnapshot, error) {
	return ports.ParentSnapshot{}, &ports.APIError{Code: ports.ErrBusy}
}

type observerMultiOutbox struct {
	ports.Outbox
	boxes []*memoryOutbox
}

func (b observerMultiOutbox) Pending(context.Context) ([]ports.Notification, error) {
	var rows []ports.Notification
	for _, box := range b.boxes {
		rows = append(rows, box.row)
	}
	return rows, nil
}

func (b observerMultiOutbox) find(n ports.Notification) *memoryOutbox {
	for _, box := range b.boxes {
		if box.row.ID == n.ID {
			return box
		}
	}
	panic("unknown fixture notice")
}

func (b observerMultiOutbox) Claim(ctx context.Context, n ports.Notification) (*ports.NoticeClaim, error) {
	return b.find(n).Claim(ctx, n)
}

func (b observerMultiOutbox) Begin(ctx context.Context, c ports.NoticeClaim, w *ports.ParentNoticeWitness) (*ports.NoticeAttempt, error) {
	return b.find(c.Notice).Begin(ctx, c, w)
}

func (b observerMultiOutbox) Finish(ctx context.Context, a ports.NoticeAttempt, r ports.QueueReceipt) (bool, error) {
	return b.find(a.Notice).Finish(ctx, a, r)
}

func (b observerMultiOutbox) DisposeBeforeSend(ctx context.Context, c ports.NoticeClaim, state ports.NoticeState, reason *ports.ErrorCode) (bool, error) {
	return b.find(c.Notice).DisposeBeforeSend(ctx, c, state, reason)
}

func TestObserverParentReadFailureReleasesClaimAndContinues(t *testing.T) {
	target := session
	bad := &memoryOutbox{row: ports.Notification{ID: "bad", TaskID: "final", DedupeKey: "task-completed:parent:commit", Kind: ports.NoticeParent,
		State: ports.NoticePending, Target: &target, Origin: ports.SubmissionOrigin{Kind: "child_task"}}}
	good := &memoryOutbox{row: ports.Notification{ID: "good", TaskID: "standalone", Kind: ports.NoticeCompletion,
		State: ports.NoticePending, Target: &target, Origin: ports.SubmissionOrigin{Kind: "codex", SessionID: &target}}}
	var calls []ports.NoticeID
	box := observerMultiOutbox{boxes: []*memoryOutbox{bad, good}}
	o := &Observer{d: Dependencies{Role: LocalAuthority, Outbox: box,
		Parents: observerParentReadError{parentFixture{ports.ParentSnapshot{Task: ports.TaskBinding{ID: "parent"}}}},
		Policy: func(context.Context, *ports.RepoKey) (ports.NotificationPolicy, error) {
			return ports.NotificationPolicy{Enabled: true}, nil
		},
		Sender: senderFunc(func(_ context.Context, a ports.NoticeAttempt) (*ports.QueueReceipt, error) {
			calls = append(calls, a.Notice.ID)
			return &ports.QueueReceipt{AttemptID: a.AttemptID, Binding: a.Binding, Target: target, MessageID: message}, nil
		})}, s: Schedule{ReadTimeout: time.Second, SendTimeout: time.Second}, report: ports.ObserverReport{Counts: make(map[ports.NoticeState]int64)}}
	o.dispatch(t.Context())
	if !slices.Equal(calls, []ports.NoticeID{"good"}) || !slices.Equal(bad.chain, []string{"claim", "dispose"}) ||
		bad.row.State != ports.NoticePending || !slices.Equal(good.chain, []string{"claim", "begin", "finish"}) ||
		good.row.State != ports.NoticeSent || o.Status().Counts[ports.NoticeSent] != 1 {
		t.Fatalf("notice loop didn't isolate parent failure: calls %v parent %+v next %+v", calls, bad, good)
	}
}
