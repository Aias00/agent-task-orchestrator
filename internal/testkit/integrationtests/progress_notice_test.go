package integrationtests

import (
	"context"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/observer"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

type progressNoticeLocks struct {
	platform.Locks
	t *testing.T
}

func (l progressNoticeLocks) Acquire(ctx context.Context, path string, exclusive bool) (ports.FileLease, error) {
	lease, err := l.Locks.Acquire(ctx, path, exclusive)
	if err != nil {
		l.t.Logf("acquire progress observer lock: %v", err)
	}
	return lease, err
}

func TestProgressNoticeChecksAndManualFinish(t *testing.T) {
	for _, mode := range []ports.NotificationMode{ports.NotificationNormal, ports.NotificationVerbose} {
		t.Run(string(mode), func(t *testing.T) { testProgressNoticeChecksAndManualFinish(t, mode) })
	}
}

func testProgressNoticeChecksAndManualFinish(t *testing.T, mode ports.NotificationMode) {
	r := newReviewRegression(t, nil, nil, func(c map[string]any) {
		c["acceptance"] = []map[string]any{
			{"id": "race", "kind": "command", "description": "synthetic race check", "checks": [][]string{{"go", "test", "-race", "./..."}}},
			{"id": "manual1", "kind": "manual", "description": "inspect interaction"},
			{"id": "manual2", "kind": "manual", "description": "inspect handoff"},
		}
	})
	fixtureSQL(t, r.localFixture, "UPDATE tasks SET origin_kind='codex',origin_session_id=? WHERE id=?", session, taskOne)
	at := time.Now().Add(-90 * time.Second)
	fixtureSQL(t, r.localFixture, "UPDATE runs SET created_at=? WHERE id=?", float64(at.UnixMilli())/1e3, runOne)
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	r.onCheck = func(req ports.ExecRequest) int {
		if strings.Join(req.Argv, " ") != "go test -race ./..." {
			t.Error("unexpected check command")
		}
		if r.workerCalls == 1 {
			return 7
		}
		close(entered)
		<-release
		return 0
	}
	done := make(chan error, 1)
	go func() { done <- r.engine.Execute(r.ctx, r.prep) }()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("run ended before the second check: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("run did not reach second check")
	}
	progress, err := r.store.ReadCheckProgress(r.ctx, taskOne, runOne)
	must(t, err)
	if progress.Current == nil || progress.Current.Attempt != 2 || progress.Current.State != "running" ||
		progress.LastSettled == nil || progress.LastSettled.Attempt != 1 || progress.LastSettled.Result.Passed {
		t.Fatalf("check progress lost the failed round: %+v", progress)
	}
	var enabled atomic.Bool
	sent := make(chan ports.Notification, 5)
	sender := observerFixtureSender(func(_ context.Context, a ports.NoticeAttempt) (*ports.QueueReceipt, error) {
		sent <- a.Notice
		return &ports.QueueReceipt{Target: *a.Notice.Target, AttemptID: a.AttemptID, Binding: a.Binding, MessageID: observerFixtureReceipt}, nil
	})
	start := func() *observer.Observer {
		t.Helper()
		o, err := observer.New(observer.Dependencies{Role: observer.NodeAuthority, Lifetime: r.ctx, Locks: progressNoticeLocks{t: t},
			LockPath: r.path + ".progress-observer", Process: ports.ProcessIdentity{PID: os.Getpid(), Birth: "fixture-observer"},
			Rows: r.store, History: r.store, Outbox: r.store, Watchdog: r.store,
			Inspect: r.process, Diff: r.engine.Products.(*gitops.Repository), Sender: sender,
			Activity: func(ports.TaskID, ports.RunID) *time.Time { return nil },
			Policy: func(context.Context, *ports.RepoKey) (ports.NotificationPolicy, error) {
				var interval time.Duration
				if enabled.Load() {
					interval = time.Minute
				}
				return ports.NotificationPolicy{Enabled: true, Mode: mode, ProgressInterval: interval}, nil
			}}, observer.Schedule{Poll: 15 * time.Millisecond, Sample: 500 * time.Millisecond, ReadTimeout: time.Second, SendTimeout: time.Second})
		must(t, err)
		_, err = o.StartObserver(r.ctx)
		must(t, err)
		t.Cleanup(func() { _, err := o.StopObserver(context.Background()); must(t, err) })
		return o
	}
	receive := func(kind ports.NoticeKind) ports.Notification {
		t.Helper()
		select {
		case n := <-sent:
			if n.Kind != kind {
				t.Fatalf("unexpected notice %s: %s", n.Kind, n.Body)
			}
			return n
		case <-time.After(5 * time.Second):
			t.Fatalf("%s notice missing", kind)
			return ports.Notification{}
		}
	}
	o := start()
	for until := time.Now().Add(5 * time.Second); ; {
		sample, _, err := r.store.ReadWatchdog(r.ctx, taskOne)
		must(t, err)
		if sample != nil && strings.Contains(string(sample.Detail), `"execution":"quiet"`) {
			break
		}
		if time.Now().After(until) {
			t.Fatal("live process never became quiet")
		}
		time.Sleep(15 * time.Millisecond)
	}
	enabled.Store(true)
	n := receive(ports.NoticeProgress)
	fragments := []string{string(runOne), "第 2 轮，阶段 verify", "quiet", "进程 存活", "本轮宿主检查 running", "第 1 轮 failed"}
	if mode == ports.NotificationNormal {
		fragments = []string{string(runOne), "阶段 verify", "当前第 2 轮", "第 1 轮宿主检查 failed"}
	}
	for _, fragment := range fragments {
		if !strings.Contains(n.Body, fragment) {
			t.Fatalf("missing %q in %q", fragment, n.Body)
		}
	}
	_, err = o.StopObserver(r.ctx)
	must(t, err)
	_ = start()
	releaseOnce.Do(func() { close(release) })
	must(t, <-done)
	n = receive(ports.NoticeCompletion)
	if !strings.Contains(n.Body, "第 2 轮宿主检查通过") || !strings.Contains(n.Body, "2 项待人工验收") {
		t.Fatalf("settlement notice did not report manual remainder: %s", n.Body)
	}
	progress, err = r.store.ReadCheckProgress(r.ctx, taskOne, runOne)
	must(t, err)
	if progress.Current != nil || progress.LastSettled == nil || progress.LastSettled.Attempt != 2 || !progress.LastSettled.Result.Passed {
		t.Fatalf("passed receipt missing: %+v", progress)
	}
	history, err := r.store.NoticeHistory(r.ctx, taskOne)
	must(t, err)
	if len(history) != 2 || r.workerCalls != 2 {
		t.Fatalf("unexpected repeat notification: %+v", history)
	}
	view, err := r.queries.Status(r.ctx, auth.LocalCaller(), ports.StatusRequest{Target: ports.TaskTarget{TaskID: taskOne}})
	must(t, err)
	if view.AcceptanceOccurrence == nil || view.Criteria[1].State != "pending" || view.Criteria[2].State != "pending" {
		t.Fatalf("host check acted as human acceptance: %+v", view.Criteria)
	}
}
