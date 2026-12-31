package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	parentfixture "github.com/Aias00/agent-task-orchestrator/internal/testkit/testfixture/parent"
)

var _ parent.LocalAuthority = (*Parents)(nil)

func fixtureParentLaunch(t *testing.T) (*Parents, context.Context, ports.TaskBinding, ports.ParentFence) {
	t.Helper()
	s, ctx, _ := fixtureLocal(t)
	must(t, InitializeParents(ctx, s.path))
	p, err := OpenParents(ctx, s.path, fixtureCodec{}, false)
	must(t, err)
	t.Cleanup(func() { p.Close() })
	before, err := p.CreateParent(ctx, ports.ParentAdmission{
		Definition: ports.ParentDefinition{Document: parentfixture.Frozen(t, record.Document(`{"base_commit":"fixture-base","max_parallel":1,"order":["child"],"parent":{"worker_contract":{"acceptance":[]}},"nodes":[{"id":"child","depends_on":[],"spec":{"worker_contract":{"acceptance":[]}}}]}`))},
		Request:    ports.RequestIntent{Caller: ports.Caller{Principal: "fixture"}, Operation: ports.OpSubmit, Key: "parent-launch", Digest: "digest"},
	})
	must(t, err)
	manifest := record.Document(`{"base_commit":"fixture-base"}`)
	stage, err := record.Decode[record.Object](string(before.Document))
	must(t, err)
	nodes := record.Get[map[string]record.Object](stage, "nodes")
	oldRun := ports.RunID("run-00000000000000000000000000000001")
	node := nodes["child"]
	for key, value := range map[string]any{"state": "resuming", "manifest": manifest, "generation": 2, "run_id": oldRun} {
		if err = node.Set(key, value); err != nil {
			t.Fatal(err)
		}
	}
	if err = stage.Set("nodes", nodes); err != nil {
		t.Fatal(err)
	}
	doc, err := record.JSON(stage)
	must(t, err)
	after := before
	after.Document = record.Document(doc)
	if err = p.SaveTransition(ctx, ports.ParentTransition{Before: before, After: after}); err != nil {
		t.Fatal(err)
	}
	digest := record.Digest(manifest)
	return p, ctx, before.Children[0].Task, ports.ParentFence{ParentID: before.Task.ID, ChildName: "child", ControlEpoch: before.Epoch,
		Generation: 2, RunID: &oldRun, ManifestSHA: &digest}
}

func TestOpenParentWriterRejectsWritesAfterSchemaRollback(t *testing.T) {
	p, ctx, _, fence := fixtureParentLaunch(t)
	before, err := p.Parent(ctx, fence.ParentID)
	must(t, err)
	must(t, MigrateParents(ctx, p.taskDB, true))

	if err := p.RequestParentStop(ctx, fence.ParentID, before.Epoch); !record.Is(err, ports.ErrUnsupportedVersion) {
		t.Errorf("stale writer returned %v, want unsupported schema", err)
	}
	reader, err := OpenParents(ctx, p.taskDB, fixtureCodec{}, true)
	must(t, err)
	defer reader.Close()
	after, err := reader.Parent(ctx, fence.ParentID)
	must(t, err)
	if reader.version != 3 || after.Stop != before.Stop || after.Epoch != before.Epoch ||
		!after.Updated.Equal(before.Updated) || !bytes.Equal(after.Document, before.Document) {
		t.Fatalf("parent changed after rollback: schema=%d stop=%v epoch=%d", reader.version, after.Stop, after.Epoch)
	}
	must(t, MigrateParents(ctx, p.taskDB, true))
	must(t, reader.read(ctx, func(tx *sql.Tx) error {
		v, err := version(ctx, tx)
		if err != nil || v != 3 {
			t.Fatalf("repeated rollback version %d: %v", v, err)
		}
		var n int
		return tx.QueryRowContext(ctx, "SELECT count(*) FROM workflows INDEXED BY workflows_active WHERE "+activeParents).Scan(&n)
	}))
	// Exercise the previous writer's exact schema fence. A compatibility
	// reader alone can open multiple versions and would miss a bad rollback.
	old, err := open(ctx, ParentPath(p.taskDB), 3, ports.ErrUnsupportedVersion, false)
	must(t, err)
	defer old.Close()
	previous := Parents{database: old, taskDB: p.taskDB, codec: fixtureCodec{}}
	must(t, previous.RequestParentStop(ctx, fence.ParentID, before.Epoch))
	recovered, err := previous.Parent(ctx, fence.ParentID)
	must(t, err)
	if !recovered.Stop {
		t.Fatal("schema 3 writer could not persist STOP after rollback")
	}
}

func TestLocalLaunchFenceRejectsStaleBindingAndMirror(t *testing.T) {
	p, ctx, member, f := fixtureParentLaunch(t)
	start := func(context.Context, ports.ParentSnapshot) error {
		t.Fatal("invalid binding reached spawn")
		return nil
	}
	wrongManifest := ports.SHA256("wrong")
	for _, tc := range []struct {
		name string
		edit func(*ports.ParentFence)
		code ports.ErrorCode
	}{
		{"epoch", func(v *ports.ParentFence) { v.ControlEpoch++ }, ports.ErrStaleRequest},
		{"generation", func(v *ports.ParentFence) { v.Generation++ }, ports.ErrBindingChanged},
		{"run", func(v *ports.ParentFence) { v.RunID = nil }, ports.ErrBindingChanged},
		{"manifest", func(v *ports.ParentFence) { v.ManifestSHA = &wrongManifest }, ports.ErrBindingChanged},
		{"PG owner", func(v *ports.ParentFence) { v.Owner, v.Fence = "scheduler", 1 }, ports.ErrForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := f
			tc.edit(&changed)
			called := false
			err := p.WithLocalLaunchFence(ctx, changed, member.ID, func(context.Context, ports.ParentSnapshot) error { called = true; return nil })
			if called || !record.Is(err, tc.code) {
				t.Fatalf("invalid binding called=%v err=%v", called, err)
			}
		})
	}
	if err := p.WithLocalLaunchFence(ctx, f, f.ParentID, start); !record.Is(err, ports.ErrBindingChanged) {
		t.Fatalf("wrong task ID returned %v", err)
	}
	p.execFixture(t, ctx, "UPDATE workflows SET state_json=json_set(state_json,'$.cluster_mirror',json('true')) WHERE id=?", f.ParentID)
	if err := p.WithLocalLaunchFence(ctx, f, member.ID, start); !record.Is(err, ports.ErrForbidden) {
		t.Fatalf("mirror admitted local launch: %v", err)
	}
}

func TestLocalLaunchFenceKeepsStopSerializedThroughCallbackError(t *testing.T) {
	p, ctx, member, f := fixtureParentLaunch(t)
	other, err := OpenParents(ctx, p.taskDB, fixtureCodec{}, false)
	must(t, err)
	t.Cleanup(func() { other.Close() })
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	t.Cleanup(cancel)
	launchCtx, cancelLaunch := context.WithCancel(ctx)
	t.Cleanup(cancelLaunch)
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unlock := func() { once.Do(func() { close(release) }) }
	t.Cleanup(unlock)
	launch := make(chan error, 1)
	lost := errors.New("synthetic lost launch acknowledgement")
	go func() {
		launch <- p.WithLocalLaunchFence(launchCtx, f, member.ID, func(context.Context, ports.ParentSnapshot) error {
			close(entered)
			<-release
			return lost
		})
	}()
	select {
	case <-entered:
	case err := <-launch:
		t.Fatalf("launch never entered: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// Even canceling the initiating request cannot release the writer until
	// the short spawn call returns. Use an independent writer to detect it.
	cancelLaunch()
	tx, err := other.writer.BeginTx(ctx, nil)
	if err == nil {
		_ = tx.Rollback()
		t.Fatal("competing STOP writer entered before spawn returned")
	}
	if !isBusy(err) {
		t.Fatalf("competing writer returned %v", err)
	}
	stop := make(chan error, 1)
	go func() { stop <- other.RequestParentStop(ctx, f.ParentID, f.ControlEpoch) }()
	unlock()
	if err = <-launch; !errors.Is(err, lost) {
		t.Fatalf("launch callback error was lost: %v", err)
	}
	if err = <-stop; err != nil {
		t.Fatal(err)
	}
	if err = p.WithLocalLaunchFence(ctx, f, member.ID, func(context.Context, ports.ParentSnapshot) error {
		t.Fatal("STOP won but replay reached spawn")
		return nil
	}); !record.Is(err, ports.ErrStopped) {
		t.Fatalf("stopped replay returned %v", err)
	}
}

func TestInvalidatingChildOnlyAllowsStoppingRecovery(t *testing.T) {
	p, ctx, member, fence := fixtureParentLaunch(t)
	p.execFixture(t, ctx, `UPDATE workflows SET status='stopping',
			state_json=json_set(state_json,'$.status','stopping','$.nodes.child.state','invalidating') WHERE id=?`, fence.ParentID)
	calls := 0
	decide := func(_ context.Context, ch ports.ChildSnapshot) error {
		calls++
		if ch.State != "invalidating" || ch.RunID == nil || *ch.RunID != *fence.RunID {
			t.Fatalf("unexpected decision binding: %+v", ch)
		}
		return nil
	}
	if err := p.WithLocalDecisionFence(ctx, fence, member.ID, ports.OpRecover, decide); !record.Is(err, ports.ErrStaleRequest) {
		t.Fatalf("recovery before STOP: %v", err)
	}
	must(t, p.RequestParentStop(ctx, fence.ParentID, fence.ControlEpoch))
	if err := p.WithLocalDecisionFence(ctx, fence, member.ID, ports.OpRecover, decide); !record.Is(err, ports.ErrStaleRequest) {
		t.Fatalf("recovery at old epoch: %v", err)
	}
	fence.ControlEpoch++
	if err := p.WithLocalDecisionFence(ctx, fence, member.ID, ports.OpAnswer, decide); !record.Is(err, ports.ErrStaleRequest) {
		t.Fatalf("answer during invalidation: %v", err)
	}
	if err := p.WithLocalDecisionFence(ctx, fence, member.ID, ports.OpRecover, decide); err != nil || calls != 1 {
		t.Fatalf("stopping recovery: calls=%d, err=%v", calls, err)
	}
}

func TestCascadedStopRecoveryFence(t *testing.T) {
	p, ctx, member, fence := fixtureParentLaunch(t)
	for _, state := range []string{"running", "reconciling"} {
		p.execFixture(t, ctx, `UPDATE workflows SET status=?, state_json=json_set(state_json,
			'$.status',?,'$.nodes.child.state','invalidating','$.nodes.child.error','CLEANUP_BLOCKED')
			WHERE id=?`, state, state, fence.ParentID)
		calls := 0
		decide := func(_ context.Context, ch ports.ChildSnapshot) error {
			calls++
			return nil
		}
		stale := fence
		stale.Generation++
		if err := p.WithLocalDecisionFence(ctx, stale, member.ID, ports.OpRecover, decide); !record.Is(err, ports.ErrStaleRequest) {
			t.Fatalf("stale generation: %v", err)
		}
		if err := p.WithLocalDecisionFence(ctx, fence, member.ID, ports.OpAnswer, decide); !record.Is(err, ports.ErrStaleRequest) {
			t.Fatalf("answer on invalidating child: %v", err)
		}
		if err := p.WithLocalDecisionFence(ctx, fence, member.ID, ports.OpRecover, decide); err != nil || calls != 1 {
			t.Fatalf("parent %s, cascaded STOP: calls=%d err=%v", state, calls, err)
		}
		p.execFixture(t, ctx, `UPDATE workflows SET state_json=json_set(state_json,
			'$.nodes.child.error','PRODUCT_CHANGED') WHERE id=?`, fence.ParentID)
		if err := p.WithLocalDecisionFence(ctx, fence, member.ID, ports.OpRecover, decide); !record.Is(err, ports.ErrStaleRequest) || calls != 1 {
			t.Fatalf("before cleanup: calls=%d err=%v", calls, err)
		}
	}
}
