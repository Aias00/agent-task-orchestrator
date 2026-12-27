package observer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
)

func TestTaskFailureMuteDelivery(t *testing.T) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx, root := t.Context(), t.TempDir()
	path := filepath.Join(root, "ato.db")
	check(sqlite.InitializeLocal(ctx, path))
	inspector := platform.Inspector{}
	owner, err := inspector.Identify(ctx, os.Getpid())
	check(err)
	open := func() *sqlite.Local {
		t.Helper()
		store, err := sqlite.OpenLocal(ctx, path, contract.Codec{}, "fixture", false, inspector)
		check(err)
		t.Cleanup(func() { _ = store.Close() })
		return store
	}
	store := open()
	const a ports.TaskID = "task-00000000000000000000000000000001"
	const b ports.TaskID = "task-00000000000000000000000000000002"
	repo := ports.Repository{Root: root, Key: "fixture-repo"}
	doc := ports.JSONDocument(`{"schema_version":1,"worker_contract":{"acceptance":[]}}`)
	spec := ports.FrozenSpec{Document: doc, Digest: contract.SHA256(doc), Base: "0000000000000000000000000000000000000001"}
	for _, id := range []ports.TaskID{a, b} {
		task := ports.TaskBinding{ID: id, Kind: ports.StandaloneTask, Repository: repo}
		_, err := store.CreateTask(ctx, ports.TaskCreation{Task: ports.TaskRecord{
			Summary: ports.TaskSummary{Task: task}, Spec: spec, Origin: ports.SubmissionOrigin{Kind: "codex", SessionID: new(session)},
			Worktree: &ports.Worktree{Task: task, Path: filepath.Join(root, string(id)), Ref: "ato/" + string(id), Base: spec.Base},
		}})
		check(err)
	}
	policy := ports.NotificationPolicy{Enabled: true}
	loseReceipt := false
	var sends []string
	o := Observer{d: Dependencies{
		Role: LocalAuthority, Inspect: inspector,
		Diff:     observerDiff(func(context.Context, ports.Worktree, bool) (ports.DiffView, error) { return ports.DiffView{}, nil }),
		Activity: func(ports.TaskID, ports.RunID) *time.Time { return nil },
		Policy:   func(context.Context, *ports.RepoKey) (ports.NotificationPolicy, error) { return policy, nil },
		Sender: senderFunc(func(_ context.Context, attempt ports.NoticeAttempt) (*ports.QueueReceipt, error) {
			sends = append(sends, attempt.Notice.DedupeKey)
			if loseReceipt {
				return nil, errors.New("fixture lost receipt")
			}
			return &ports.QueueReceipt{AttemptID: attempt.AttemptID, Binding: attempt.Binding, Target: session, MessageID: message}, nil
		}),
	}, s: Schedule{Sample: time.Minute, ReadTimeout: 5 * time.Second, SendTimeout: 5 * time.Second},
		report: ports.ObserverReport{Counts: make(map[ports.NoticeState]int64)}}
	bindStore := func() {
		o.d.Rows, o.d.Watchdog, o.d.History, o.d.Outbox = store, store, store, store
	}
	bindStore()
	started := time.Now()
	reason := ports.ErrorCode("WORKER_FAILED")
	failRun := func(id ports.TaskID, seq int, kind ports.RunKind, withNotice bool) string {
		t.Helper()
		row, err := store.Task(ctx, id)
		check(err)
		runID := ports.RunID(fmt.Sprintf("run-%032d", seq))
		_, err = store.PrepareRun(ctx, ports.RunPreparation{Task: row.Summary.Task, RunID: runID, Kind: kind,
			ExpectedRowRevision: row.Revision, Frozen: row.Spec})
		check(err)
		run, err := store.ClaimRun(ctx, ports.RunClaim{TaskID: id, RunID: runID, Identity: owner})
		check(err)
		row, err = store.Task(ctx, id)
		check(err)
		key := "failure:" + string(id) + ":" + string(runID)
		var notice *ports.Notification
		if withNotice {
			notice = &ports.Notification{TaskID: id, Kind: ports.NoticeFailure, DedupeKey: key, Target: new(session), Body: "fixture"}
		}
		_, err = store.SettleRun(ctx, ports.RunOutcome{Run: run.Binding, ExpectedRevision: row.Revision, State: "blocked", Reason: &reason, Notify: notice})
		check(err)
		return key
	}
	assertNotice := func(id ports.TaskID, key string, state ports.NoticeState, reason ports.ErrorCode) ports.Notification {
		t.Helper()
		history, err := store.NoticeHistory(ctx, id)
		check(err)
		for _, n := range history {
			if n.DedupeKey == key {
				if n.State != state || n.Reason == nil && reason != "" || n.Reason != nil && *n.Reason != reason {
					t.Fatalf("notice %s = %s (%v), want %s (%s)", key, n.State, n.Reason, state, reason)
				}
				return n
			}
		}
		t.Fatalf("notice %s missing", key)
		return ports.Notification{}
	}

	sent := failRun(a, 1, ports.RunInitial, true)
	o.dispatch(ctx)
	unknown := failRun(a, 2, ports.RunResume, true)
	loseReceipt = true
	o.dispatch(ctx)
	loseReceipt = false
	claimed := failRun(a, 3, ports.RunResume, true)
	claim, err := store.Claim(ctx, assertNotice(a, claimed, ports.NoticePending, ""))
	check(err)
	if claim == nil {
		t.Fatal("missing pre-send claim")
	}
	pending := ports.Notification{TaskID: a, Kind: ports.NoticeFailure, DedupeKey: "fixture-pending", Target: new(session)}
	check(store.Enqueue(ctx, pending))
	check(store.SetTaskFailureMuted(ctx, a, true))
	attempt, err := store.Begin(ctx, *claim, nil)
	check(err)
	if attempt != nil {
		t.Fatal("old claim issued send intent")
	}
	assertNotice(a, claimed, ports.NoticeMuted, ports.TaskFailureMuted)
	assertNotice(a, pending.DedupeKey, ports.NoticeMuted, ports.TaskFailureMuted)
	assertNotice(a, sent, ports.NoticeSent, "")
	assertNotice(a, unknown, ports.NoticeUnknown, "DELIVERY_UNCONFIRMED")
	other := failRun(b, 4, ports.RunInitial, true)
	o.dispatch(ctx)
	assertNotice(b, other, ports.NoticeSent, "")

	check(store.Close())
	store = open()
	bindStore()
	futureMuted := failRun(a, 5, ports.RunResume, true)
	assertNotice(a, futureMuted, ports.NoticeMuted, ports.TaskFailureMuted)
	failRun(a, 6, ports.RunResume, false)
	row, run, err := store.WatchdogTarget(ctx, a)
	check(err)
	check(o.sampleTask(ctx, row, started))
	sample, alerts, err := store.ReadWatchdog(ctx, a)
	check(err)
	i := slices.IndexFunc(alerts, func(a ports.WatchdogAlert) bool { return a.Kind == ports.WatchdogUnhandledFailure })
	if i < 0 || alerts[i].NotificationState != string(ports.NoticeMuted) || alerts[i].NotificationError == nil ||
		*alerts[i].NotificationError != ports.TaskFailureMuted {
		t.Fatalf("missing muted watchdog fallback: %+v", alerts)
	}
	fallback := "watchdog:" + alerts[i].ID
	assertNotice(a, fallback, ports.NoticeMuted, ports.TaskFailureMuted)
	intervention, err := store.Intervention(ctx, row, &run.Binding.RunID)
	check(err)
	if intervention == nil || intervention.Reason != reason ||
		intervention.Deliveries[0].State != ports.NoticeMuted || intervention.Deliveries[0].Reason != ports.TaskFailureMuted {
		t.Fatalf("status lost failure or mute evidence: %+v", intervention)
	}

	// A different watchdog code still uses the normal outbound path.
	detail := readSampleDetail(sample)
	detail.PriorAt = priorSampleTime(sample)
	sample.At = time.Now()
	sample.Detail, err = json.Marshal(detail)
	check(err)
	const diagnostic = "alert-00000000000000000000000000000001"
	check(store.SaveWatchdog(ctx, *sample, []ports.WatchdogAlert{{
		ID: diagnostic, TaskID: a, RunID: &run.Binding.RunID, Kind: scopeChanged, State: "active",
		LastSeenAt: sample.At, Detail: json.RawMessage(`{"observer_version":1,"reason":"UNHANDLED_FAILURE"}`),
	}}))
	check(o.syncAlerts(ctx, row, sample.At))
	o.dispatch(ctx)
	assertNotice(a, "watchdog:"+diagnostic, ports.NoticeSent, "")

	check(store.SetTaskFailureMuted(ctx, a, false))
	check(o.sampleTask(ctx, row, started))
	check(store.Enqueue(ctx, pending)) // Same occurrence remains consumed.
	assertNotice(a, pending.DedupeKey, ports.NoticeMuted, ports.TaskFailureMuted)
	assertNotice(a, fallback, ports.NoticeMuted, ports.TaskFailureMuted)

	failRun(a, 7, ports.RunResume, false)
	row, err = store.Task(ctx, a)
	check(err)
	check(o.sampleTask(ctx, row, started))
	queued, err := store.Pending(ctx)
	check(err)
	if len(queued) != 1 || queued[0].TaskID != a || queued[0].Kind != ports.NoticeWatchdog {
		t.Fatalf("expected a fresh pending watchdog fallback: %+v", queued)
	}
	check(store.SetTaskFailureMuted(ctx, a, true))
	check(store.SetTaskFailureMuted(ctx, a, false))
	assertNotice(a, queued[0].DedupeKey, ports.NoticeMuted, ports.TaskFailureMuted)

	policy.Muted = []ports.RepoKey{repo.Key}
	repoMuted := failRun(a, 8, ports.RunResume, true)
	o.dispatch(ctx)
	assertNotice(a, repoMuted, ports.NoticeMuted, "REPOSITORY_MUTED")
	policy.Muted, policy.Enabled = nil, false
	globallyMuted := failRun(a, 9, ports.RunResume, true)
	o.dispatch(ctx)
	assertNotice(a, globallyMuted, ports.NoticeMuted, "NOTIFICATIONS_DISABLED")
	policy.Enabled = true
	deliverable := failRun(a, 10, ports.RunResume, true)
	o.dispatch(ctx)
	assertNotice(a, deliverable, ports.NoticeSent, "")

	check(store.SetTaskFailureMuted(ctx, a, true))
	q, err := store.OpenQuestion(ctx, ports.Question{TaskID: a, Kind: "question", Text: "Fixture question"}, nil)
	check(err)
	question := "question:" + string(q.ID)
	o.dispatch(ctx)
	assertNotice(a, question, ports.NoticeSent, "")
	if want := []string{sent, unknown, other, "watchdog:" + diagnostic, deliverable, question}; !slices.Equal(sends, want) {
		t.Fatalf("outbound sends = %v, want %v", sends, want)
	}
}
