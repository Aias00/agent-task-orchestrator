package sqlite

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

const observerReceipt = "12345678-1234-4234-9234-123456789abd"
const otherObserverReceipt = "12345678-1234-4234-9234-123456789abe"

func observerNotice(t *testing.T, s *Local, ctx context.Context, key string) ports.Notification {
	t.Helper()
	target := fixtureSession
	notice, err := s.EnqueueNotice(ctx, ports.Notification{TaskID: fixtureTask, DedupeKey: key,
		Kind: ports.NoticeFailure, Target: &target, Body: "synthetic notice"})
	must(t, err)
	return notice
}

func observerClaim(t *testing.T, s *Local, ctx context.Context, n ports.Notification) ports.NoticeClaim {
	t.Helper()
	c, err := s.Claim(ctx, n)
	if err != nil || c == nil {
		t.Fatalf("claim: %+v %v", c, err)
	}
	return *c
}

func observerAttempt(t *testing.T, s *Local, ctx context.Context, c ports.NoticeClaim) ports.NoticeAttempt {
	t.Helper()
	a, err := s.Begin(ctx, c, nil)
	if err != nil || a == nil {
		t.Fatalf("begin: %+v %v", a, err)
	}
	return *a
}

func observerHistory(t *testing.T, s *Local, ctx context.Context, id ports.NoticeID) ports.Notification {
	t.Helper()
	rows, err := s.NoticeHistory(ctx, fixtureTask)
	must(t, err)
	for _, n := range rows {
		if n.ID == id {
			return n
		}
	}
	t.Fatalf("missing notice %q", id)
	return ports.Notification{}
}

func observerReopen(t *testing.T, s *Local, ctx context.Context) *Local {
	t.Helper()
	reopened, err := OpenLocal(ctx, s.path, fixtureCodec{}, "observer-reopen", false, s.inspector)
	must(t, err)
	t.Cleanup(func() { _ = reopened.Close() })
	return reopened
}

func TestObserverNoticeBindingRejectsChanges(t *testing.T) {
	for _, tc := range []struct{ field, query, original, changed string }{
		{"body", "UPDATE notifications SET body=? WHERE id=?", "synthetic notice", "replaced body"},
		{"target", "UPDATE notifications SET target_session=? WHERE id=?", fixtureSession, otherObserverReceipt},
		{"origin", "UPDATE tasks SET origin_session_id=? WHERE id=?", fixtureSession, otherObserverReceipt},
	} {
		t.Run(tc.field, func(t *testing.T) {
			s, ctx, _ := fixtureLocal(t)
			n := observerNotice(t, s, ctx, tc.field)
			c := observerClaim(t, s, ctx, n)
			id := string(n.ID)
			if tc.field == "origin" {
				id = string(n.TaskID)
			}
			s.execFixture(t, ctx, tc.query, tc.changed, id)
			if a, err := s.Begin(ctx, c, nil); a != nil || err != nil {
				t.Fatalf("stale bind issued an attempt: %+v %v", a, err)
			}
			s.execFixture(t, ctx, tc.query, tc.original, id)
			a := observerAttempt(t, s, ctx, c)
			s.execFixture(t, ctx, tc.query, tc.changed, id)
			reopened := observerReopen(t, s, ctx)
			r := ports.QueueReceipt{AttemptID: a.AttemptID, Binding: a.Binding, Target: fixtureSession, MessageID: observerReceipt}
			if ok, err := reopened.Finish(ctx, a, r); ok || err != nil {
				t.Fatalf("receipt confirmed against a stale binding: %v %v", ok, err)
			}
			if got := observerHistory(t, reopened, ctx, n.ID); got.State != ports.NoticeUnknown || got.ReceiptID != nil {
				t.Fatalf("changed notice rewrote begun history: %+v", got)
			}
		})
	}
}

func TestObserverCompetingClaimsAndReceipts(t *testing.T) {
	s, ctx, _ := fixtureLocal(t)
	peer := observerReopen(t, s, ctx)
	n := observerNotice(t, s, ctx, "competing")
	type claimResult struct {
		claim *ports.NoticeClaim
		err   error
	}
	gate := make(chan struct{})
	claims := make(chan claimResult, 2)
	for _, store := range []*Local{s, peer} {
		go func() {
			<-gate
			c, err := store.Claim(ctx, n)
			claims <- claimResult{c, err}
		}()
	}
	close(gate)
	var original *ports.NoticeClaim
	for range 2 {
		res := <-claims
		if res.err != nil || res.claim != nil && original != nil {
			t.Fatalf("competing claim: %+v", res)
		}
		if res.claim != nil {
			original = res.claim
		}
	}
	if original == nil {
		t.Fatal("no claim won")
	}
	s.execFixture(t, ctx, "UPDATE notifications SET updated_at=0 WHERE id=?", n.ID)
	fresh := observerClaim(t, peer, ctx, n)
	if fresh.Token == original.Token {
		t.Fatal("expired claim token was reused")
	}
	if ok, err := s.DisposeBeforeSend(ctx, *original, ports.NoticeMuted, nil); ok || err != nil {
		t.Fatalf("superseded claim changed disposition: %v %v", ok, err)
	}
	if a, err := s.Begin(ctx, *original, nil); a != nil || err != nil {
		t.Fatalf("superseded claim issued an attempt: %+v %v", a, err)
	}
	a := observerAttempt(t, s, ctx, fresh)
	if dupe, err := peer.Begin(ctx, fresh, nil); dupe != nil || err != nil {
		t.Fatalf("began twice: %+v %v", dupe, err)
	}
	for _, state := range []ports.NoticeState{ports.NoticeMuted, ports.NoticeCancelled, ports.NoticeUnsupported, ports.NoticePending} {
		if ok, err := s.DisposeBeforeSend(ctx, fresh, state, nil); ok || err != nil {
			t.Fatalf("begun attempt was changed to %s: %v %v", state, ok, err)
		}
	}
	if ok, err := s.DisposeBeforeSend(ctx, ports.NoticeClaim{Notice: n}, ports.NoticeCancelled, nil); ok || err != nil {
		t.Fatalf("tokenless cancellation of begun attempt: %v %v", ok, err)
	}
	if ok, err := s.DisposeBeforeSend(ctx, fresh, ports.NoticeSent, nil); ok || !record.Is(err, ports.ErrUsage) {
		t.Fatalf("sent without a receipt: %v %v", ok, err)
	}
	for _, wrong := range []ports.QueueReceipt{
		{AttemptID: original.Token, Binding: a.Binding, Target: fixtureSession, MessageID: observerReceipt},
		{AttemptID: a.AttemptID, Binding: a.Binding, Target: otherObserverReceipt, MessageID: observerReceipt},
	} {
		if ok, err := s.Finish(ctx, a, wrong); ok || err != nil {
			t.Fatalf("accepted stale or foreign receipt: %v %v", ok, err)
		}
	}
	type finishResult struct {
		receipt string
		ok      bool
		err     error
	}
	finishGate := make(chan struct{})
	finishes := make(chan finishResult, 2)
	for i, store := range []*Local{s, peer} {
		go func() {
			receipt := []string{observerReceipt, otherObserverReceipt}[i]
			<-finishGate
			ok, err := store.Finish(ctx, a, ports.QueueReceipt{AttemptID: a.AttemptID, Binding: a.Binding, Target: fixtureSession, MessageID: receipt})
			finishes <- finishResult{receipt, ok, err}
		}()
	}
	close(finishGate)
	var winner string
	for range 2 {
		res := <-finishes
		if res.err != nil || res.ok && winner != "" {
			t.Fatalf("competing finish: %+v", res)
		}
		if res.ok {
			winner = res.receipt
		}
	}
	history := observerHistory(t, peer, ctx, n.ID)
	if winner == "" || history.State != ports.NoticeSent || history.ReceiptID == nil || *history.ReceiptID != winner {
		t.Fatalf("history does not match the only winning receipt %q: %+v", winner, history)
	}
	if ok, err := s.Finish(ctx, a, ports.QueueReceipt{AttemptID: a.AttemptID, Binding: a.Binding, Target: fixtureSession, MessageID: strings.ToUpper(winner)}); !ok || err != nil {
		t.Fatalf("winning receipt replay: %v %v", ok, err)
	}
	if got := observerHistory(t, peer, ctx, n.ID); !reflect.DeepEqual(got, history) {
		t.Fatalf("idempotent receipt replay changed history: %+v", got)
	}
}

func TestObserverUnfinishedVerificationFencesNextRun(t *testing.T) {
	f := newR2Fixture(t, false, nil)
	f.claim(t, r2Run)
	set, _ := f.openChecks(t)
	// Simulate process loss before SaveChecks. The durable open event remains
	// even after the dead executor has been independently discovered.
	f.execFixture(t, f.ctx, "UPDATE runs SET phase='settled' WHERE id=?", r2Run)
	f.execFixture(t, f.ctx, "UPDATE tasks SET status='blocked' WHERE id=?", fixtureTask)
	reopened := observerReopen(t, f.Local, f.ctx)
	events, err := reopened.Events(f.ctx, fixtureTask, nil, 50)
	must(t, err)
	open := 0
	for _, e := range events {
		switch e.Kind {
		case "verification_dispatch_open":
			open++
			if e.Ref.RunID == nil || *e.Ref.RunID != r2Run || e.Ref.ID != set.Dispatch.ID {
				t.Fatalf("recorded dispatch lost its binding: %+v", e.Ref)
			}
		case "verification_dispatch_resolved", "checks_finished":
			t.Fatalf("unfinished verifier gained a receipt: %+v", e)
		}
	}
	if open != 1 {
		t.Fatalf("durable verification dispatch count %d", open)
	}
	idle, err := reopened.RuntimeIdle(f.ctx, fixtureTask, &f.run.Binding.RunID)
	if err != nil || idle {
		t.Fatalf("verification loss cleared idleness gate: idle=%t err=%v", idle, err)
	}
	row, err := reopened.Task(f.ctx, fixtureTask)
	must(t, err)
	_, err = reopened.PrepareRun(f.ctx, ports.RunPreparation{Task: row.Summary.Task, RunID: r2Next, Kind: ports.RunResume, Frozen: row.Spec, ExpectedRowRevision: row.Revision})
	if !record.Is(err, ports.ErrExecutionUnknown) {
		t.Fatalf("unresolved verification permitted a new run: %v", err)
	}
	runs, err := reopened.Runs(f.ctx, fixtureTask)
	if err != nil || len(runs) != 1 || runs[0].Binding.RunID != r2Run {
		t.Fatalf("unexpected run history: %+v %v", runs, err)
	}
}

func TestDelayedTerminalNoticeRevalidatesRun(t *testing.T) {
	for _, tc := range []struct {
		kind  ports.NoticeKind
		state string
	}{{ports.NoticeCompletion, "completed"}, {ports.NoticeStopped, "stopped"}} {
		t.Run(tc.state, func(t *testing.T) {
			f := newR2Fixture(t, false, nil)
			f.execFixture(t, f.ctx, "UPDATE tasks SET status=?,origin_kind='codex',origin_session_id=? WHERE id=?", tc.state, fixtureSession, fixtureTask)
			for _, run := range []ports.RunID{r2Next, r2Run} {
				target := fixtureSession
				n, err := f.EnqueueNotice(f.ctx, ports.Notification{TaskID: fixtureTask, Kind: tc.kind, Target: &target, Body: "synthetic", DedupeKey: string(tc.kind) + ":" + string(fixtureTask) + ":" + string(run)})
				must(t, err)
				a, err := f.Begin(f.ctx, observerClaim(t, f.Local, f.ctx, n), nil)
				if err != nil || (a != nil) != (run == r2Run) {
					t.Fatalf("unexpected attempt for %s: %v, %v", run, a, err)
				}
				if run != r2Run && observerHistory(t, f.Local, f.ctx, n.ID).State != ports.NoticeCancelled {
					t.Fatal("superseded notice remained pending")
				}
			}
		})
	}
}

func TestActionableNoticeSignalConcurrentProgressWindow(t *testing.T) {
	s, ctx, _ := fixtureLocal(t)
	peer := observerReopen(t, s, ctx)
	now := time.Now()
	window := ports.ProgressKey("run-fixture", now.Add(-time.Minute), now, time.Minute)
	gate := make(chan struct{})
	results := make(chan error, 2)
	for i, ledger := range []*Local{s, peer} {
		go func() {
			<-gate
			key := window
			if i == 1 {
				key += ":" + string(record.Digest([]byte("confirmed checkpoint")))
			}
			results <- ledger.Enqueue(ctx, ports.Notification{TaskID: fixtureTask, Kind: ports.NoticeProgress,
				DedupeKey: key, Target: new(fixtureSession), Body: "synthetic progress"})
		}()
	}
	close(gate)
	for range 2 {
		must(t, <-results)
	}
	out, err := peer.Pending(ctx)
	must(t, err)
	if len(out) != 1 || ports.ProgressWindow(out[0].DedupeKey) != window {
		t.Fatalf("concurrent observers created competing progress notices: %+v", out)
	}
	claim := observerClaim(t, peer, ctx, out[0])
	if attempt, err := peer.Begin(ctx, claim, nil); err != nil || attempt != nil {
		t.Fatalf("inactive run crossed the delivery fence: %+v %v", attempt, err)
	}
	if got := observerHistory(t, peer, ctx, out[0].ID); got.State != ports.NoticeCancelled {
		t.Fatalf("inactive notice lost its disposition: %+v", got)
	}
}
