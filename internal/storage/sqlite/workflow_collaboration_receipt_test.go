package sqlite

import (
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"strings"
	"testing"
	"testing/cryptotest"
)

func TestWorkflowUnknownTransitionAndReceiptCommitTogether(t *testing.T) {
	local, ctx, _ := fixtureLocal(t)
	if err := InitializeParents(ctx, local.path); err != nil {
		t.Fatal(err)
	}
	p, err := OpenParents(ctx, local.path, fixtureCodec{}, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	before, err := p.CreateParent(ctx, ports.ParentAdmission{
		Definition: ports.ParentDefinition{Document: record.Document(`{"base_commit":"fixture","max_parallel":1,"order":["a"],"parent":{"worker_contract":{"acceptance":[]}},"nodes":[{"id":"a","depends_on":[],"spec":{"worker_contract":{"acceptance":[]}}}]}`)},
		Request:    ports.RequestIntent{Caller: ports.Caller{Principal: "fixture"}, Operation: ports.OpSubmit, Key: "transition-receipt", Digest: "fixture"},
	})
	if err != nil {
		t.Fatal(err)
	}
	read := func() (ports.ParentSnapshot, []ports.ParentReceipt) {
		t.Helper()
		snap, err := p.Parent(ctx, before.Task.ID)
		if err != nil {
			t.Fatal(err)
		}
		receipts, err := p.ReadReceipts(ctx, "fixture", ports.ReceiptsRequest{ParentID: before.Task.ID, Consumer: "controller"})
		if err != nil {
			t.Fatal(err)
		}
		return snap, receipts.Receipts
	}
	changeState := func(s ports.ParentSnapshot) error {
		t.Helper()
		doc, err := record.Decode[record.Object](string(s.Document))
		if err != nil {
			t.Fatal(err)
		}
		nodes := record.Get[map[string]record.Object](doc, "nodes")
		if err := nodes["a"].Set("state", "unknown"); err != nil {
			t.Fatal(err)
		}
		if err := nodes["a"].Set("error", "NODE_UNAVAILABLE"); err != nil {
			t.Fatal(err)
		}
		if err := doc.Set("nodes", nodes); err != nil {
			t.Fatal(err)
		}
		after := s
		encoded, err := record.JSON(doc)
		if err != nil {
			t.Fatal(err)
		}
		after.Document = record.Document(encoded)
		return p.SaveTransition(ctx, ports.ParentTransition{Before: s, After: after})
	}
	if _, err = p.writer.ExecContext(ctx, `CREATE TRIGGER interrupt_transition AFTER UPDATE OF state_json ON workflows BEGIN SELECT RAISE(ABORT, 'synthetic interrupted transition'); END`); err != nil {
		t.Fatal(err)
	}
	if err = changeState(before); err == nil {
		t.Fatal("transition survived the injected fault")
	}
	s, receipts := read()
	if len(s.Children) != 1 || s.Children[0].State != "pending" || len(receipts) != 0 {
		t.Fatalf("rolled-back transition left state or receipt: %+v, %+v", s.Children, receipts)
	}
	if _, err = p.writer.ExecContext(ctx, `DROP TRIGGER interrupt_transition`); err != nil {
		t.Fatal(err)
	}
	if err = changeState(s); err != nil {
		t.Fatal(err)
	}
	s, receipts = read()
	if s.Children[0].State != "unknown" || len(receipts) != 1 || receipts[0].Kind != "execution_unknown" || receipts[0].ChildID == nil || *receipts[0].ChildID != s.Children[0].Task.ID {
		t.Fatalf("committed transition and receipt disagree: %+v, %+v", s.Children[0], receipts)
	}
	first := receipts[0]
	if err = changeState(s); err != nil {
		t.Fatal(err)
	}
	_, receipts = read()
	if len(receipts) != 1 || receipts[0].ID != first.ID || receipts[0].Cursor != first.Cursor {
		t.Fatalf("duplicate checkpoint changed the receipt: %+v", receipts)
	}
}

func TestWorkflowParentStopPollingUsesOnlyIndexedBit(t *testing.T) {
	local, ctx, _ := fixtureLocal(t)
	if err := InitializeParents(ctx, local.path); err != nil {
		t.Fatal(err)
	}
	p, err := OpenParents(ctx, local.path, fixtureCodec{}, false)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	row, err := p.CreateParent(ctx, ports.ParentAdmission{
		Definition: ports.ParentDefinition{Document: record.Document(`{"base_commit":"fixture","max_parallel":1,"order":["a"],"parent":{"worker_contract":{"acceptance":[]}},"nodes":[{"id":"a","depends_on":[],"spec":{"worker_contract":{"acceptance":[]}}}]}`)},
		Request:    ports.RequestIntent{Caller: ports.Caller{Principal: "fixture"}, Operation: ports.OpSubmit, Key: "poll", Digest: "fixture"},
	})
	if err != nil {
		t.Fatal(err)
	}
	member, err := p.ResolveMember(ctx, row.Children[0].Task.ID)
	if err != nil || member == nil || member.ParentID == nil || *member.ParentID != row.Task.ID {
		t.Fatalf("member index: %+v %v", member, err)
	}
	if err := p.RequestParentStop(ctx, row.Task.ID, row.Epoch); err != nil {
		t.Fatal(err)
	}
	txn, err := p.writer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer txn.Rollback()
	if _, err = txn.ExecContext(ctx, "UPDATE workflows SET status='blocked' WHERE id=?", row.Task.ID); err != nil {
		t.Fatal(err)
	}
	readonly, err := OpenParents(ctx, local.path, fixtureCodec{}, true)
	if err != nil {
		t.Fatal(err)
	}
	defer readonly.Close()
	member, err = readonly.ResolveMember(ctx, row.Children[0].Task.ID)
	if err != nil || member == nil || member.ParentID == nil || *member.ParentID != row.Task.ID {
		t.Fatalf("read-only initialized member lookup waited for writer: %+v %v", member, err)
	}
	if _, err = readonly.reader.ExecContext(ctx, "UPDATE workflows SET status='failed'"); err == nil {
		t.Fatal("read-only handle could write parent state")
	}
	if err = txn.Rollback(); err != nil {
		t.Fatal(err)
	}
	// These damaged documents must fail normal reads. STOP remains readable
	// using a read-only connection while an independent writer holds the DB.
	if _, err = p.writer.ExecContext(ctx, `UPDATE workflows SET state_json='{}',spec_digest='damaged' WHERE id=?`, row.Task.ID); err != nil {
		t.Fatal(err)
	}
	tx, err := p.writer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "UPDATE workflows SET stop_requested=0 WHERE id=?", row.Task.ID); err != nil {
		t.Fatal(err)
	}
	for range 20 {
		stopped, err := p.ParentStopped(ctx, row.Task.ID)
		if err != nil || !stopped {
			t.Fatalf("STOP read reinterpreted damaged evidence or uncommitted write: %v %v", stopped, err)
		}
	}
	if stopped, err := p.ParentStopped(ctx, "task-00000000000000000000000000000000"); stopped || !record.Is(err, ports.ErrNotFound) {
		t.Fatalf("missing STOP row: %v %v", stopped, err)
	}
	plan, err := p.reader.QueryContext(ctx, "EXPLAIN QUERY PLAN SELECT stop_requested FROM workflows WHERE id=?", row.Task.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer plan.Close()
	var id, parent, unused int
	var detail string
	if !plan.Next() || plan.Scan(&id, &parent, &unused, &detail) != nil || !strings.Contains(detail, "SEARCH workflows USING INDEX") {
		t.Fatalf("unexpected STOP lookup plan: %s", detail)
	}
}

func TestWorkflowAdmissionRejectsReservedStandaloneID(t *testing.T) {
	f, ctx, original := fixtureLocal(t)
	if err := InitializeParents(ctx, f.path); err != nil {
		t.Fatal(err)
	}
	p, err := OpenParents(ctx, f.path, fixtureCodec{}, false)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	var id ports.TaskID
	const seed = 4182
	t.Run("predict_fixture_id", func(t *testing.T) {
		cryptotest.SetGlobalRandom(t, seed)
		value, err := record.ID("task")
		if err != nil {
			t.Fatal(err)
		}
		id = ports.TaskID(value)
	})
	child := record.StableTaskID(id, "a")
	task := original
	task.Summary.Task.ID = child
	task.Worktree = nil
	task.Origin.Kind = "cli"
	if _, err = f.CreateTask(ctx, ports.TaskCreation{Task: task}); err != nil {
		t.Fatal(err)
	}
	t.Run("collision", func(t *testing.T) {
		cryptotest.SetGlobalRandom(t, seed)
		_, errno := p.CreateParent(ctx, ports.ParentAdmission{
			Definition: ports.ParentDefinition{Document: record.Document(`{"base_commit":"fixture","max_parallel":1,"order":["a"],"parent":{"worker_contract":{"acceptance":[]}},"nodes":[{"id":"a","depends_on":[],"spec":{"worker_contract":{"acceptance":[]}}}]}`)},
			Request:    ports.RequestIntent{Caller: ports.Caller{Principal: "fixture"}, Operation: ports.OpSubmit, Key: "collision", Digest: "fixture"},
		})
		if !record.Is(errno, ports.ErrTaskIDCollision) {
			t.Fatalf("admission: %v", errno)
		}
	})
	if _, err = p.Parent(ctx, id); !record.Is(err, ports.ErrNotFound) {
		t.Fatalf("colliding parent remains: %v", err)
	}
	member, err := p.ResolveMember(ctx, child)
	if err != nil || member != nil {
		t.Fatalf("colliding member remains: %+v %v", member, err)
	}
	saved, err := f.Task(ctx, child)
	if err != nil || saved.Origin.Kind != "cli" {
		t.Fatalf("standalone identity changed: %+v %v", saved.Summary, err)
	}
}
