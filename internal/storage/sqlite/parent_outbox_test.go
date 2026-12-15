package sqlite

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

func TestParentOutboxNoRunPersistsAcrossReopenAndFencesSettlement(t *testing.T) {
	p, ctx, member, f := fixtureParentLaunch(t)
	// Put a verified-shape submission origin in the historical parent row;
	// the intent must be created by the normal transition, without a child row.
	if err := p.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE workflows SET state_json=json_set(state_json,'$.origin',json_array('codex',?)) WHERE id=?`, fixtureSession, f.ParentID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	change := func(state string, gen ports.Generation) ports.ParentSnapshot {
		t.Helper()
		before, err := p.Parent(ctx, f.ParentID)
		if err != nil {
			t.Fatal(err)
		}
		doc, err := record.Decode[record.Object](string(before.Document))
		if err != nil {
			t.Fatal(err)
		}
		nodes := record.Get[map[string]record.Object](doc, "nodes")
		for k, v := range map[string]any{"state": state, "run_id": nil, "generation": gen, "error": "CHECKS_FAILED"} {
			if err := nodes["child"].Set(k, v); err != nil {
				t.Fatal(err)
			}
		}
		if err := doc.Set("nodes", nodes); err != nil {
			t.Fatal(err)
		}
		after := before
		after.Document, err = json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		if err := p.SaveTransition(ctx, ports.ParentTransition{Before: before, After: after}); err != nil {
			t.Fatal(err)
		}
		return before
	}
	change("blocked", 2)
	change("blocked", 2)
	writer, err := OpenParents(ctx, p.taskDB, fixtureCodec{}, false)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	outbox := record.ParentOutbox{Store: writer}
	pending, err := outbox.Pending(ctx)
	if err != nil || len(pending) != 1 || pending[0].TaskID != f.ParentID || pending[0].Target == nil || *pending[0].Target != fixtureSession {
		t.Fatalf("pending %+v %v", pending, err)
	}
	first, err := outbox.Claim(ctx, pending[0])
	if err != nil || first == nil {
		t.Fatalf("claim %v %v", first, err)
	}
	if again, err := outbox.Claim(ctx, pending[0]); err != nil || again != nil {
		t.Fatalf("second claim %v %v", again, err)
	}
	change("waiting_input", 3)
	if stale, err := outbox.Begin(ctx, *first, nil); err != nil || stale != nil {
		t.Fatalf("stale generation reached sender %v %v", stale, err)
	}
	pending, err = outbox.Pending(ctx)
	if err != nil || len(pending) != 1 || pending[0].Kind != ports.NoticeParentInput {
		t.Fatalf("new incident %+v %v", pending, err)
	}
	claim, err := outbox.Claim(ctx, pending[0])
	if err != nil || claim == nil {
		t.Fatalf("claim %v %v", claim, err)
	}
	attempt, err := outbox.Begin(ctx, *claim, nil)
	if err != nil || attempt == nil || attempt.Notice.State != ports.NoticeUnknown {
		t.Fatalf("begin %v %v", attempt, err)
	}
	pending, err = outbox.Pending(ctx)
	if err != nil || len(pending) != 0 {
		t.Fatalf("unknown attempt became eligible %+v %v", pending, err)
	}
	receipt := ports.QueueReceipt{AttemptID: attempt.AttemptID, Binding: attempt.Binding, Target: "different", MessageID: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"}
	if ok, err := outbox.Finish(ctx, *attempt, receipt); ok || !record.Is(err, ports.ErrInvalidEvidence) {
		t.Fatalf("wrong target settled %v %v", ok, err)
	}
	forged := *attempt
	other := "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	forged.Notice.Target, receipt.Target = &other, other
	if ok, err := outbox.Finish(ctx, forged, receipt); ok || err != nil {
		t.Fatalf("matching forged attempt and receipt targeted another session: %v %v", ok, err)
	}
	receipt.Target = fixtureSession
	if ok, err := outbox.Finish(ctx, *attempt, receipt); !ok || err != nil {
		t.Fatalf("matching receipt %v %v", ok, err)
	}
	history, err := writer.ParentNoticeHistory(ctx, f.ParentID)
	if err != nil || len(history) != 2 || history[1]["state"] != ports.NoticeSent || history[1]["child_task_id"] != member.ID {
		t.Fatalf("history %+v %v", history, err)
	}
	wire, _ := json.Marshal(history)
	if strings.Contains(string(wire), fixtureSession) || strings.Contains(string(wire), receipt.MessageID) {
		t.Fatalf("private route in projection %s", wire)
	}
	visible, err := p.Parent(ctx, f.ParentID)
	if err != nil || strings.Contains(string(visible.Document), record.ParentNoticeField) {
		t.Fatalf("checkpoint exposed private outbox %s %v", visible.Document, err)
	}
}

func TestParentProgressDedupesAndCancelsAfterStop(t *testing.T) {
	p, ctx, _, f := fixtureParentLaunch(t)
	err := p.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE workflows SET created_at=?,status='running',state_json=json_set(state_json,
			'$.status','running','$.origin',json_array('codex',?),'$.nodes.child.state','running') WHERE id=?`,
			record.Now()-11*60, fixtureSession, f.ParentID)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := p.SampleParentProgress(ctx, f.ParentID, 10*time.Minute, ports.NotificationVerbose, func(p ports.ParentSnapshot, _ time.Time) string {
			return "checkpoint " + p.Children[0].State
		}); err != nil {
			t.Fatal(err)
		}
	}
	box := record.ParentOutbox{Store: p}
	pending, err := box.Pending(ctx)
	if err != nil || len(pending) != 1 || pending[0].Kind != ports.NoticeProgress ||
		pending[0].TaskID != f.ParentID || !strings.Contains(pending[0].Body, "checkpoint running") {
		t.Fatalf("expected one parent summary, got %+v %v", pending, err)
	}
	claim, err := box.Claim(ctx, pending[0])
	if err != nil || claim == nil {
		t.Fatalf("expected live claim, got %+v %v", claim, err)
	}
	if err := p.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE workflows SET stop_requested=1 WHERE id=?", f.ParentID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if a, err := box.Begin(ctx, *claim, nil); err != nil || a != nil {
		t.Fatalf("stopped parent reached delivery %+v %v", a, err)
	}
}
