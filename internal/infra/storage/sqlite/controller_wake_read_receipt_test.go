package sqlite

import (
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func TestControllerWakeReadReceipt(t *testing.T) {
	t.Run("standalone", testStandaloneReadReceipt)
	t.Run("cluster_parent", testClusterParentReadReceipt)
}

func testStandaloneReadReceipt(t *testing.T) {
	f := newR2Fixture(t, false, nil)
	ctx := f.ctx
	block := func(id ports.RunID) ports.TaskRecord {
		t.Helper()
		f.claim(t, id)
		reason := ports.ErrorCode("WORKER_FAILED")
		_, err := f.SettleRun(ctx, ports.RunOutcome{Run: f.run.Binding, ExpectedRevision: f.current(t).Revision,
			State: "blocked", Reason: &reason})
		must(t, err)
		return f.current(t)
	}
	first := block(r2Run)
	rows, err := f.ReadNoticeFollowThrough(ctx, first, new(r2Run))
	must(t, err)
	if len(rows) != 1 || rows[0].ReadAt != nil || rows[0].Since == nil {
		t.Fatalf("unexpected initial occurrence: %+v", rows)
	}
	before := rows[0]
	read := ports.ReceiptAckRequest{ParentID: fixtureTask, Key: "read-first",
		FollowThrough: &ports.FollowThroughReceipt{Action: ports.FollowRead, Occurrence: before.ID}}
	_, err = f.AcknowledgeNoticeFollowThrough(ctx, "other", read)
	if !record.Is(err, ports.ErrForbidden) {
		t.Fatalf("non-owner read: %v", err)
	}
	count := func(want int) {
		t.Helper()
		var n int
		must(t, f.reader.QueryRowContext(ctx, "SELECT count(*) FROM events WHERE task_id=? AND kind=?", fixtureTask, followThroughEvent).Scan(&n))
		if n != want {
			t.Fatalf("got %d handling events, want %d", n, want)
		}
	}
	count(0)
	peer := observerReopen(t, f.Local, ctx)
	type reply struct {
		position ports.ConsumerPosition
		err      error
	}
	results := make(chan reply, 2)
	for _, store := range []*Local{f.Local, peer} {
		go func() {
			pos, err := store.AcknowledgeNoticeFollowThrough(ctx, "@local", read)
			results <- reply{pos, err}
		}()
	}
	var at *time.Time
	for range 2 {
		result := <-results
		must(t, result.err)
		r := result.position.FollowThrough
		if r == nil || r.ReadAt == nil || r.ReadAt.IsZero() || at != nil && !at.Equal(*r.ReadAt) ||
			r.State != before.State || r.Responsible != before.Responsible || r.ClaimedAt != nil || r.ProgressAt != nil ||
			!record.Equal(r.Since, before.Since) || record.FollowThroughPhase(*r) != "unclaimed" {
			t.Fatalf("read changed handling or the first timestamp: %+v", r)
		}
		at = r.ReadAt
	}
	must(t, peer.Close())
	reopened := observerReopen(t, f.Local, ctx)
	retry := read
	retry.Key = "read-retry"
	replay, err := reopened.AcknowledgeNoticeFollowThrough(ctx, "@local", retry)
	must(t, err)
	if replay.FollowThrough == nil || !record.Equal(replay.FollowThrough.ReadAt, at) {
		t.Fatalf("reopened duplicate lost first read: %+v", replay)
	}
	count(1)
	diagnose := ports.ReceiptAckRequest{ParentID: fixtureTask, Key: "diagnose-first",
		FollowThrough: &ports.FollowThroughReceipt{Action: ports.FollowDiagnose, Occurrence: before.ID}}
	if _, err = reopened.AcknowledgeNoticeFollowThrough(ctx, "@local", diagnose); !record.Is(err, ports.ErrStaleRequest) {
		t.Fatalf("read enabled diagnosis before claim: %v", err)
	}
	claim := ports.ReceiptAckRequest{ParentID: fixtureTask, Key: "claim-first",
		FollowThrough: &ports.FollowThroughReceipt{Action: ports.FollowTakeover, Occurrence: before.ID}}
	_, err = reopened.AcknowledgeNoticeFollowThrough(ctx, "@local", claim)
	must(t, err)
	progress, err := reopened.AcknowledgeNoticeFollowThrough(ctx, "@local", diagnose)
	must(t, err)
	if got := progress.FollowThrough; got == nil || !record.Equal(got.ReadAt, at) || got.ClaimedAt == nil || got.ProgressAt == nil {
		t.Fatalf("handling dropped explicit read: %+v", got)
	}
	count(3)
	row := f.current(t)
	_, err = f.PrepareRun(ctx, ports.RunPreparation{Task: row.Summary.Task, RunID: r2Next, Kind: ports.RunResume,
		ExpectedRowRevision: row.Revision, Frozen: row.Spec})
	must(t, err)
	next := block(r2Next)
	if _, err = reopened.AcknowledgeNoticeFollowThrough(ctx, "@local", read); !record.Is(err, ports.ErrStaleRequest) {
		t.Fatalf("late duplicate crossed a run change: %v", err)
	}
	rows, err = reopened.ReadNoticeFollowThrough(ctx, next, new(r2Next))
	must(t, err)
	if len(rows) != 2 || !rows[0].Current || rows[0].ID == before.ID || rows[0].ReadAt != nil ||
		rows[1].Current || rows[1].ID != before.ID || !record.Equal(rows[1].ReadAt, at) {
		t.Fatalf("handling crossed runs: %+v", rows)
	}
	claim.Key, claim.FollowThrough.Occurrence = "claim-next", rows[0].ID
	taken, err := reopened.AcknowledgeNoticeFollowThrough(ctx, "@local", claim)
	must(t, err)
	if got := taken.FollowThrough; got == nil || got.ReadAt != nil || got.ClaimedAt == nil {
		t.Fatalf("direct claim inferred a read: %+v", got)
	}
	count(4)
	// A direct claim has the same persisted shape as a pre-read receipt.
	reloaded := observerReopen(t, f.Local, ctx)
	var omitted bool
	must(t, reloaded.reader.QueryRowContext(ctx, `SELECT json_type(detail_json,'$.read_at') IS NULL FROM events
		WHERE task_id=? AND run_id=? AND kind=? ORDER BY id DESC LIMIT 1`, fixtureTask, r2Next, followThroughEvent).Scan(&omitted))
	if !omitted {
		t.Fatal("claim receipt contains read_at without an explicit read")
	}
	rows, err = reloaded.ReadNoticeFollowThrough(ctx, next, new(r2Next))
	must(t, err)
	if len(rows) != 2 || !rows[0].Current || rows[0].ID != claim.FollowThrough.Occurrence ||
		rows[0].State != ports.FollowClaimed || !record.Equal(rows[0].ClaimedAt, taken.FollowThrough.ClaimedAt) || rows[0].ReadAt != nil {
		t.Fatalf("reloading a legacy claim changed its evidence: %+v", rows)
	}
	count(4)
	read.Key, read.FollowThrough.Occurrence = "read-next", rows[0].ID
	late, err := reloaded.AcknowledgeNoticeFollowThrough(ctx, "@local", read)
	must(t, err)
	if got := late.FollowThrough; got == nil || got.ReadAt == nil || got.ReadAt.IsZero() || got.State != ports.FollowClaimed ||
		!record.Equal(got.ClaimedAt, taken.FollowThrough.ClaimedAt) || got.ProgressAt != nil {
		t.Fatalf("explicit read disturbed an existing claim: %+v", got)
	}
	count(5)
}

func testClusterParentReadReceipt(t *testing.T) {
	ctx := t.Context()
	s := noticeController(t)
	p, caller := noticeParentWithQuestion(t, "cluster", "blocked", "codex", r2Run, "request-00000000000000000000000000000001")
	seedDecisionParent(t, s, p)
	current := func() ports.NoticeFollowThrough {
		t.Helper()
		rows, err := s.ReadParentFollowThrough(ctx, p.Task.ID, caller.Principal)
		must(t, err)
		for _, f := range rows {
			if f.Current {
				return f
			}
		}
		t.Fatalf("no current occurrence: %+v", rows)
		return ports.NoticeFollowThrough{}
	}
	ack := func(actor ports.PrincipalID, id string) (*ports.NoticeFollowThrough, error) {
		pos, err := s.AcknowledgeReceipt(ctx, actor, ports.ReceiptAckRequest{ParentID: p.Task.ID, Key: "cluster-read",
			FollowThrough: &ports.FollowThroughReceipt{Action: ports.FollowRead, Occurrence: id}})
		return pos.FollowThrough, err
	}
	if _, err := ack(caller.Principal, current().ID); !record.Is(err, ports.ErrStaleRequest) {
		t.Fatalf("read accepted while waiting for a human: %v", err)
	}
	s.db.execFixture(t, ctx, `UPDATE workflows SET state=json_set(json_remove(state,
		'$.nodes.verify.action_items','$.nodes.verify.notice_evidence'),'$.nodes.verify.error','REVIEW_BLOCKED') WHERE id=?`, p.Task.ID)
	initial := current()
	if _, err := ack("other", initial.ID); !record.Is(err, ports.ErrForbidden) {
		t.Fatalf("foreign principal read: %v", err)
	}
	if initial.ReadAt != nil || current().ReadAt != nil {
		t.Fatal("query or denied write recorded a read")
	}
	read, err := ack(caller.Principal, initial.ID)
	must(t, err)
	if read == nil || read.ReadAt == nil || read.ClaimedAt != nil || read.State != ports.FollowPending ||
		!record.Equal(read.ParentID, &p.Task.ID) || read.TaskID != p.Children[0].Task.ID ||
		!record.Equal(read.Generation, &p.Children[0].Generation) || !record.Equal(read.Epoch, &p.Epoch) || !record.Equal(read.RunID, new(r2Run)) {
		t.Fatalf("unbound controller read: %+v", read)
	}
	must(t, s.Close())
	must(t, s.Open(ctx))
	if !record.Equal(current().ReadAt, read.ReadAt) {
		t.Fatal("controller restart lost read evidence")
	}
	for _, change := range []struct {
		update string
		value  any
	}{
		{"state=json_set(state,'$.nodes.verify.generation',?)", 1},
		{"control_epoch=control_epoch+?", 1},
		{"state=json_set(state,'$.nodes.verify.run_id',?)", r2Next},
	} {
		previous := current()
		if previous.ReadAt == nil {
			t.Fatal("missing first read before replacement")
		}
		s.db.execFixture(t, ctx, "UPDATE workflows SET "+change.update+" WHERE id=?", change.value, p.Task.ID)
		if _, err := ack(caller.Principal, previous.ID); !record.Is(err, ports.ErrStaleRequest) {
			t.Fatalf("late read accepted after %s: %v", change.update, err)
		}
		next := current()
		if next.ReadAt != nil || next.ID == previous.ID {
			t.Fatalf("new binding inherited a read: %+v", next)
		}
		_, err = ack(caller.Principal, next.ID)
		must(t, err)
	}
}
