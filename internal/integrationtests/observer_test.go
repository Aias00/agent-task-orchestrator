package integrationtests

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/observer"
	"github.com/Aias00/agent-task-orchestrator/internal/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

type noSampling struct{ observer.TaskReader }

func (noSampling) Tasks(context.Context, *ports.RepoKey) ([]ports.TaskRecord, error) { return nil, nil }

func newObserver(t *testing.T, f *localFixture, outbox ports.Outbox, sender ports.NoticeSender, parents *sqlite.Parents, fault func(ports.ErrorCode)) *observer.Observer {
	t.Helper()
	role := observer.NodeAuthority
	var parentReader observer.ParentReader
	if parents != nil {
		role = observer.LocalAuthority
		parentReader = parents
	}
	o, err := observer.New(observer.Dependencies{Role: role, Lifetime: f.ctx, Locks: platform.Locks{}, LockPath: f.path + ".fixture-observer",
		Process: ports.ProcessIdentity{PID: os.Getpid(), Birth: "fixture-observer"}, Rows: noSampling{f.store}, Parents: parentReader,
		Outbox: outbox, History: f.store, Watchdog: f.store, Inspect: f.process, Diff: &gitops.Repository{},
		Activity: func(ports.TaskID, ports.RunID) *time.Time { return nil },
		Policy: func(context.Context, *ports.RepoKey) (ports.NotificationPolicy, error) {
			return ports.NotificationPolicy{Enabled: true}, nil
		},
		Sender: sender, Fault: fault},
		observer.Schedule{Poll: 10 * time.Millisecond, Sample: time.Hour, ReadTimeout: time.Second, SendTimeout: time.Second})
	must(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, err := o.StopObserver(ctx)
		must(t, err)
	})
	return o
}

type faultOutbox struct {
	ports.Outbox
	stage   string
	reached chan<- struct{}
}

func (f faultOutbox) Claim(ctx context.Context, n ports.Notification) (*ports.NoticeClaim, error) {
	if f.stage == "claim" {
		return nil, errors.New("synthetic claim failure")
	}
	return f.Outbox.Claim(ctx, n)
}
func (f faultOutbox) Begin(ctx context.Context, c ports.NoticeClaim, w *ports.ParentNoticeWitness) (*ports.NoticeAttempt, error) {
	if f.stage == "begin" {
		return nil, errors.New("synthetic begin failure")
	}
	return f.Outbox.Begin(ctx, c, w)
}
func (f faultOutbox) Finish(ctx context.Context, a ports.NoticeAttempt, r ports.QueueReceipt) (bool, error) {
	select {
	case f.reached <- struct{}{}:
	default:
	}
	if f.stage == "finish" {
		return false, errors.New("synthetic finish loss")
	}
	return f.Outbox.Finish(ctx, a, r)
}

func signal(ch chan<- struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func awaitSignal(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(4 * time.Second):
		t.Fatal("fixture did not reach the injected boundary")
	}
}

func fixtureSQL(t *testing.T, f *localFixture, statement string, args ...any) {
	t.Helper()
	db, err := sql.Open("sqlite", f.path)
	must(t, err)
	defer func() { must(t, db.Close()) }()
	_, err = db.ExecContext(f.ctx, statement, args...)
	must(t, err)
}

func seedParent(t *testing.T, f *localFixture) (*sqlite.Parents, ports.ParentSnapshot) {
	t.Helper()
	return seedParentGraph(t, f, []string{"child"}, json.RawMessage(`[{"id":"child","depends_on":[],"spec":{"base_ref":"fixture-base","worker_contract":{"acceptance":[]}}}]`))
}

func seedParentGraph(t *testing.T, f *localFixture, order []string, nodes json.RawMessage) (*sqlite.Parents, ports.ParentSnapshot) {
	t.Helper()
	return seedParentFrom(t, f, order, nodes, ports.Caller{Principal: "fixture"}, ports.SubmissionOrigin{Kind: "codex", SessionID: pointer(session)})
}

func seedParentFrom(t *testing.T, f *localFixture, order []string, nodes json.RawMessage, caller ports.Caller, origin ports.SubmissionOrigin) (*sqlite.Parents, ports.ParentSnapshot) {
	t.Helper()
	must(t, sqlite.InitializeParents(f.ctx, f.path))
	p, err := sqlite.OpenParents(f.ctx, f.path, contract.Codec{}, false)
	must(t, err)
	t.Cleanup(func() { must(t, p.Close()) })
	spec, err := contract.Encode(map[string]any{
		"base_commit": "fixture-base", "max_parallel": 1, "order": order,
		"repo_alias": f.repo.Alias, "repo_root": f.repo.Root, "repo_key": f.repo.Key,
		"parent": json.RawMessage(`{"base_ref":"fixture-base","worker_contract":{"acceptance":[]}}`),
		"nodes":  nodes,
	})
	must(t, err)
	row, err := p.CreateParent(f.ctx, ports.ParentAdmission{Definition: ports.ParentDefinition{Document: spec},
		Request: ports.RequestIntent{Caller: caller, Operation: ports.OpSubmit, Key: "parent", Digest: "fixture-digest"},
		Origin:  origin})
	must(t, err)
	return p, row
}

func parentCheckpoint(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var doc map[string]any
	must(t, decoder.Decode(&doc))
	return doc
}

func noticeFixture(t *testing.T, f *localFixture, kind ports.NoticeKind) (ports.TaskID, *sqlite.Parents) {
	t.Helper()
	id := taskOne
	key := string(kind) + "-fixture"
	var parents *sqlite.Parents
	switch kind {
	case ports.NoticeStopped:
		f.seed(t, id, runOne, f.repo)
		f.claim(t, id, runOne)
		stop := ports.StopRequest{TaskID: id, ExpectedRun: pointer(runOne)}
		_, err := f.store.RequestStop(f.ctx, stop)
		must(t, err)
		must(t, f.store.SettleStop(f.ctx, stop, ports.ProcessUnknown))
		before, err := f.store.NoticeHistory(f.ctx, id)
		must(t, err)
		if len(before) != 0 {
			t.Fatalf("unconfirmed stop queued %d notices", len(before))
		}
		must(t, f.store.SettleStop(f.ctx, stop, ports.ProcessExited))
		must(t, f.store.SettleStop(f.ctx, stop, ports.ProcessExited))
		after, err := f.store.NoticeHistory(f.ctx, id)
		must(t, err)
		if len(after) != 1 || after[0].Kind != kind || after[0].DedupeKey != "stopped:"+string(id)+":"+string(runOne) ||
			!strings.Contains(after[0].Body, string(runOne)) {
			t.Fatalf("expected one stop notice for run %s, got %+v", runOne, after)
		}
		return id, nil
	case ports.NoticeParentBlocked, ports.NoticeParentInput:
		p, before := seedParent(t, f)
		child := before.Children[0]
		run := ports.RunID("run-00000000000000000000000000000001")
		status := "blocked"
		if kind == ports.NoticeParentInput {
			status = "waiting_input"
		}
		_, err := f.store.CreateTask(f.ctx, ports.TaskCreation{Task: ports.TaskRecord{
			Summary: ports.TaskSummary{Task: child.Task}, Origin: ports.SubmissionOrigin{Kind: "child_task"},
			Spec: ports.FrozenSpec{Document: json.RawMessage(`{"worker_contract":{"acceptance":[]}}`), Base: "fixture-base", Digest: "fixture-child"},
		}})
		must(t, err)
		fixtureSQL(t, f, "INSERT INTO runs(id,task_id,kind,phase,created_at) VALUES(?,?,'initial','settled',1)", run, child.Task.ID)
		fixtureSQL(t, f, "UPDATE tasks SET active_run_id=?,status=? WHERE id=?", run, status, child.Task.ID)
		if kind == ports.NoticeParentInput {
			_, err = f.store.OpenQuestion(f.ctx, ports.Question{TaskID: child.Task.ID, Kind: "q", Text: "Fixture parent question", Reason: "fixture"}, nil)
			must(t, err)
		}
		doc := parentCheckpoint(t, before.Document)
		doc["status"] = status
		member := doc["nodes"].(map[string]any)[child.Task.ChildName].(map[string]any)
		member["state"], member["run_id"] = status, run
		after := before
		after.Document, err = contract.Encode(doc)
		must(t, err)
		must(t, p.SaveTransition(f.ctx, ports.ParentTransition{Before: before, After: after}))
		must(t, f.store.SampleParentException(f.ctx, child.Task.ID))
		must(t, f.store.SampleParentException(f.ctx, child.Task.ID))
		return child.Task.ID, p
	case ports.NoticeParent:
		p, before := seedParent(t, f)
		parents = p
		id = before.Final.Task.ID
		doc := parentCheckpoint(t, before.Document)
		doc["status"] = "completed"
		commit := "fixture-commit"
		doc["product"] = map[string]any{"commit": commit}
		nodes := doc["nodes"].(map[string]any)
		final := nodes[before.Final.Task.ChildName].(map[string]any)
		final["state"] = "passed"
		final["artifact"] = map[string]any{"commit": commit, "task_id": id}
		after := before
		raw, err := contract.Encode(doc)
		must(t, err)
		after.Document = raw
		must(t, p.SaveTransition(f.ctx, ports.ParentTransition{Before: before, After: after}))
		b := ports.TaskBinding{ID: id, Kind: ports.FinalTask, Repository: f.repo}
		_, err = f.store.CreateTask(f.ctx, ports.TaskCreation{Task: ports.TaskRecord{Summary: ports.TaskSummary{Task: b}, Origin: ports.SubmissionOrigin{Kind: "child_task"},
			Spec: ports.FrozenSpec{Document: json.RawMessage(`{"worker_contract":{"acceptance":[]}}`), Base: "fixture-base", Digest: "fixture-final"}}})
		must(t, err)
		fixtureSQL(t, f, "UPDATE tasks SET status='completed' WHERE id=?", id)
		key = "task-completed:" + string(before.Task.ID) + ":" + commit
	default:
		row := f.seed(t, id, "", f.repo)
		if kind == ports.NoticeQuestion {
			_, err := f.store.OpenQuestion(f.ctx, ports.Question{TaskID: id, Kind: "q", Text: "Fixture question", Reason: "fixture"}, nil)
			must(t, err)
			return id, nil
		}
		if kind == ports.NoticeWatchdog {
			key = "watchdog:fixture-alert"
			now := time.Now()
			detail := json.RawMessage(fmt.Sprintf(`{"observer_progress":"quiet","observer_revision":%d}`, row.Revision))
			must(t, f.store.SaveWatchdog(f.ctx, ports.WatchdogSample{Task: row.Summary.Task, Revision: row.Revision, At: now, State: ports.ObservationWitnessed, Detail: detail},
				[]ports.WatchdogAlert{{ID: "fixture-alert", TaskID: id, State: "active", Kind: "fixture", LastSeenAt: now, Detail: json.RawMessage(`{}`)}}))
		}
	}
	n := ports.Notification{DedupeKey: key, TaskID: id, Kind: kind, Target: pointer(session), Body: "fixture message"}
	must(t, f.store.Enqueue(f.ctx, n))
	must(t, f.store.Enqueue(f.ctx, n))
	return id, parents
}

func TestC09OutboxEffectFaultMatrix(t *testing.T) {
	const receipt = "12345678-1234-4234-9234-123456789abd"
	for _, kind := range []ports.NoticeKind{ports.NoticeCompletion, ports.NoticeStopped, ports.NoticeFailure, ports.NoticeQuestion, ports.NoticeWatchdog, ports.NoticeParent, ports.NoticeParentBlocked, ports.NoticeParentInput} {
		for _, stage := range []string{"claim", "begin", "send", "finish", "success"} {
			t.Run(string(kind)+"/"+stage, func(t *testing.T) {
				f := newLocal(t)
				id, parents := noticeFixture(t, f, kind)
				calls := 0
				ch := make(chan struct{}, 1)
				q, err := observer.NewQueueSender(observer.QueueConfig{Binary: f.root + "/synthetic-queue", CodexHome: os.Getenv("CODEX_HOME"), Directory: f.root,
					VerifySession: func(_ context.Context, home, target string) (bool, error) {
						return home == os.Getenv("CODEX_HOME") && target == session, nil
					},
					Exec: fixtureExec(func(_ context.Context, r ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
						calls++
						if len(r.Argv) != 6 || r.Argv[2] != "--thread" || r.Argv[3] != session {
							return ports.ProcessResult{}, errors.New("wrong synthetic queue target")
						}
						if stage == "send" {
							return ports.ProcessResult{ExitCode: pointer(0), Stdout: []byte("unrecognized queue response")}, nil
						}
						return ports.ProcessResult{ExitCode: pointer(0), Stdout: []byte("Queued message " + strings.ToUpper(receipt) + " for thread " + session + ".\n")}, nil
					})})
				must(t, err)
				o := newObserver(t, f, faultOutbox{Outbox: f.store, stage: stage, reached: ch}, q, parents, func(code ports.ErrorCode) {
					if code == "OUTBOX_DELIVERY_UNCONFIRMED" {
						signal(ch)
					}
				})
				_, err = o.StartObserver(f.ctx)
				must(t, err)
				awaitSignal(t, ch)
				_, err = o.StopObserver(f.ctx)
				must(t, err)
				want, wantCalls := ports.NoticeUnknown, 1
				switch stage {
				case "claim":
					want, wantCalls = ports.NoticePending, 0
				case "begin":
					want, wantCalls = ports.NoticeClaimed, 0
				case "success":
					want = ports.NoticeSent
				}
				history, err := f.store.NoticeHistory(f.ctx, id)
				must(t, err)
				if len(history) != 1 || history[0].State != want || calls != wantCalls {
					t.Fatalf("state=%+v calls=%d want %s/%d", history, calls, want, wantCalls)
				}
				if want == ports.NoticeSent {
					if history[0].ReceiptID == nil || *history[0].ReceiptID != receipt {
						t.Fatalf("valid confirmation did not persist a normalized receipt: %+v", history)
					}
				} else if history[0].ReceiptID != nil {
					t.Fatalf("unconfirmed notice retained a receipt: %+v", history)
				}
				if want == ports.NoticeUnknown {
					reopened, err := sqlite.OpenLocal(f.ctx, f.path, contract.Codec{}, "restart", false)
					must(t, err)
					defer func() { must(t, reopened.Close()) }()
					pending, err := reopened.Pending(f.ctx)
					must(t, err)
					if len(pending) != 0 {
						t.Fatalf("unknown attempt eligible after restart: %+v", pending)
					}
					if kind == ports.NoticeWatchdog && stage == "send" {
						sample, alerts, err := reopened.ReadWatchdog(f.ctx, id)
						must(t, err)
						if sample == nil || len(alerts) != 1 || alerts[0].NotificationState != string(ports.NoticeUnknown) {
							t.Fatalf("stale sample hid the delivery ledger: sample=%+v alerts=%+v", sample, alerts)
						}
						sample.At = sample.At.Add(time.Second)
						alerts[0].NotificationState = string(ports.NoticePending)
						must(t, reopened.SaveWatchdog(f.ctx, *sample, alerts))
						_, alerts, err = reopened.ReadWatchdog(f.ctx, id)
						must(t, err)
						if len(alerts) != 1 || alerts[0].NotificationState != string(ports.NoticeUnknown) {
							t.Fatalf("fresh sample rewound notification history: %+v", alerts)
						}
					}
				}
			})
		}
	}
}

func TestC10QuestionRollbackAndAnswerBeforeBegin(t *testing.T) {
	f := newLocal(t)
	row := f.seed(t, taskOne, "", f.repo)
	fixtureSQL(t, f, `CREATE TRIGGER fail_notice BEFORE INSERT ON notifications BEGIN SELECT RAISE(ABORT,'synthetic outbox fault'); END`)
	id := ports.RequestID("request-00000000000000000000000000000001")
	q := ports.Question{ID: id, TaskID: taskOne, Kind: "q", Text: "Synthetic question", Reason: "fixture"}
	if _, err := f.store.OpenQuestion(f.ctx, q, nil); err == nil {
		t.Fatal("question committed despite outbox fault")
	}
	_, err := f.store.Question(f.ctx, id)
	requireCode(t, err, ports.ErrNotFound)
	after, err := f.store.Task(f.ctx, taskOne)
	must(t, err)
	events, err := f.store.Events(f.ctx, taskOne, nil, 10)
	must(t, err)
	history, err := f.store.NoticeHistory(f.ctx, taskOne)
	must(t, err)
	if after.Revision != row.Revision || after.Summary.State != row.Summary.State || len(events) != 0 || len(history) != 0 {
		t.Fatalf("question/outbox transaction left effects: state=%s events=%+v outbox=%+v", after.Summary.State, events, history)
	}
	fixtureSQL(t, f, "DROP TRIGGER fail_notice")
	_, err = f.store.OpenQuestion(f.ctx, q, nil)
	must(t, err)
	pending, err := f.store.Pending(f.ctx)
	must(t, err)
	if len(pending) != 1 {
		t.Fatalf("pending=%+v", pending)
	}
	c, err := f.store.Claim(f.ctx, pending[0])
	must(t, err)
	if c == nil {
		t.Fatal("missing question claim")
	}
	path := "/api/v1/tasks/" + string(taskOne) + "/questions/" + string(id) + "/answer"
	requireReply(t, replyFrom(t, f.handler(), request(f.ctx, "POST", path, `{"answer":"yes"}`, "answer-fixture")), "")
	attempt, err := f.store.Begin(f.ctx, *c, nil)
	must(t, err)
	if attempt != nil {
		t.Fatalf("answered question started delivery: %+v", attempt)
	}
	history, err = f.store.NoticeHistory(f.ctx, taskOne)
	must(t, err)
	if len(history) != 1 || history[0].State != ports.NoticeCancelled || history[0].Reason == nil || *history[0].Reason != "QUESTION_NOT_OPEN" {
		t.Fatalf("notice history=%+v", history)
	}
	pending, err = f.store.Pending(f.ctx)
	must(t, err)
	if len(pending) != 0 {
		t.Fatalf("answered question still eligible for sending: %+v", pending)
	}
}

func TestC10ParentStopInvalidatesClaimedCompletion(t *testing.T) {
	f := newLocal(t)
	id, p := noticeFixture(t, f, ports.NoticeParent)
	member, err := p.ResolveMember(f.ctx, id)
	must(t, err)
	if member == nil || member.ParentID == nil {
		t.Fatal("missing final membership")
	}
	before, err := p.Parent(f.ctx, *member.ParentID)
	must(t, err)
	pending, err := f.store.Pending(f.ctx)
	must(t, err)
	if len(pending) != 1 || before.Final.Artifact == nil {
		t.Fatalf("missing completion witness: %+v %+v", before.Final, pending)
	}
	claim, err := f.store.Claim(f.ctx, pending[0])
	must(t, err)
	if claim == nil {
		t.Fatal("missing completion claim")
	}
	stale := ports.ParentNoticeWitness{ParentID: before.Task.ID, FinalID: id, Commit: before.Final.Artifact.Commit, Epoch: before.Epoch, Target: session}
	engine := parent.Engine{Authority: p, LocalLeases: p}
	requireCode(t, engine.RequestStop(f.ctx, before.Task.ID), ports.ErrNotResumable)
	requireCode(t, p.RequestParentStop(f.ctx, before.Task.ID, before.Epoch), ports.ErrNotResumable)
	setStatus := func(status string) {
		t.Helper()
		doc := parentCheckpoint(t, before.Document)
		doc["status"] = status
		after := before
		after.Document, err = contract.Encode(doc)
		must(t, err)
		must(t, p.SaveTransition(f.ctx, ports.ParentTransition{Before: before, After: after}))
		before, err = p.Parent(f.ctx, before.Task.ID)
		must(t, err)
	}
	setStatus("notifying")
	requireCode(t, engine.RequestStop(f.ctx, before.Task.ID), ports.ErrNotResumable)
	requireCode(t, p.RequestParentStop(f.ctx, before.Task.ID, before.Epoch), ports.ErrNotResumable)
	before, err = p.Parent(f.ctx, before.Task.ID)
	must(t, err)
	if before.Stop || before.Epoch != stale.Epoch {
		t.Fatalf("terminal STOP changed parent authority: %+v", before)
	}
	// Simulate reopening the parent and STOP winning the storage fence.
	setStatus("queued")
	must(t, engine.RequestStop(f.ctx, before.Task.ID))
	stopped, err := p.Parent(f.ctx, before.Task.ID)
	must(t, err)
	if !stopped.Stop || stopped.Epoch != before.Epoch+1 {
		t.Fatalf("STOP did not advance parent authority: %+v", stopped)
	}
	must(t, p.RequestParentStop(f.ctx, before.Task.ID, stopped.Epoch))
	requireCode(t, p.RequestParentStop(f.ctx, before.Task.ID, before.Epoch), ports.ErrBusy)
	attempt, err := f.store.Begin(f.ctx, *claim, &stale)
	must(t, err)
	history, err := f.store.NoticeHistory(f.ctx, id)
	must(t, err)
	if attempt != nil || len(history) != 1 || history[0].State != ports.NoticeCancelled {
		t.Fatalf("stale final acquired send intent: %+v %+v", attempt, history)
	}
}

func maintenance(t *testing.T, ctx context.Context, args ...string) envelope.Result {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code, handled := cli.RunStandalone(ctx, cli.Options{Out: &stdout, Err: &stderr}, args)
	if !handled || stdout.Len() == 0 {
		t.Fatalf("maintenance %v code=%d stdout=%q stderr=%q", args, code, stdout.String(), stderr.String())
	}
	return decode[envelope.Result](t, stdout.Bytes())
}

func TestC11CLIUpgradeRetainsNotificationHistory(t *testing.T) {
	f := newLocal(t)
	f.seed(t, taskOne, "", f.repo)
	// Select the synthetic file through the host's prior layout path.
	t.Setenv("ATO_HOME", f.root)
	for _, key := range []string{"sent", "unknown", "pending"} {
		must(t, f.store.Enqueue(f.ctx, ports.Notification{DedupeKey: key, TaskID: taskOne, Kind: ports.NoticeCompletion, Body: key, Target: pointer(session)}))
		if key == "pending" {
			break
		}
		list, err := f.store.Pending(f.ctx)
		must(t, err)
		if len(list) != 1 {
			t.Fatalf("unexpected pending: %+v", list)
		}
		claim, err := f.store.Claim(f.ctx, list[0])
		must(t, err)
		if claim == nil {
			t.Fatal("missing claim")
		}
		a, err := f.store.Begin(f.ctx, *claim, nil)
		must(t, err)
		if a == nil {
			t.Fatal("missing begin")
		}
		if key == "sent" {
			ok, err := f.store.Finish(f.ctx, *a, ports.QueueReceipt{AttemptID: a.AttemptID, Binding: a.Binding, Target: session, MessageID: "12345678-1234-4234-9234-123456789abd"})
			must(t, err)
			if !ok {
				t.Fatal("fixture receipt rejected")
			}
		}
	}
	_, err := f.store.CommitDrain(f.ctx, "fixture", ports.Drain)
	must(t, err)
	requireReply(t, maintenance(t, f.ctx, "system", "rollback", "--confirm"), "")
	requireCode(t, f.store.Enqueue(f.ctx, ports.Notification{DedupeKey: "late", TaskID: taskOne, Kind: ports.NoticeCompletion}), ports.ErrLocalSchemaMismatch)
	fixtureSQL(t, f, `INSERT INTO notifications(id,dedupe_key,task_id,kind,target_session,body,state,created_at,updated_at)
		VALUES('notice-00000000000000000000000000000042','legacy-pending',?,?,?,?, 'pending',1,1)`, taskOne, ports.NoticeCompletion, session, "synthetic schema 5 write")
	requireReply(t, maintenance(t, f.ctx, "system", "drain-legacy", "--confirm"), "")
	requireReply(t, maintenance(t, f.ctx, "system", "migrate", "--confirm"), "")
	history, err := f.store.NoticeHistory(f.ctx, taskOne)
	must(t, err)
	states := map[string]ports.NoticeState{}
	for _, row := range history {
		states[row.DedupeKey] = row.State
	}
	if len(states) != 4 || states["sent"] != ports.NoticeSent || states["unknown"] != ports.NoticeUnknown || states["pending"] != ports.NoticeUnknown || states["legacy-pending"] != ports.NoticeUnknown {
		t.Fatalf("history changed across migration: %+v", states)
	}
	pending, err := f.store.Pending(f.ctx)
	must(t, err)
	if len(pending) != 0 {
		t.Fatalf("history became eligible: %+v", pending)
	}
}

func TestC18VersionAndPartialInitializationRetry(t *testing.T) {
	isolated(t)
	ctx := t.Context()
	layout := host.LayoutFromEnv()
	var out bytes.Buffer
	code, handled := cli.RunStandalone(ctx, cli.Options{Out: &out, Err: &out}, []string{"--version"})
	if code != 0 || !handled || strings.TrimSpace(out.String()) != "ato "+host.Version {
		t.Fatalf("version: %s", out.String())
	}
	if _, err := os.Stat(layout.TasksDB); !os.IsNotExist(err) {
		t.Fatalf("version changed the ledger: %v", err)
	}
	_, err := host.Bootstrap(ctx)
	requireCode(t, err, ports.ErrLocalSchemaMismatch)
	must(t, os.MkdirAll(layout.RequestsDB, 0700))
	failed := maintenance(t, ctx, "system", "initialize", "--target", "node", "--confirm")
	if failed.OK || failed.Error == nil {
		t.Fatalf("partial initialization succeeded: %+v", failed)
	}
	if _, err = os.Stat(layout.TasksDB); err != nil {
		t.Fatalf("first database was not committed before fault: %v", err)
	}
	must(t, os.Remove(layout.RequestsDB))
	for range 2 {
		requireReply(t, maintenance(t, ctx, "system", "initialize", "--target", "node", "--confirm"), "")
	}
	store, err := sqlite.OpenNode(ctx, layout.NodeJournalDB, contract.Codec{}, true)
	must(t, err)
	must(t, store.Close())
}

func TestC18ReportingVersionPreservesHistoricalOwner(t *testing.T) {
	f := newLocal(t)
	f.queries.Layout = host.LayoutFromEnv()
	f.seed(t, taskOne, runOne, f.repo)
	identity := ports.ProcessIdentity{PID: os.Getpid(), Birth: "fixture-previous-incarnation"}
	_, err := f.store.ClaimRun(f.ctx, ports.RunClaim{TaskID: taskOne, RunID: runOne, Identity: identity, RuntimeVersion: "fixture-previous-version"})
	must(t, err)
	r := replyFrom(t, f.handler(), request(f.ctx, "GET", "/api/v1/runtime", "", ""))
	requireReply(t, r, "")
	report := decode[ports.RuntimeReport](t, r.Data)
	if report.Runtime.Declaration.Version != host.Version || len(report.RunOwners) != 1 {
		t.Fatalf("missing reporter or run owner: %+v", report)
	}
	owner := report.RunOwners[0]
	if owner.TaskID != taskOne || owner.RunID != runOne || owner.Runtime.Declaration.Version != "fixture-previous-version" || owner.Runtime.Current {
		t.Fatalf("reporting code replaced historical owner: %+v", owner)
	}
}

func TestC09ParentExceptionFencesCurrentRevision(t *testing.T) {
	for _, state := range []string{"running", "blocked"} {
		t.Run(state, func(t *testing.T) {
			f := newLocal(t)
			id, _ := noticeFixture(t, f, ports.NoticeParentBlocked)
			pending, err := f.store.Pending(f.ctx)
			must(t, err)
			if len(pending) != 1 {
				t.Fatalf("pending: %+v", pending)
			}
			claim, err := f.store.Claim(f.ctx, pending[0])
			must(t, err)
			if claim == nil {
				t.Fatal("missing claim")
			}
			fixtureSQL(t, f, "UPDATE tasks SET status=?,revision=revision+1 WHERE id=?", state, id)
			attempt, err := f.store.Begin(f.ctx, *claim, nil)
			must(t, err)
			if attempt != nil {
				t.Fatal("stale notification consumed send intent")
			}
			history, err := f.store.NoticeHistory(f.ctx, id)
			must(t, err)
			if len(history) != 1 || history[0].State != ports.NoticeCancelled {
				t.Fatalf("history: %+v", history)
			}
		})
	}
}

func TestC09ParentExceptionStopsAtGenerationAndOrdinaryPass(t *testing.T) {
	f := newLocal(t)
	id, parents := noticeFixture(t, f, ports.NoticeParentBlocked)
	binding, err := parents.ResolveMember(f.ctx, id)
	must(t, err)
	if binding == nil || binding.ParentID == nil {
		t.Fatal("missing parent membership")
	}
	before, err := parents.Parent(f.ctx, *binding.ParentID)
	must(t, err)
	pending, err := f.store.Pending(f.ctx)
	must(t, err)
	if len(pending) != 1 {
		t.Fatalf("pending: %+v", pending)
	}
	claim, err := f.store.Claim(f.ctx, pending[0])
	must(t, err)
	if claim == nil {
		t.Fatal("missing claim")
	}
	doc := parentCheckpoint(t, before.Document)
	member := doc["nodes"].(map[string]any)[binding.ChildName].(map[string]any)
	member["generation"] = 1
	after := before
	after.Document, err = contract.Encode(doc)
	must(t, err)
	must(t, parents.SaveTransition(f.ctx, ports.ParentTransition{Before: before, After: after}))
	attempt, err := f.store.Begin(f.ctx, *claim, nil)
	must(t, err)
	if attempt != nil {
		t.Fatal("replaced generation announced a stale block")
	}
	before, err = parents.Parent(f.ctx, *binding.ParentID)
	must(t, err)
	member["state"] = "passed"
	after = before
	after.Document, err = contract.Encode(doc)
	must(t, err)
	must(t, parents.SaveTransition(f.ctx, ports.ParentTransition{Before: before, After: after}))
	must(t, f.store.SampleParentException(f.ctx, id))
	history, err := f.store.NoticeHistory(f.ctx, id)
	must(t, err)
	if len(history) != 1 || history[0].State != ports.NoticeCancelled {
		t.Fatalf("unexpected notice after ordinary pass: %+v", history)
	}
}
