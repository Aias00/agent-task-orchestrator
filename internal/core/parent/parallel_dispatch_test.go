package parent

import (
	"bytes"
	"context"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// Exercise the engine's real transition, reload and observation paths with a
// synthetic authority. Only the persisted document survives an engine restart.
type dispatchFixture struct {
	*memParentAuthority
	memParentLeaseAuthority
	LocalLaunchAuthority
	ports.ParentIntegration
	*repairBackend
	nodes       []ports.NodeObservation
	attempts    []string
	started     []string
	integrated  []string
	stopped     []string
	finished    map[string]bool
	uncertain   map[string]bool
	reject      func(string) error
	draining    bool
	needsReload bool
}

func newDispatchFixture(t *testing.T, defs ...ports.ChildDefinition) *dispatchFixture {
	t.Helper()
	c := parallelReadyFixture(t, defs...)
	p := c.snapshot
	p.Task = ports.TaskBinding{ID: ports.TaskID("task-" + strings.Repeat("1", 32)), Kind: ports.ParentTask}
	p.Definition.AutoParallel, p.Definition.MaxParallel = true, ports.ParentParallelLimit
	base := ports.GitOID(strings.Repeat("a", 40))
	doc, err := contract.Encode(map[string]any{"base_ref": base})
	if err != nil {
		t.Fatal(err)
	}
	p.Definition.Spec = ports.FrozenSpec{Base: base, Document: doc}
	for i := range p.Definition.Children {
		p.Definition.Children[i].Spec = p.Definition.Spec
	}
	for _, name := range c.order {
		if err := c.nodes[name].Set("task_id", record.StableTaskID(p.Task.ID, name)); err != nil {
			t.Fatal(err)
		}
		if err := c.nodes[name].Set("generation", ports.Generation(1)); err != nil {
			t.Fatal(err)
		}
	}
	p.Document, err = contract.Encode(map[string]any{"status": "queued", "nodes": c.nodes})
	if err != nil {
		t.Fatal(err)
	}
	f := &dispatchFixture{memParentAuthority: &memParentAuthority{},
		repairBackend: &repairBackend{t: t, products: map[string]ports.DependencyProduct{}},
		finished:      map[string]bool{}, uncertain: map[string]bool{}}
	f.install(p)
	return f
}

func (f *dispatchFixture) install(p ports.ParentSnapshot) {
	f.t.Helper()
	state, err := record.Decode[record.Object](string(p.Document))
	if err != nil {
		f.t.Fatal(err)
	}
	row := record.Parent{ParentSnapshot: p, Nodes: record.Get[map[string]record.Object](state, "nodes")}
	member := func(name string) ports.ChildSnapshot {
		ch, err := row.Child(name)
		if err != nil {
			f.t.Fatal(err)
		}
		if ch.Manifest != nil {
			m, err := ReadManifest(ch.Manifest.Document)
			if err != nil {
				f.t.Fatal(err)
			}
			ch.Manifest = &m
		}
		return ch
	}
	p.Children = nil
	for _, def := range p.Definition.Children {
		p.Children = append(p.Children, member(def.Name))
	}
	p.Final = member(Final)
	p.Status = record.Get[ports.TaskState](state, "status")
	f.snapshot = p
}

func (f *dispatchFixture) Parent(context.Context, ports.TaskID) (ports.ParentSnapshot, error) {
	f.needsReload = false
	return f.snapshot, nil
}

func (f *dispatchFixture) SaveTransition(_ context.Context, change ports.ParentTransition) error {
	if f.needsReload || !bytes.Equal(change.Before.Document, f.snapshot.Document) || change.Before.Epoch != f.snapshot.Epoch {
		f.t.Fatal("transition used a stale checkpoint")
	}
	state, err := record.Decode[record.Object](string(change.After.Document))
	if err != nil {
		return err
	}
	nodes := record.Get[map[string]record.Object](state, "nodes")
	for name, node := range nodes {
		if record.Get[string](node, "state") != "reserved" {
			continue
		}
		f.attempts = append(f.attempts, name)
		if f.reject != nil {
			if err := f.reject(name); err != nil {
				f.needsReload = true
				return err
			}
		}
	}
	f.install(change.After)
	return nil
}

func (f *dispatchFixture) Integrate(_ context.Context, ex ports.ChildExecution) (ports.IntegrationManifest, error) {
	if f.draining {
		return ports.IntegrationManifest{}, contract.Error(ports.ErrRuntimeDraining, nil)
	}
	f.integrated = append(f.integrated, ex.Child.Task.ChildName)
	fields, err := record.Decode[record.Object](string(ex.Manifest.Document))
	if err != nil {
		return ports.IntegrationManifest{}, err
	}
	_ = fields.Set("base_commit", f.snapshot.Definition.Spec.Base)
	_ = fields.Set("input_tree", strings.Repeat("b", 40))
	return manifestFrom(fields)
}

func (f *dispatchFixture) LaunchChild(_ context.Context, ex ports.ChildExecution, kind ports.RunKind) (ports.RunID, error) {
	name := ex.Child.Task.ChildName
	want, state := ports.RunInitial, "launching"
	if ex.Child.RunID != nil {
		want, state = ports.RunResume, "resuming"
		if *ex.Child.RunID != f.products[name].RunID {
			f.t.Fatalf("resume changed the prior run for %s", name)
		}
	}
	if kind != want || ex.Child.State != state || ex.Authority.Stop || f.needsReload {
		f.t.Fatalf("launch without durable admission for %s", name)
	}
	f.started = append(f.started, name)
	run := ports.RunID(fmt.Sprintf("run-%032x", len(f.started)))
	f.products[name] = ports.DependencyProduct{ChildName: name, TaskID: ex.Child.Task.ID, RunID: run,
		Generation: ex.Child.Generation, ProductID: ports.ProductID(fmt.Sprintf("product-%064x", len(f.started))),
		Commit: ex.Manifest.Base, Tree: *ex.Manifest.InputTree}
	if f.uncertain[name] {
		return "", contract.Error(ports.ErrExecutionUnknown, &ex.Child.Task.ID)
	}
	return run, nil
}

func (f *dispatchFixture) QueryChild(ctx context.Context, ex ports.ChildExecution) (ports.ChildReport, error) {
	name := ex.Child.Task.ChildName
	if f.uncertain[name] {
		return ports.ChildReport{State: "absent"}, nil
	}
	if f.finished[name] {
		return f.repairBackend.QueryChild(ctx, ex)
	}
	binding := ports.RunBinding{Task: ex.Child.Task, RunID: f.products[name].RunID, Attempt: 1}
	return ports.ChildReport{State: "running", Run: &ports.RunRecord{Binding: binding, State: ports.RunRunning}}, nil
}

func (f *dispatchFixture) StopChild(_ context.Context, ex ports.ChildExecution) error {
	f.stopped = append(f.stopped, ex.Child.Task.ChildName)
	return nil
}

func (f *dispatchFixture) NodeInventory(context.Context) ([]ports.NodeObservation, error) {
	nodes := slices.Clone(f.nodes)
	for _, child := range f.snapshot.Children {
		if occupies(child.State) {
			for i := range nodes {
				if nodes[i].Binding.Node == f.snapshot.Definition.Placement(child.Task.ChildName, false) {
					nodes[i].Reservations++
				}
			}
		}
	}
	return nodes, nil
}

func (f *dispatchFixture) cluster(capacity int, placements ...ports.NodeID) {
	def := &f.snapshot.Definition
	def.Integration, def.FinalExecution = &placements[0], &placements[0]
	def.NodeRepositories = map[ports.NodeID]ports.Repository{}
	for i, id := range placements {
		def.Children[i].Execution = &placements[i]
		if _, found := def.NodeRepositories[id]; !found {
			def.NodeRepositories[id] = ports.Repository{Alias: "demo"}
			f.nodes = append(f.nodes, ports.NodeObservation{Binding: ports.NodeBinding{Node: id},
				Current: true, Ready: true, Capacity: capacity})
		}
	}
}

func (f *dispatchFixture) tick(ctx context.Context) error {
	// Construct a new driver for each tick to expose replay of durable launches.
	if f.nodes != nil {
		e := Engine{Authority: f, Backend: f, Integration: f, Resources: ParallelResourceSource{Inventory: f}}
		return e.TickLeased(ctx, ports.TaskLease{TaskID: f.snapshot.Task.ID, Owner: "fixture", Epoch: 1})
	}
	e := NewLocalEngine(f, LocalBackend{}, nil, nil)
	e.Backend, e.Integration = f, f
	return e.TickLocal(ctx, f.snapshot.Task.ID)
}

func (f *dispatchFixture) check(t *testing.T, want ...string) {
	t.Helper()
	if err := f.tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.started, want) {
		t.Fatalf("launches = %v, want %v, reservations = %v", f.started, want, f.attempts)
	}
}

// A ready local repair re-reads a after the tick already verified both a and b.
type conflictRecheck struct {
	*dispatchFixture
	queries int
	stale   bool
}

func (f *conflictRecheck) ApplyLocalConflict(context.Context, ports.ParentSnapshot, func() (ports.ParentSnapshot, error)) error {
	f.t.Fatal("repair applied after an unsuccessful recheck")
	return nil
}

func (f *conflictRecheck) QueryChild(ctx context.Context, ex ports.ChildExecution) (ports.ChildReport, error) {
	report, err := f.dispatchFixture.QueryChild(ctx, ex)
	if ex.Child.Task.ChildName != "a" {
		return report, err
	}
	f.queries++
	if f.queries == 2 {
		if !f.stale {
			return ports.ChildReport{}, contract.Error(ports.ErrBusy, &ex.Child.Task.ID)
		}
		old := ex.Child.Generation - 1
		report.Run.Binding.Task.Generation = &old
	}
	return report, err
}

func (f *dispatchFixture) readyConflict(t *testing.T, retry bool) {
	t.Helper()
	c, err := load(f.snapshot, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Preserve the engine's frozen plan and add the witnesses for a local
	// repair that stopped just before the final dependency check.
	x := c.child("x")
	if x.State != "preparing" || x.Manifest == nil {
		t.Fatal("missing conflict preparation checkpoint")
	}
	fields, err := record.Decode[record.Object](string(x.Manifest.Document))
	if err != nil {
		t.Fatal(err)
	}
	_ = fields.Set("conflict", map[string]any{"previous_head": f.products["a"].Commit, "commit": f.products["c"].Commit})
	m, err := manifestFrom(fields)
	if err != nil {
		t.Fatal(err)
	}
	x.State, x.Manifest = "integration_conflict", &m
	c.set("x", x.State, ports.ErrDecisionConflict)
	_ = c.nodes["x"].Set("manifest", m.Document)
	auth := task.ConflictRepairAuthorization(c.snapshot.Definition.Spec.Contract, c.definitions["x"].Spec.Contract)
	c.setRepair("x", record.ConflictRepair{Key: record.ConflictKey(c.snapshot.Task.ID, x), State: "ready",
		Manifest: m.Digest, Authorization: auth, Epoch: c.snapshot.Epoch, Owner: c.snapshot.Task.Owner, Spec: c.snapshot.Definition.Digest})
	if retry {
		if c.child("d").RunID == nil || !matchesDependencyPin(c.child("d").Manifest, c.child("b")) {
			t.Fatal("missing prior launch or dependency pin for retry")
		}
		_ = c.nodes["d"].Set("resume_from", c.child("d").RunID)
		delete(c.nodes["d"], "launch_attempts")
		c.set("d", "retry_pending", "")
	}
	if err := c.save(t.Context(), f, false); err != nil {
		t.Fatal(err)
	}
}

func TestAutoParallelDispatch(t *testing.T) {
	child := func(name string, deps ...string) ports.ChildDefinition {
		return ports.ChildDefinition{Name: name, DependsOn: deps}
	}
	for _, tc := range []struct {
		name  string
		retry bool
		want  ports.ErrorCode
	}{
		{"conflict busy holds pending grandchild", false, ports.ErrBusy},
		{"conflict stale generation holds retry grandchild", true, ports.ErrBindingChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := runtime.GOMAXPROCS(2)
			defer runtime.GOMAXPROCS(original)
			f := newDispatchFixture(t, child("a"), child("b", "a"), child("d", "b"),
				child("r"), child("c", "r"), child("x", "a", "c"), child("peer", "c"))
			t.Setenv("ATO_CONFLICT_REPAIR_PARENTS", string(f.snapshot.Task.ID))
			spec := &f.snapshot.Definition.Spec
			spec.Contract.Authorization = "fixture"
			spec.Contract.Sandbox.Mode = ports.SandboxWorkspaceWrite
			f.snapshot.Definition.Children[5].Spec = *spec
			f.check(t, "a", "r")
			f.finished["a"], f.finished["r"] = true, true
			f.check(t, "a", "r", "c", "b")
			if tc.retry {
				f.finished["b"] = true
				f.check(t, "a", "r", "c", "b", "d")
			}
			f.finished["c"], f.draining = true, true
			f.check(t, f.started...)
			f.draining, f.finished["b"] = false, true
			f.readyConflict(t, tc.retry)
			before := f.snapshot.Children[2]
			attempts, starts, integrations := len(f.attempts), len(f.started), len(f.integrated)
			fault := &conflictRecheck{dispatchFixture: f, stale: tc.retry}
			e := NewLocalEngine(fault, LocalBackend{}, nil, nil)
			e.Backend, e.Integration = fault, f
			if err := e.TickLocal(t.Context(), f.snapshot.Task.ID); err != nil {
				t.Fatal(err)
			}
			c, err := load(f.snapshot, nil)
			if err != nil {
				t.Fatal(err)
			}
			if fault.queries != 2 || c.child("a").State != "blocked" || c.child("a").Artifact == nil ||
				record.Get[ports.ErrorCode](c.nodes["a"], "error") != tc.want || c.child("b").State != "passed" {
				t.Fatalf("missing late failure: queries %d, a=%s b=%s", fault.queries, c.child("a").State, c.child("b").State)
			}
			d := c.child("d")
			if d.State != before.State || !slices.Equal(record.Get[[]string](c.nodes["d"], "blocked_by"), []string{"b"}) ||
				!slices.Equal(f.attempts[attempts:], []string{"peer"}) || !slices.Equal(f.integrated[integrations:], []string{"peer"}) ||
				!slices.Equal(f.started[starts:], []string{"peer"}) {
				t.Fatalf("after conflict d=%s reservations=%v integrations=%v launches=%v", d.State, f.attempts, f.integrated, f.started)
			}
			if !ports.Equal(d.RunID, before.RunID) || record.Get[int](c.nodes["d"], "launch_attempts") != 0 ||
				!ports.Equal(record.Get[*ports.RunID](c.nodes["d"], "resume_from"), before.RunID) ||
				tc.retry && (d.Manifest == nil || d.Manifest.Digest != before.Manifest.Digest || !matchesDependencyPin(d.Manifest, c.child("b"))) {
				t.Fatal("waiting changed the launch budget or retry binding")
			}
			verified := map[string]bool{"a": true, "b": true, "r": true, "c": true}
			decision, err := DecideParallelDispatch(f.snapshot, verified, ParallelResources{LocalParallelism: 2}, time.Now())
			if err != nil || len(decision.Ready) != 0 || !verified["a"] || !verified["b"] {
				t.Fatalf("preview after recheck = %+v, observations = %v, err = %v", decision, verified, err)
			}

			// Resume the same pin on a fresh local driver without a repair worker.
			restarted := NewLocalEngine(f, LocalBackend{}, nil, nil)
			resume := Control{Kind: ports.CommandResume, Fence: ports.ParentFence{ChildName: "a"}}
			if err := restarted.ControlLocal(t.Context(), f.snapshot.Task.ID, resume); err != nil {
				t.Fatal(err)
			}
			want := append(slices.Clone(f.started), "d")
			f.check(t, want...)
			f.check(t, want...)
			if f.snapshot.Children[0].State != "passed" || !slices.Equal(f.attempts[attempts:], []string{"peer", "d"}) {
				t.Fatalf("recovery state=%s reservations=%v", f.snapshot.Children[0].State, f.attempts)
			}
		})
	}

	t.Run("local priority refill and single final in frozen merge order", func(t *testing.T) {
		original := runtime.GOMAXPROCS(2)
		defer runtime.GOMAXPROCS(original)
		f := newDispatchFixture(t, child("slow"), child("short"), child("root"), child("leaf", "root"), child("join", "leaf", "short", "slow"))
		before := slices.Clone(f.snapshot.Document)
		decision, err := DecideParallelDispatch(f.snapshot, nil, ParallelResources{LocalParallelism: 2}, time.Now())
		if err != nil || decision.Next != "root" || decision.Occupied != 0 || decision.GraphLimit != 3 ||
			!bytes.Equal(before, f.snapshot.Document) || len(f.attempts) != 0 {
			t.Fatalf("preview = %+v, err = %v", decision, err)
		}
		f.check(t, "root", "slow")
		f.finished["root"] = true
		f.check(t, "root", "slow", "short")
		f.finished["short"] = true
		f.check(t, "root", "slow", "short", "leaf")
		f.finished["slow"], f.finished["leaf"] = true, true
		f.check(t, "root", "slow", "short", "leaf", "join")
		f.finished["join"] = true
		f.check(t, "root", "slow", "short", "leaf", "join", Final)
		f.finished[Final] = true
		for range 2 {
			f.check(t, "root", "slow", "short", "leaf", "join", Final)
		}
		if f.snapshot.Status != "completed" || !slices.Equal(f.integrated, f.started) {
			t.Fatalf("status %s, integrations %v", f.snapshot.Status, f.integrated)
		}
		for _, row := range []struct {
			child ports.ChildSnapshot
			want  []string
		}{
			{f.snapshot.Children[4], []string{"leaf", "short", "slow"}},
			{f.snapshot.Final, []string{"slow", "short", "root", "leaf", "join"}},
		} {
			if !slices.EqualFunc(row.child.Manifest.Dependencies, row.want, func(dep ports.DependencyProduct, name string) bool {
				return dep.ChildName == name
			}) {
				t.Fatalf("%s dependencies = %+v", row.child.Task.ChildName, row.child.Manifest.Dependencies)
			}
		}
	})

	t.Run("leased growth above recommendation and shrink with work in flight", func(t *testing.T) {
		f := newDispatchFixture(t, child("solo"), child("root"), child("left", "root"), child("right", "root"))
		f.cluster(1, "a", "a", "a", "a")
		plan, err := contract.AnalyzeParallelPlan(f.snapshot.Definition.Children)
		if err != nil || plan.Recommended != 2 || plan.Width != 3 {
			t.Fatalf("unexpected fixture plan %+v, %v", plan, err)
		}
		f.check(t, "root")
		f.nodes[0].Capacity = 2
		f.check(t, "root", "solo")
		f.finished["root"] = true
		f.check(t, "root", "solo", "left")
		f.nodes[0].Capacity = 1
		f.check(t, "root", "solo", "left")
		if active, _ := CheckpointSlots(f.snapshot); active != 2 || len(f.stopped) != 0 {
			t.Fatalf("capacity drop disturbed %d live slots, stop = %v", active, f.stopped)
		}
		f.nodes[0].Capacity = 3
		f.check(t, "root", "solo", "left", "right")
		if active, _ := CheckpointSlots(f.snapshot); active != 3 {
			t.Fatalf("width underused, occupied = %d", active)
		}
	})

	t.Run("preparation survives restart with no new capacity", func(t *testing.T) {
		f := newDispatchFixture(t, child("held"), child("new"))
		f.cluster(1, "a", "a")
		f.draining = true
		f.check(t)
		if f.snapshot.Children[0].State != "preparing" {
			t.Fatal("missing preparation checkpoint")
		}
		f.draining, f.nodes[0].Capacity = false, 0
		f.check(t, "held")
		f.check(t, "held")
		if !slices.Equal(f.attempts, []string{"held"}) {
			t.Fatalf("recovery repeated admission: %v", f.attempts)
		}
	})

	t.Run("auto ceiling with excess cluster capacity", func(t *testing.T) {
		var defs []ports.ChildDefinition
		var nodes []ports.NodeID
		var names []string
		for i := range 17 {
			name := fmt.Sprintf("member-%02d", i)
			defs = append(defs, child(name))
			nodes = append(nodes, "a")
			names = append(names, name)
		}
		f := newDispatchFixture(t, defs...)
		f.cluster(20, nodes...)
		f.check(t, names[:16]...)
		f.finished[names[3]] = true
		f.check(t, names...)
	})

	t.Run("saturated first placement and transactional rejection", func(t *testing.T) {
		f := newDispatchFixture(t, child("full"), child("raced"), child("open"), child("later"))
		f.cluster(1, "a", "b", "c", "c")
		f.nodes[0].Reservations = 1
		f.reject = func(name string) error {
			if name == "raced" {
				return contract.Error(ports.ErrNodeCapacity, nil)
			}
			return nil
		}
		f.check(t, "open")
		if !slices.Equal(f.attempts, []string{"raced", "open"}) || f.needsReload ||
			f.snapshot.Children[1].Manifest != nil || f.snapshot.Children[1].State != "pending" {
			t.Fatalf("rejected reservation survived reload or blocked a peer: %v", f.attempts)
		}
		f.reject, f.nodes[0].Reservations = nil, 0
		f.check(t, "open", "full", "raced")
	})

	t.Run("unknown holds a slot across restart and STOP drains it", func(t *testing.T) {
		f := newDispatchFixture(t, child("first"), child("second"))
		f.cluster(1, "a", "a")
		f.uncertain["first"] = true
		f.check(t, "first")
		f.check(t, "first")
		if f.snapshot.Children[0].State != "unknown" || len(f.attempts) != 1 {
			t.Fatalf("uncertain launch lost its reservation: %v", f.snapshot.Children)
		}
		f.snapshot.Stop = true
		f.snapshot.Epoch++
		f.check(t, "first")
		if !slices.Equal(f.stopped, []string{"first"}) {
			t.Fatalf("STOP calls = %v", f.stopped)
		}
	})

	t.Run("STOP wins during capacity reload", func(t *testing.T) {
		f := newDispatchFixture(t, child("first"), child("other"))
		f.cluster(1, "a", "b")
		f.reject = func(string) error {
			f.snapshot.Stop = true
			f.snapshot.Epoch++
			return contract.Error(ports.ErrNodeUnavailable, nil)
		}
		if err := f.tick(t.Context()); code(err) != ports.ErrStaleRequest {
			t.Fatalf("stop race = %v", err)
		}
		f.check(t)
		if !slices.Equal(f.attempts, []string{"first"}) || f.snapshot.Status != "stopped" {
			t.Fatalf("after STOP attempts = %v, state = %s", f.attempts, f.snapshot.Status)
		}
	})

	t.Run("numeric admission keeps frozen order", func(t *testing.T) {
		f := newDispatchFixture(t, child("slow"), child("root"), child("end", "root"))
		f.snapshot.Definition.AutoParallel, f.snapshot.Definition.MaxParallel = false, 1
		f.check(t, "slow")
		f.finished["slow"] = true
		f.check(t, "slow", "root")

		wide := newDispatchFixture(t, child("slow"), child("free"), child("root"), child("end", "root"))
		wide.snapshot.Definition.AutoParallel = false
		wide.cluster(0, "a", "b", "c", "c")
		wide.check(t, "slow", "free", "root")
	})
}
