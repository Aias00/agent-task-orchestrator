package parent

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type stopLoopAuthority struct {
	ports.ParentAuthority
	current ports.ParentSnapshot
	writes  int
}

func (a *stopLoopAuthority) Parent(context.Context, ports.TaskID) (ports.ParentSnapshot, error) {
	return a.current, nil
}

func (a *stopLoopAuthority) SaveTransition(_ context.Context, change ports.ParentTransition) error {
	if err := a.setDocument(change.After.Document); err != nil {
		return err
	}
	a.writes++
	return nil
}

func (a *stopLoopAuthority) setDocument(doc ports.JSONDocument) error {
	state, err := record.Decode[record.Object](string(doc))
	if err != nil {
		return err
	}
	p := record.Parent{ParentSnapshot: a.current, Nodes: record.Get[map[string]record.Object](state, "nodes")}
	child, err := p.Child("member")
	if err != nil {
		return err
	}
	final, err := p.Child(Final)
	if err != nil {
		return err
	}
	a.current.Children = []ports.ChildSnapshot{child}
	a.current.Final = final
	a.current.Status = record.Get[ports.TaskState](state, "status")
	a.current.Document = doc
	return nil
}

type stopLoopLease struct{}

func (stopLoopLease) AcquireParentLease(context.Context, ports.TaskID, bool) (ports.FileLease, error) {
	return stopLoopLease{}, nil
}

func (stopLoopLease) Release() error { return nil }

type stopLoopBackend struct {
	ports.ChildBackend
	report    ports.ChildReport
	queryErr  error
	stopErr   error
	stopCalls int
}

func (b *stopLoopBackend) QueryChild(context.Context, ports.ChildExecution) (ports.ChildReport, error) {
	return b.report, b.queryErr
}

func (b *stopLoopBackend) StopChild(context.Context, ports.ChildExecution) error {
	b.stopCalls++
	return b.stopErr
}

func newStopLoopFixture(t *testing.T, childState string) (*Engine, *stopLoopAuthority, *stopLoopBackend) {
	t.Helper()
	doc, err := contract.Encode(map[string]any{
		"status": "stopping", "reason": ports.ErrStopped,
		"nodes": map[string]any{
			"member": map[string]any{"task_id": "child", "state": childState, "error": ports.ErrCleanupBlocked, "run_id": "run-child", "generation": 1},
			Final:    map[string]any{"task_id": "final", "state": "pending"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	a := &stopLoopAuthority{current: ports.ParentSnapshot{Task: ports.TaskBinding{ID: "parent"}, Stop: true,
		Definition: ports.ParentDefinition{MaxParallel: 1, Children: []ports.ChildDefinition{{Name: "member"}}}}}
	if err := a.setDocument(doc); err != nil {
		t.Fatal(err)
	}
	child := a.current.Children[0]
	run := &ports.RunRecord{State: ports.RunSettled, Stop: true, Binding: ports.RunBinding{Task: child.Task, RunID: *child.RunID}}
	reason := ports.ErrExecutionUnknown
	report, err := childReport("unknown", run, nil, ports.InputProgress{}, false, false, &reason)
	if err != nil {
		t.Fatal(err)
	}
	fields := reportFields(report)
	if err := fields.Set(stopRecoveryPendingField, true); err != nil {
		t.Fatal(err)
	}
	report.Document, err = contract.Encode(fields)
	if err != nil {
		t.Fatal(err)
	}
	b := &stopLoopBackend{report: report, stopErr: contract.Error(ports.ErrCleanupBlocked, &child.Task.ID)}
	return &Engine{Authority: a, LocalLeases: stopLoopLease{}, Backend: b}, a, b
}

func TestStopWaitsForOperatorRecovery(t *testing.T) {
	for _, recoveredState := range []string{"stopped", "blocked"} {
		t.Run(recoveredState, func(t *testing.T) {
			e, a, b := newStopLoopFixture(t, "unknown")
			id := a.current.Task.ID
			for range 3 {
				if err := e.TickLocal(t.Context(), id); err != nil {
					t.Fatal(err)
				}
			}
			if b.stopCalls != 0 || a.writes != 0 || a.current.Status != "stopping" || a.current.Children[0].State != "unknown" {
				t.Fatalf("while waiting: STOP calls = %d, writes = %d, parent = %s, child = %s",
					b.stopCalls, a.writes, a.current.Status, a.current.Children[0].State)
			}
			var err error
			b.report, err = childReport(recoveredState, b.report.Run, nil, ports.InputProgress{}, false, false, nil)
			if err != nil {
				t.Fatal(err)
			}
			b.stopErr = nil
			if err := e.TickLocal(t.Context(), id); err != nil {
				t.Fatal(err)
			}
			if a.current.Status != "stopped" || a.current.Children[0].State != "stopped" {
				t.Fatalf("first tick after recovery: parent = %s, child = %s", a.current.Status, a.current.Children[0].State)
			}
			writes := a.writes
			if err := e.TickLocal(t.Context(), id); err != nil {
				t.Fatal(err)
			}
			if a.writes != writes {
				t.Fatalf("stopped tick wrote another transition: %d -> %d", writes, a.writes)
			}
		})
	}
}

func TestStopRetriesWithoutSettledRecoveryBlocker(t *testing.T) {
	for _, tc := range []struct {
		name       string
		childState string
		change     func(*stopLoopBackend)
	}{
		{"recorded child process", "unknown", func(b *stopLoopBackend) {
			b.report.Run.Child = &ports.ProcessIdentity{PID: 12345, Birth: "host-check-child"}
		}},
		{"unsettled run", "unknown", func(b *stopLoopBackend) { b.report.Run.State = ports.RunRunning }},
		{"missing run", "unknown", func(b *stopLoopBackend) { b.report.Run = nil }},
		{"cleanup blocked", "unknown", func(b *stopLoopBackend) {
			b.report.Document = record.Document(`{"error":"CLEANUP_BLOCKED"}`)
		}},
		{"stale blocker without dispatch evidence", "unknown", func(b *stopLoopBackend) {
			b.report.Document = record.Document(`{"error":"EXECUTION_UNKNOWN"}`)
		}},
		{"missing blocker", "unknown", func(b *stopLoopBackend) { b.report.Document = nil }},
		{"mismatched run", "unknown", func(b *stopLoopBackend) { b.report.Run.Binding.RunID = "different-run" }},
		{"query failed", "unknown", func(b *stopLoopBackend) { b.queryErr = b.stopErr }},
		{"initial stop for an unknown member", "unknown", func(b *stopLoopBackend) { b.report.Run.Stop = false }},
		{"initial stop", "running", func(*stopLoopBackend) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, a, b := newStopLoopFixture(t, tc.childState)
			tc.change(b)
			if err := e.TickLocal(t.Context(), a.current.Task.ID); err != nil {
				t.Fatal(err)
			}
			if b.stopCalls != 1 || a.current.Status != "stopping" || a.current.Children[0].State != "unknown" {
				t.Fatalf("STOP calls = %d, parent = %s, child = %s", b.stopCalls, a.current.Status, a.current.Children[0].State)
			}
		})
	}
}

type stopRecoveryStore struct {
	ChildStore
	task       ports.TaskRecord
	run        ports.RunRecord
	pending    bool
	probeCalls int
	eventPages int
}

func (s *stopRecoveryStore) ReadStopRecoveryTarget(context.Context, ports.TaskID) (ports.TaskRecord, *ports.RunRecord, bool, error) {
	s.probeCalls++
	return s.task, &s.run, s.pending, nil
}

func (s *stopRecoveryStore) Task(context.Context, ports.TaskID) (ports.TaskRecord, error) {
	return s.task, nil
}

func (s *stopRecoveryStore) StoredInputs(context.Context, ports.TaskID) ([]ports.InputRecord, error) {
	return nil, nil
}

func (s *stopRecoveryStore) Events(_ context.Context, task ports.TaskID, after *ports.EventID, limit int) ([]ports.Event, error) {
	s.eventPages++
	var events []ports.Event
	for id := *after + 1; id <= 401 && len(events) < limit; id++ {
		events = append(events, ports.Event{Ref: ports.EventRef{ID: id, TaskID: task, RunID: &s.run.Binding.RunID}, Kind: "stop_observed"})
	}
	return events, nil
}

type stopRecoveryRuntime struct {
	ChildRuntime
	store          *stopRecoveryStore
	stopCalls      int
	cleanupPending bool
}

// A remote backend exposes QueryChild over RPC and cannot use the local probe.
type stopQueryBackend struct{ ports.ChildBackend }

func (h *stopRecoveryRuntime) Inspect(ctx context.Context, _ ports.TaskBinding) (ports.StatusView, bool, error) {
	s := h.store
	_, _, _, err := runtime.ReadExecutionView(ctx, s, s, s.task, s.run)
	return ports.StatusView{Task: s.task.Summary, Run: &s.run}, !s.pending && !h.cleanupPending, err
}

func (h *stopRecoveryRuntime) Stop(_ context.Context, _ ports.TaskBinding, expected *ports.RunID) error {
	if !equalRun(expected, h.store.run.Binding.RunID) {
		return contract.Error(ports.ErrBindingChanged, &h.store.task.Summary.Task.ID)
	}
	h.stopCalls++
	h.store.task.Stop = true
	h.store.run.Stop = true
	if !h.store.pending {
		h.cleanupPending = false
		reason := ports.ErrStopped
		h.store.task.Summary.State, h.store.task.Summary.Blocker = "stopped", &reason
	}
	return nil
}

func TestLocalStopRecoveryWaitSkipsEventHistory(t *testing.T) {
	for _, tc := range []struct {
		name             string
		resumed          bool
		taskSettledFirst bool
		cleanupPending   bool
	}{
		{name: "operator recovery", taskSettledFirst: true},
		{name: "dispatch resolved before task settlement"},
		{name: "dispatch resolved with cleanup pending", cleanupPending: true},
		{name: "resumed run before checkpoint", resumed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testLocalStopRecoveryWait(t, tc.resumed, tc.taskSettledFirst, tc.cleanupPending)
		})
	}
}

func testLocalStopRecoveryWait(t *testing.T, resumed, taskSettledFirst, cleanupPending bool) {
	t.Helper()
	e, a, b := newStopLoopFixture(t, "unknown")
	if resumed {
		c, err := load(a.current, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.nodes["member"].Set("resume_from", a.current.Children[0].RunID); err != nil {
			t.Fatal(err)
		}
		if err := c.save(t.Context(), a, false); err != nil {
			t.Fatal(err)
		}
		b.report.Run.Binding.RunID = "resumed-child-run"
	}
	child := a.current.Children[0]
	ex := ports.ChildExecution{Parent: a.current.Task.ID, Child: child}
	reason := ports.ErrExecutionUnknown
	s := &stopRecoveryStore{
		task: ports.TaskRecord{
			Summary:  ports.TaskSummary{Task: child.Task, State: "blocked", Blocker: &reason},
			Origin:   ports.SubmissionOrigin{Kind: "child_task"},
			Worktree: &ports.Worktree{Path: filepath.Join(t.TempDir(), string(generationCheckout(ex, child.Generation)))},
		},
		run:     *b.report.Run,
		pending: true,
	}
	s.run.Stop = false
	h := &stopRecoveryRuntime{store: s}
	e.Backend = LocalBackend{Store: s, Runtime: h}
	tick := func() {
		t.Helper()
		if err := e.TickLocal(t.Context(), a.current.Task.ID); err != nil {
			t.Fatal(err)
		}
	}
	tick()
	if h.stopCalls != 1 || !s.run.Stop || s.eventPages < 3 {
		t.Fatalf("first tick: STOP calls = %d, durable STOP = %t, event pages = %d", h.stopCalls, s.run.Stop, s.eventPages)
	}
	s.eventPages, s.probeCalls, a.writes = 0, 0, 0
	for range 3 {
		tick()
	}
	if s.probeCalls != 3 || s.eventPages != 0 || h.stopCalls != 1 || a.writes != 0 || a.current.Status != "stopping" {
		t.Fatalf("waiting: probes = %d, event pages = %d, STOP calls = %d, writes = %d, parent = %s",
			s.probeCalls, s.eventPages, h.stopCalls, a.writes, a.current.Status)
	}
	checkReport := func(pending bool) {
		t.Helper()
		execution, err := Execution(a.current, "member", nil)
		if err != nil {
			t.Fatal(err)
		}
		report, err := e.Backend.QueryChild(t.Context(), execution)
		if err != nil || report.State != "unknown" || record.Get[ports.ErrorCode](reportFields(report), "error") != reason ||
			record.Get[bool](reportFields(report), stopRecoveryPendingField) != pending {
			t.Fatalf("reported STOP recovery pending = %v: %+v, %v", pending, report, err)
		}
	}
	if cleanupPending {
		e.Backend = stopQueryBackend{e.Backend}
		s.eventPages, s.probeCalls = 0, 0
		for range 3 {
			tick()
		}
		if s.probeCalls != 3 || s.eventPages != 0 || h.stopCalls != 1 || a.writes != 0 {
			t.Fatalf("remote wait: probes = %d, event pages = %d, STOP calls = %d, writes = %d",
				s.probeCalls, s.eventPages, h.stopCalls, a.writes)
		}
	}
	// The dispatch can resolve in its own transaction while the task still
	// carries the original blocker. The next tick must finish STOP either way.
	s.pending = false
	h.cleanupPending = cleanupPending
	if cleanupPending {
		checkReport(false)
	}
	if taskSettledFirst {
		stopped := ports.ErrStopped
		s.task.Summary.State, s.task.Summary.Blocker = "stopped", &stopped
	}
	tick()
	member := a.current.Children[0]
	if s.eventPages < 3 || h.stopCalls != 2 || a.current.Status != "stopped" || member.State != "stopped" || !equalRun(member.RunID, s.run.Binding.RunID) {
		t.Fatalf("after recovery: event pages = %d, STOP calls = %d, parent = %s, child = %+v", s.eventPages, h.stopCalls, a.current.Status, member)
	}
}
