package integrationtests

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/observer"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
)

const observerFixtureReceipt = "12345678-1234-4234-9234-123456789abd"

type observedPending struct {
	ports.Outbox
	read chan<- struct{}
}

func (b observedPending) Pending(ctx context.Context) ([]ports.Notification, error) {
	rows, err := b.Outbox.Pending(ctx)
	signal(b.read)
	return rows, err
}

type observerFixtureSender func(context.Context, ports.NoticeAttempt) (*ports.QueueReceipt, error)

func (send observerFixtureSender) Send(ctx context.Context, a ports.NoticeAttempt) (*ports.QueueReceipt, error) {
	return send(ctx, a)
}

func TestObserverExpiredClaimsRecoverAcrossRestarts(t *testing.T) {
	for _, kind := range []ports.NoticeKind{ports.NoticeCompletion, ports.NoticeWatchdog, ports.NoticeParent} {
		t.Run(string(kind), func(t *testing.T) {
			f := newLocal(t)
			id, parents := noticeFixture(t, f, kind)
			pending, err := f.store.Pending(f.ctx)
			must(t, err)
			if len(pending) != 1 {
				t.Fatalf("fixture pending = %+v", pending)
			}
			claim, err := f.store.Claim(f.ctx, pending[0])
			must(t, err)
			if claim == nil {
				t.Fatal("fixture claim failed")
			}
			claimed, err := f.store.NoticeHistory(f.ctx, id)
			must(t, err)
			raw, err := json.Marshal(claimed)
			must(t, err)
			if len(claimed) != 1 || claimed[0].State != ports.NoticeClaimed || claimed[0].ReceiptID != nil ||
				bytes.Contains(raw, []byte(claim.Token)) || bytes.Contains(raw, []byte("delivery_json")) {
				t.Fatalf("wrong claimed history: %s", raw)
			}
			restart := func() (*sqlite.Local, func()) {
				store, err := sqlite.OpenLocal(f.ctx, f.path, contract.Codec{}, "observer-restart", false)
				must(t, err)
				closeStore := func() { must(t, store.Close()) }
				return store, closeStore
			}
			calls := 0
			sent := make(chan ports.NoticeAttempt, 2)
			send := observerFixtureSender(func(_ context.Context, a ports.NoticeAttempt) (*ports.QueueReceipt, error) {
				calls++
				sent <- a
				return nil, errors.New("synthetic queue response lost after begin")
			})
			runPoll := func(store *sqlite.Local, awaitSend bool) {
				t.Helper()
				read := make(chan struct{}, 1)
				o := newObserver(t, f, observedPending{store, read}, send, parents, nil)
				_, err := o.StartObserver(f.ctx)
				must(t, err)
				awaitSignal(t, read)
				if awaitSend {
					select {
					case got := <-sent:
						if got.Notice.ID != claim.Notice.ID || got.AttemptID == claim.Token || got.Notice.State != ports.NoticeUnknown {
							t.Errorf("bad send intent: %+v", got)
						}
					case <-time.After(4 * time.Second):
						t.Error("expired claim was not recovered")
					}
				}
				_, err = o.StopObserver(f.ctx)
				must(t, err)
			}
			first, closeFirst := restart()
			runPoll(first, false)
			closeFirst()
			if calls != 0 {
				t.Fatal("fresh claim was stolen after restart")
			}
			fixtureSQL(t, f, "UPDATE notifications SET updated_at=0 WHERE id=?", claim.Notice.ID)
			if kind == ports.NoticeWatchdog {
				// The synthetic poll does not sample. Refresh its fixture if the
				// test host took time between opening the two observers.
				sample, alerts, err := f.store.ReadWatchdog(f.ctx, id)
				must(t, err)
				sample.At = time.Now()
				alerts[0].LastSeenAt = sample.At
				must(t, f.store.SaveWatchdog(f.ctx, *sample, alerts))
			}
			var witness *ports.ParentNoticeWitness
			if parents != nil {
				member, err := parents.ResolveMember(f.ctx, id)
				must(t, err)
				parent, err := parents.Parent(f.ctx, *member.ParentID)
				must(t, err)
				witness = &ports.ParentNoticeWitness{ParentID: parent.Task.ID, FinalID: id, Epoch: parent.Epoch,
					Commit: parent.Final.Artifact.Commit, Target: session}
			}
			expired, err := f.store.Begin(f.ctx, *claim, witness)
			must(t, err)
			if expired != nil {
				t.Fatal("old claim began after lease expiry")
			}
			second, closeSecond := restart()
			runPoll(second, true)
			closeSecond()
			third, closeThird := restart()
			defer closeThird()
			runPoll(third, false)
			history, err := third.NoticeHistory(f.ctx, id)
			must(t, err)
			again, err := third.Claim(f.ctx, claim.Notice)
			must(t, err)
			if calls != 1 || again != nil || len(history) != 1 || history[0].State != ports.NoticeUnknown || history[0].ReceiptID != nil {
				t.Fatalf("lost send did not stay unknown: calls=%d claim=%+v history=%+v", calls, again, history)
			}
		})
	}
}

type observerSamplerRows struct {
	*sqlite.Local
	polls chan<- struct{}
	runs  []ports.TaskID
}

func (r *observerSamplerRows) Tasks(ctx context.Context, key *ports.RepoKey) ([]ports.TaskRecord, error) {
	signal(r.polls)
	return r.Local.Tasks(ctx, key)
}

func (r *observerSamplerRows) Runs(ctx context.Context, id ports.TaskID) ([]ports.RunRecord, error) {
	r.runs = append(r.runs, id)
	return r.Local.Runs(ctx, id)
}

func TestObserverSamplesSQLiteAndCachesSettledTask(t *testing.T) {
	f := newLocal(t)
	f.seed(t, taskOne, runOne, f.repo)
	fixtureSQL(t, f, "UPDATE runs SET phase='settled',settled_at=? WHERE id=?", time.Now().Unix(), runOne)
	fixtureSQL(t, f, "UPDATE tasks SET status='completed' WHERE id=?", taskOne)
	polls := make(chan struct{}, 1)
	rows := &observerSamplerRows{Local: f.store, polls: polls}
	o, err := observer.New(observer.Dependencies{
		Role: observer.NodeAuthority, Lifetime: f.ctx, Locks: platform.Locks{}, LockPath: f.path + ".sample",
		Process: ports.ProcessIdentity{PID: 123, Birth: "fixture-observer"}, Rows: rows, Outbox: f.store,
		History: f.store, Watchdog: f.store, Inspect: f.process, Diff: observerFixtureDiff{},
		Activity: func(ports.TaskID, ports.RunID) *time.Time { return nil },
		Policy: func(context.Context, *ports.RepoKey) (ports.NotificationPolicy, error) {
			return ports.NotificationPolicy{Enabled: true}, nil
		},
	}, observer.Schedule{Poll: time.Hour, Sample: 15 * time.Millisecond, ReadTimeout: time.Second, SendTimeout: time.Second})
	must(t, err)
	_, err = o.StartObserver(f.ctx)
	must(t, err)
	defer func() { _, _ = o.StopObserver(context.Background()) }()
	awaitSignal(t, polls)
	awaitSignal(t, polls)
	awaitSignal(t, polls)
	_, err = o.StopObserver(f.ctx)
	must(t, err)
	if len(rows.runs) != 2 || rows.runs[0] != taskOne || rows.runs[1] != taskOne {
		t.Fatalf("settled sample was recollected: %v", rows.runs)
	}
	row, run, err := f.store.WatchdogTarget(f.ctx, taskOne)
	must(t, err)
	sample, alerts, err := f.store.ReadWatchdog(f.ctx, taskOne)
	must(t, err)
	if sample == nil || run == nil || sample.Run == nil || sample.Run.RunID != runOne || len(alerts) != 0 {
		t.Fatalf("missing settled run evidence: sample %+v run %+v alerts %+v", sample, run, alerts)
	}
	if got := presentation.Watchdog(row, run, sample, alerts, ports.ObserverReport{}, sample.At.Add(time.Hour)); got["state"] != "settled" || got["sample_error"] != nil {
		t.Fatalf("settled sample aged out: %+v", got)
	}
}

type observerFixtureDiff struct{}

func (observerFixtureDiff) Diff(context.Context, ports.Worktree, bool) (ports.DiffView, error) {
	return ports.DiffView{}, nil
}

func TestObserverDispatchesCompletionAndWatchdogWithPublicRedaction(t *testing.T) {
	f := newLocal(t)
	id, _ := noticeFixture(t, f, ports.NoticeWatchdog)
	must(t, f.store.Enqueue(f.ctx, ports.Notification{DedupeKey: "completion-fixture", TaskID: id, Kind: ports.NoticeCompletion, Body: "fixture completion", Target: pointer(session)}))
	calls := 0
	sender := observerFixtureSender(func(_ context.Context, a ports.NoticeAttempt) (*ports.QueueReceipt, error) {
		calls++
		return &ports.QueueReceipt{AttemptID: a.AttemptID, Binding: a.Binding, Target: session, MessageID: observerFixtureReceipt}, nil
	})
	o := newObserver(t, f, f.store, sender, nil, nil)
	_, err := o.StartObserver(f.ctx)
	must(t, err)
	// Wait for a later poll. It follows both finishes on the dispatch goroutine.
	ctx, cancel := context.WithTimeout(f.ctx, 4*time.Second)
	defer cancel()
	for o.Status().Counts[ports.NoticeSent] != 2 {
		select {
		case <-ctx.Done():
			t.Fatal("observer did not dispatch both sibling notice kinds")
		case <-time.After(10 * time.Millisecond):
		}
	}
	_, err = o.StopObserver(f.ctx)
	must(t, err)
	pending, err := f.store.Pending(f.ctx)
	must(t, err)
	history, err := f.store.NoticeHistory(f.ctx, id)
	must(t, err)
	if calls != 2 || len(pending) != 0 || len(history) != 2 || history[0].State != ports.NoticeSent || history[1].State != ports.NoticeSent {
		t.Fatalf("session notices blocked each other: calls=%d pending=%+v history=%+v", calls, pending, history)
	}

	const body = "synthetic private notification body"
	sample, alerts, err := f.store.ReadWatchdog(f.ctx, id)
	must(t, err)
	sample.At = time.Now()
	alerts = append(alerts, ports.WatchdogAlert{ID: "uncertain", TaskID: id, Kind: "fixture", State: "active", LastSeenAt: sample.At, Detail: json.RawMessage(`{}`)})
	must(t, f.store.SaveWatchdog(f.ctx, *sample, alerts))
	n, err := f.store.EnqueueNotice(f.ctx, ports.Notification{DedupeKey: "watchdog:uncertain", TaskID: id, Kind: ports.NoticeWatchdog, Body: body, Target: pointer(session)})
	must(t, err)
	unknown := make(chan struct{}, 1)
	o = newObserver(t, f, f.store, observerFixtureSender(func(context.Context, ports.NoticeAttempt) (*ports.QueueReceipt, error) {
		return nil, errors.New(session + " " + body)
	}), nil, func(code ports.ErrorCode) {
		if code == "OUTBOX_DELIVERY_UNCONFIRMED" {
			signal(unknown)
		}
	})
	_, err = o.StartObserver(f.ctx)
	must(t, err)
	awaitSignal(t, unknown)
	_, err = o.StopObserver(f.ctx)
	must(t, err)
	reply := replyFrom(t, f.handler(), request(f.ctx, "GET", "/api/v1/tasks/"+string(id), "", ""))
	requireReply(t, reply, "")
	dto := decode[struct {
		Delivery []map[string]any `json:"delivery"`
	}](t, reply.Data)
	raw, err := json.Marshal(dto.Delivery)
	must(t, err)
	if bytes.Contains(raw, []byte(session)) || bytes.Contains(raw, []byte(body)) || bytes.Contains(raw, []byte(observerFixtureReceipt)) {
		t.Fatalf("public delivery exposed private details: %s", raw)
	}
	for _, entry := range dto.Delivery {
		if entry["id"] == string(n.ID) && entry["kind"] == "watchdog" && entry["state"] == "unknown" && entry["error"] == "DELIVERY_UNCONFIRMED" {
			return
		}
	}
	t.Fatalf("public delivery lost uncertain entry: %s", raw)
}
