package observer

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
)

type completionFixture struct {
	t     *testing.T
	path  string
	store *sqlite.Local
	owner ports.ProcessIdentity
	now   time.Time
	seq   int
}

func newCompletionFixture(t *testing.T) *completionFixture {
	f := &completionFixture{t: t, path: filepath.Join(t.TempDir(), "ato.db"), now: time.Now()}
	var err error
	f.owner, err = (platform.Inspector{}).Identify(t.Context(), os.Getpid())
	f.check(err)
	f.check(sqlite.InitializeLocal(t.Context(), f.path))
	f.reopen()
	t.Cleanup(func() { _ = f.store.Close() })
	return f
}

func (f *completionFixture) check(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *completionFixture) reopen() {
	f.t.Helper()
	if f.store != nil {
		f.check(f.store.Close())
	}
	var err error
	f.store, err = sqlite.OpenLocal(f.t.Context(), f.path, contract.Codec{}, "fixture", false, platform.Inspector{})
	f.check(err)
}

func (f *completionFixture) observer(sender ports.NoticeSender, policy ports.NotificationPolicy) *Observer {
	return &Observer{d: Dependencies{Role: LocalAuthority, Outbox: f.store, Sender: sender,
		Policy: func(context.Context, *ports.RepoKey) (ports.NotificationPolicy, error) { return policy, nil },
	}, s: Schedule{ReadTimeout: 5 * time.Second, SendTimeout: time.Second},
		completionClock: func() time.Time { return f.now }, report: ports.ObserverReport{Counts: map[ports.NoticeState]int64{}}}
}

func (f *completionFixture) task(repo ports.Repository, target string, manual bool) ports.TaskRecord {
	f.t.Helper()
	f.seq++
	id := ports.TaskID(fmt.Sprintf("task-%032d", f.seq))
	doc := ports.JSONDocument(`{"schema_version":1,"worker_contract":{"acceptance":[]}}`)
	if manual {
		doc = ports.JSONDocument(`{"schema_version":1,"worker_contract":{"acceptance":[{"id":"review","kind":"manual"}]}}`)
	}
	b := ports.TaskBinding{ID: id, Kind: ports.StandaloneTask, Repository: repo}
	t, err := f.store.CreateTask(f.t.Context(), ports.TaskCreation{Task: ports.TaskRecord{
		Summary: ports.TaskSummary{Task: b}, Origin: ports.SubmissionOrigin{Kind: "codex", SessionID: &target},
		Spec:     ports.FrozenSpec{Document: doc, Digest: contract.SHA256(doc), Base: "0000000000000000000000000000000000000001"},
		Worktree: &ports.Worktree{Task: b, Path: filepath.Join(filepath.Dir(f.path), string(id)), Ref: "ato/" + string(id)},
	}})
	f.check(err)
	return t
}

func (f *completionFixture) settle(t ports.TaskRecord, kind ports.NoticeKind) ports.Notification {
	f.t.Helper()
	ctx, id := f.t.Context(), t.Summary.Task.ID
	runID := ports.RunID(fmt.Sprintf("run-%032d", f.seq))
	_, err := f.store.PrepareRun(ctx, ports.RunPreparation{Task: t.Summary.Task, RunID: runID, Kind: ports.RunInitial, ExpectedRowRevision: t.Revision, Frozen: t.Spec})
	f.check(err)
	run, err := f.store.ClaimRun(ctx, ports.RunClaim{TaskID: id, RunID: runID, Identity: f.owner})
	f.check(err)
	t, err = f.store.Task(ctx, id)
	f.check(err)
	notice := &ports.Notification{TaskID: id, Kind: kind, Target: t.Origin.SessionID,
		DedupeKey: string(kind) + ":" + string(id) + ":" + string(runID), Body: "fixture"}
	outcome := ports.RunOutcome{Run: run.Binding, ExpectedRevision: t.Revision, State: "completed", Notify: notice}
	if kind == ports.NoticeFailure {
		outcome.State, outcome.Reason = "blocked", new(ports.ErrorCode("WORKER_FAILED"))
	} else {
		const productID = ports.ProductID("product-00000000000000000000000000000001")
		checks, err := contract.ProductChecksDigest(nil)
		f.check(err)
		detail := ports.JSONDocument(fmt.Sprintf(`{"passed":true,"attempt":%d}`, max(1, run.Binding.Attempt)))
		f.check(f.store.SaveProgress(ctx, ports.RunProgress{Run: run.Binding, Event: &ports.Event{Kind: "checks_finished", Detail: detail}}))
		doc, err := json.Marshal(map[string]any{"product_id": productID, "run_id": runID, "base": t.Spec.Base, "checks_sha256": checks})
		f.check(err)
		outcome.Product = &ports.Product{ID: productID, Run: run.Binding, Base: t.Spec.Base, ChecksSHA256: checks, Document: doc}
	}
	_, err = f.store.SettleRun(ctx, outcome)
	f.check(err)
	return f.notice(id, kind)
}

func (f *completionFixture) notice(id ports.TaskID, kind ports.NoticeKind) ports.Notification {
	f.t.Helper()
	rows, err := f.store.NoticeHistory(f.t.Context(), id)
	f.check(err)
	i := slices.IndexFunc(rows, func(n ports.Notification) bool { return n.Kind == kind })
	if i < 0 {
		f.t.Fatalf("missing %s notice for %s", kind, id)
	}
	return rows[i]
}

type completionSender struct {
	senderFunc
	denied string
}

func (s completionSender) VerifyTarget(_ context.Context, target string) (bool, error) {
	return target != s.denied, nil
}

func TestCompletionBacklogRecovery(t *testing.T) {
	ctx := t.Context()
	f := newCompletionFixture(t)
	repo := ports.Repository{Root: "/fixture/repo", Key: "repo"}
	otherRepo := ports.Repository{Root: "/fixture/other", Key: "other"}
	mutedRepo := ports.Repository{Root: "/fixture/muted", Key: "muted"}
	const denied = "44444444-4444-4444-8444-444444444444"
	const otherSession = "55555555-5555-4555-8555-555555555555"
	var sends []ports.Notification
	sender := completionSender{denied: denied, senderFunc: func(_ context.Context, a ports.NoticeAttempt) (*ports.QueueReceipt, error) {
		sends = append(sends, a.Notice)
		return &ports.QueueReceipt{AttemptID: a.AttemptID, Binding: a.Binding, Target: *a.Notice.Target, MessageID: message}, nil
	}}
	policy := ports.NotificationPolicy{Enabled: true, Mode: ports.NotificationQuiet, Muted: []ports.RepoKey{mutedRepo.Key}}
	o := f.observer(sender, policy)
	sent := f.settle(f.task(repo, session, false), ports.NoticeCompletion)
	o.dispatch(ctx)
	sent = f.notice(sent.TaskID, sent.Kind)
	if sent.State != ports.NoticeSent || sent.ReceiptID == nil || *sent.ReceiptID != message {
		t.Fatalf("initial receipt = %+v", sent)
	}
	unknown := f.settle(f.task(repo, session, false), ports.NoticeCompletion)
	rows, err := f.store.Pending(ctx)
	f.check(err)
	if len(rows) != 1 || rows[0].ID != unknown.ID {
		t.Fatalf("pending = %+v", rows)
	}
	claim, err := f.store.Claim(ctx, rows[0])
	f.check(err)
	if claim == nil {
		t.Fatal("missing claim for unknown attempt")
	}
	attempt, err := f.store.Begin(ctx, *claim, nil)
	f.check(err)
	if attempt == nil {
		t.Fatal("missing send intent")
	}
	unknown = f.notice(unknown.TaskID, unknown.Kind)
	cancelled := f.settle(f.task(repo, session, false), ports.NoticeCompletion)
	ok, err := f.store.DisposeBeforeSend(ctx, ports.NoticeClaim{Notice: cancelled}, ports.NoticeCancelled, new(ports.ErrorCode("FIXTURE_CANCELLED")))
	f.check(err)
	if !ok {
		t.Fatal("failed to create already cancelled fixture")
	}
	cancelled = f.notice(cancelled.TaskID, cancelled.Kind)

	old := f.settle(f.task(repo, session, false), ports.NoticeCompletion)
	old2 := f.settle(f.task(repo, session, false), ports.NoticeCompletion)
	interrupted, err := f.store.Claim(ctx, old)
	f.check(err)
	if interrupted == nil {
		t.Fatal("missing claim for interrupted completion")
	}
	other := f.settle(f.task(otherRepo, session, false), ports.NoticeCompletion)
	separate := f.settle(f.task(repo, otherSession, false), ports.NoticeCompletion)
	muted := f.settle(f.task(mutedRepo, session, false), ports.NoticeCompletion)
	rejected := f.settle(f.task(repo, denied, false), ports.NoticeCompletion)
	manual := f.settle(f.task(repo, session, true), ports.NoticeCompletion)
	blocked := f.settle(f.task(repo, session, false), ports.NoticeFailure)
	questionID := f.task(repo, session, false).Summary.Task.ID
	q, err := f.store.OpenQuestion(ctx, ports.Question{TaskID: questionID, Kind: "question", Text: "Confirm synthetic decision?"}, nil)
	f.check(err)
	taskBefore, err := f.store.Task(ctx, old.TaskID)
	f.check(err)

	f.now = time.Now().Add(25 * time.Hour)
	f.reopen()
	o = f.observer(sender, policy)
	o.dispatch(ctx)
	for _, n := range []ports.Notification{old, old2, other, separate, muted, rejected} {
		got := f.notice(n.TaskID, n.Kind)
		if got.State != ports.NoticeCancelled || got.Reason == nil || *got.Reason != ports.CompletionExpired || !got.CreatedAt.Equal(n.CreatedAt) {
			t.Fatalf("expired completion = %+v", got)
		}
	}
	attempt, err = f.store.Begin(ctx, *interrupted, nil)
	f.check(err)
	if attempt != nil {
		t.Fatal("interrupted completion claim was still usable after recovery")
	}
	o.dispatch(ctx)
	f.reopen()
	o = f.observer(sender, policy)
	o.dispatch(ctx)
	o.dispatch(ctx)
	if len(sends) != 7 {
		t.Fatalf("sends = %+v, want one prior completion, three interventions and three summaries", sends)
	}
	summary := f.notice(old.TaskID, ports.NoticeCompletionSummary)
	if summary.State != ports.NoticeSent || summary.ReceiptID == nil || *summary.ReceiptID != message || len(summary.Body) > 512 {
		t.Fatalf("summary = %+v", summary)
	}
	for _, want := range []string{"2 条", old.CreatedAt.Format(time.RFC3339), old2.CreatedAt.Format(time.RFC3339), "ato list --repo PATH", "ato status " + string(old.TaskID)} {
		if !strings.Contains(summary.Body, want) {
			t.Errorf("summary = %q, missing %q", summary.Body, want)
		}
	}
	for _, anchor := range []ports.Notification{other, separate} {
		if got := f.notice(anchor.TaskID, ports.NoticeCompletionSummary); got.State != ports.NoticeSent || !strings.Contains(got.Body, "1 条") {
			t.Errorf("independent summary = %+v", got)
		}
	}
	if got := f.notice(rejected.TaskID, ports.NoticeCompletionSummary); got.State != ports.NoticeUnsupported {
		t.Fatalf("summary reached a rejected target: %+v", got)
	}
	history, err := f.store.NoticeHistory(ctx, muted.TaskID)
	f.check(err)
	if len(history) != 1 {
		t.Fatalf("muted repo queued a summary: %+v", history)
	}
	for _, prior := range []ports.Notification{sent, unknown, cancelled} {
		if got := f.notice(prior.TaskID, prior.Kind); !reflect.DeepEqual(prior, got) {
			t.Fatalf("existing disposition changed: %+v, previous %+v", got, prior)
		}
	}
	for _, n := range []ports.Notification{manual, blocked, f.notice(questionID, ports.NoticeQuestion)} {
		if got := f.notice(n.TaskID, n.Kind); got.State != ports.NoticeSent {
			t.Errorf("outstanding action was dropped: %+v", got)
		}
	}
	open, err := f.store.Question(ctx, q.ID)
	f.check(err)
	if open.State != "open" {
		t.Fatalf("question changed: %+v", open)
	}
	taskAfter, err := f.store.Task(ctx, old.TaskID)
	f.check(err)
	if taskBefore.Product == nil || !reflect.DeepEqual(taskBefore, taskAfter) {
		t.Fatalf("expiration mutated the task or product: %+v", taskAfter)
	}
	events, err := f.store.Events(ctx, old.TaskID, nil, 50)
	f.check(err)
	if !slices.ContainsFunc(events, func(e ports.Event) bool {
		return e.Kind == "notification_disposed" && strings.Contains(string(e.Detail), string(ports.CompletionExpired))
	}) {
		t.Fatalf("expiry event missing: %+v", events)
	}
	counts, count, err := f.store.NotificationCounts(ctx)
	f.check(err)
	if count != 6 || counts[ports.NoticeCancelled] != 7 {
		t.Fatalf("durable expired and cancelled counts = %d and %d, want 6 and 7", count, counts[ports.NoticeCancelled])
	}
}

func TestCompletionRecoveryMergesInterruptedSummary(t *testing.T) {
	f := newCompletionFixture(t)
	ctx := t.Context()
	repo := ports.Repository{Root: "/fixture/repo", Key: "repo"}
	policy := ports.NotificationPolicy{Enabled: true}
	first := f.settle(f.task(repo, session, false), ports.NoticeCompletion)
	f.now = first.CreatedAt.Add(25 * time.Hour)
	f.observer(nil, policy).dispatch(ctx)
	summary := f.notice(first.TaskID, ports.NoticeCompletionSummary)
	claim, err := f.store.Claim(ctx, summary)
	f.check(err)
	if claim == nil {
		t.Fatal("missing summary claim")
	}
	second := f.settle(f.task(repo, session, false), ports.NoticeCompletion)
	f.now = second.CreatedAt.Add(25 * time.Hour)

	f.reopen()
	var sends []ports.Notification
	sender := senderFunc(func(_ context.Context, a ports.NoticeAttempt) (*ports.QueueReceipt, error) {
		sends = append(sends, a.Notice)
		return &ports.QueueReceipt{AttemptID: a.AttemptID, Binding: a.Binding, Target: *a.Notice.Target, MessageID: message}, nil
	})
	o := f.observer(sender, policy)
	o.dispatch(ctx)
	attempt, err := f.store.Begin(ctx, *claim, nil)
	f.check(err)
	if attempt != nil {
		t.Fatal("old summary claim was still usable after merging")
	}
	o.dispatch(ctx)
	f.reopen()
	f.observer(sender, policy).dispatch(ctx)
	if got := f.notice(second.TaskID, second.Kind); got.State != ports.NoticeCancelled {
		t.Fatalf("second completion = %+v", got)
	}
	if len(sends) != 1 || sends[0].ID != summary.ID || !strings.Contains(sends[0].Body, "2 条") {
		t.Fatalf("summary deliveries = %+v", sends)
	}
}

func TestCompletionBacklogDrainsInBatches(t *testing.T) {
	f := newCompletionFixture(t)
	ctx := t.Context()
	repo := ports.Repository{Root: "/fixture/repo", Key: "repo"}
	manual := f.settle(f.task(repo, session, true), ports.NoticeCompletion)
	const backlog = 70
	var first ports.Notification
	for i := range backlog {
		n := f.settle(f.task(repo, session, false), ports.NoticeCompletion)
		if i == 0 {
			first = n
		}
	}
	failure := f.settle(f.task(repo, session, false), ports.NoticeFailure)
	questionID := f.task(repo, session, false).Summary.Task.ID
	_, err := f.store.OpenQuestion(ctx, ports.Question{TaskID: questionID, Kind: "question", Text: "Confirm synthetic decision?"}, nil)
	f.check(err)

	f.now = time.Now().Add(25 * time.Hour)
	var sends []ports.Notification
	sender := senderFunc(func(_ context.Context, a ports.NoticeAttempt) (*ports.QueueReceipt, error) {
		sends = append(sends, a.Notice)
		return &ports.QueueReceipt{AttemptID: a.AttemptID, Binding: a.Binding, Target: *a.Notice.Target, MessageID: message}, nil
	})
	policy := ports.NotificationPolicy{Enabled: true}
	f.observer(sender, policy).dispatch(ctx)
	_, processed, err := f.store.NotificationCounts(ctx)
	f.check(err)
	if processed <= 0 || processed >= backlog {
		t.Fatalf("first poll processed %d/%d completions, want a bounded batch", processed, backlog)
	}
	if len(sends) != 3 {
		t.Fatalf("first poll deliveries = %+v, want only outstanding manual, failure and question notices", sends)
	}
	for _, n := range []ports.Notification{manual, failure, f.notice(questionID, ports.NoticeQuestion)} {
		if got := f.notice(n.TaskID, n.Kind); got.State != ports.NoticeSent {
			t.Errorf("intervention did not advance while draining the backlog: %+v", got)
		}
	}
	summary := f.notice(first.TaskID, ports.NoticeCompletionSummary)
	f.reopen()
	o := f.observer(sender, policy)
	for range 10 {
		o.dispatch(ctx)
		_, expired, err := f.store.NotificationCounts(ctx)
		f.check(err)
		if processed < backlog && expired <= processed {
			t.Fatalf("poll made no progress after %d expirations", processed)
		}
		if expired < backlog && len(sends) != 3 {
			t.Fatalf("summary or old completion sent before backlog drained: %+v", sends[3:])
		}
		processed = expired
	}
	got := f.notice(first.TaskID, ports.NoticeCompletionSummary)
	if processed != backlog || len(sends) != 4 || got.ID != summary.ID || got.State != ports.NoticeSent ||
		got.ReceiptID == nil || !strings.Contains(got.Body, "70 条") || len(got.Body) > 512 {
		t.Fatalf("drained %d/%d, %d deliveries, summary = %+v", processed, backlog, len(sends), got)
	}
}

func TestCompletionExpiryWhileQueueOccupied(t *testing.T) {
	f := newCompletionFixture(t)
	ctx := t.Context()
	repo := ports.Repository{Root: "/fixture/repo", Key: "repo"}
	queue := &occupiedQueue{occupied: map[string]bool{session: true}}
	o := f.observer(queue, ports.NotificationPolicy{Enabled: true})
	old := f.settle(f.task(repo, session, false), ports.NoticeCompletion)
	f.now = old.CreatedAt.Add(ports.DefaultCompletionTTL - time.Second)
	o.dispatch(ctx)
	retried := f.notice(old.TaskID, old.Kind)
	if retried.State != ports.NoticePending || retried.Reason == nil || *retried.Reason != ports.QueueOccupied ||
		!retried.CreatedAt.Equal(old.CreatedAt) || !retried.UpdatedAt.After(old.CreatedAt) {
		t.Fatalf("busy in-window completion = %+v", retried)
	}
	f.now = old.CreatedAt.Add(25 * time.Hour)
	o.dispatch(ctx)
	if got := f.notice(old.TaskID, old.Kind); got.State != ports.NoticeCancelled || queue.probes != 1 {
		t.Fatalf("busy retry extended the completion lifetime: %+v, probes %d", got, queue.probes)
	}
	summary := f.notice(old.TaskID, ports.NoticeCompletionSummary)
	o.dispatch(ctx)
	if got := f.notice(old.TaskID, ports.NoticeCompletionSummary); got.Reason == nil || *got.Reason != ports.QueueOccupied {
		t.Fatalf("summary did not wait for the native queue: %+v", got)
	}
	newer := f.settle(f.task(repo, session, false), ports.NoticeCompletion)
	f.now = newer.CreatedAt.Add(25 * time.Hour)
	o.dispatch(ctx)
	got := f.notice(old.TaskID, ports.NoticeCompletionSummary)
	if got.ID != summary.ID || got.State != ports.NoticePending || !strings.Contains(got.Body, "2 条") ||
		f.notice(newer.TaskID, newer.Kind).State != ports.NoticeCancelled {
		t.Fatalf("busy backlog did not merge into the pending summary: %+v", got)
	}
	f.reopen()
	o = f.observer(queue, ports.NotificationPolicy{Enabled: true})
	o.dispatch(ctx)
	pending, err := f.store.Pending(ctx)
	f.check(err)
	if len(pending) != 1 || pending[0].ID != summary.ID || pending[0].Body != got.Body {
		t.Fatalf("restart changed the pending batch: %+v", pending)
	}
}

type completionSlotSender struct {
	*occupiedQueue
	onSlot func()
}

func (s completionSlotSender) AcquireQueueSlot(ctx context.Context, target string) (ports.FileLease, error) {
	lease, err := s.occupiedQueue.AcquireQueueSlot(ctx, target)
	s.onSlot()
	return lease, err
}

func TestCompletionExpiryRecheckedBeforeSendIntent(t *testing.T) {
	f := newCompletionFixture(t)
	ctx := t.Context()
	repo := ports.Repository{Root: "/fixture/repo", Key: "repo"}
	n := f.settle(f.task(repo, session, false), ports.NoticeCompletion)
	queue := &occupiedQueue{occupied: map[string]bool{}}
	sender := completionSlotSender{occupiedQueue: queue, onSlot: func() { f.now = n.CreatedAt.Add(3 * time.Hour) }}
	o := f.observer(sender, ports.NotificationPolicy{Enabled: true, CompletionTTL: 2 * time.Hour})
	f.now = n.CreatedAt.Add(time.Hour)
	o.dispatch(ctx)
	if got := f.notice(n.TaskID, n.Kind); got.State != ports.NoticeCancelled || got.Reason == nil ||
		*got.Reason != ports.CompletionExpired || queue.occupied[session] || queue.leased {
		t.Fatalf("completion crossed the expiry boundary during queue acquisition: %+v", got)
	}
	o.dispatch(ctx)
	if got := f.notice(n.TaskID, ports.NoticeCompletionSummary); got.State != ports.NoticeSent || got.ReceiptID == nil {
		t.Fatalf("expiry under an active claim did not enqueue a summary: %+v", got)
	}
}
