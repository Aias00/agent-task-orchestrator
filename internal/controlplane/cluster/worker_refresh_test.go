package cluster

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type dispatchProbe struct {
	nodeWorkerVersions
	report         atomic.Pointer[ports.DoctorReport]
	calls          atomic.Int32
	start, release chan struct{}
	onProbe        func()
	failure        error
}

func (p *dispatchProbe) Cached() ports.DoctorReport { return *p.report.Load() }
func (p *dispatchProbe) Refresh(ctx context.Context) (ports.DoctorReport, error) {
	if p.onProbe != nil {
		p.onProbe()
	}
	if p.calls.Add(1) == 1 {
		close(p.start)
	}
	select {
	case <-ctx.Done():
		return ports.DoctorReport{}, ctx.Err()
	case <-p.release:
	}
	if p.failure != nil {
		return ports.DoctorReport{}, p.failure
	}
	fresh := contract.WorkerFact(ports.WorkerPassed, ports.WorkerStorageSource, time.Now(), "none")
	report := ports.DoctorReport{WorktreeStorage: &fresh}
	p.report.Store(&report)
	return report, nil
}

func TestExpiredDispatchProbeShared(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	probe := &dispatchProbe{start: make(chan struct{}), release: make(chan struct{})}
	n := Node{WorkerVersions: probe}
	old := contract.WorkerFact(ports.WorkerPassed, ports.WorkerPreflightSource, time.Now().Add(-2*ports.WorkerDiagnosticTTL), "none")
	probe.report.Store(&ports.DoctorReport{WorkerDiagnostics: []ports.WorkerDiagnostic{{Preflight: old}}})
	canceled, abort := context.WithCancel(ctx)
	abort()
	if err := n.refreshBeforeDispatch(canceled); err != context.Canceled || probe.calls.Load() != 0 {
		t.Fatalf("canceled dispatch: %v calls %d", err, probe.calls.Load())
	}
	results := make(chan error, 10)
	for range 10 {
		go func() { results <- n.refreshBeforeDispatch(ctx) }()
	}
	select {
	case <-probe.start:
	case <-ctx.Done():
		t.Fatal("probe not started")
	}
	stopped, stop := context.WithCancel(ctx)
	stop()
	if err := n.refreshBeforeDispatch(stopped); err != context.Canceled {
		t.Fatalf("canceled waiter: %v", err)
	}
	close(probe.release)
	for range 10 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if err := n.refreshBeforeDispatch(ctx); err != nil || probe.calls.Load() != 1 {
		t.Fatalf("fresh reprobe: %v calls %d", err, probe.calls.Load())
	}
	staleStorage := contract.WorkerFact(ports.WorkerPassed, ports.WorkerStorageSource, time.Now().Add(-2*ports.WorkerDiagnosticTTL), "none")
	probe.report.Store(&ports.DoctorReport{WorktreeStorage: &staleStorage})
	if err := n.refreshBeforeDispatch(ctx); err != nil || probe.calls.Load() != 2 {
		t.Fatalf("storage reprobe %v calls %d", err, probe.calls.Load())
	}
}

func expiredDispatchProbe(onProbe func()) *dispatchProbe {
	p := &dispatchProbe{start: make(chan struct{}), release: make(chan struct{}), onProbe: onProbe}
	close(p.release)
	stale := contract.WorkerFact(ports.WorkerPassed, ports.WorkerDiscoverySource, time.Now().Add(-2*ports.WorkerDiagnosticTTL), "none")
	p.report.Store(&ports.DoctorReport{WorkerDiagnostics: []ports.WorkerDiagnostic{{Installation: stale}}})
	return p
}

func TestDispatchProbeRechecksChildFence(t *testing.T) {
	b := ports.NodeBinding{Cluster: "fixture", Node: "worker", Instance: "pinned"}
	id := ports.TaskID("task-00000000000000000000000000000001")
	child := ports.TaskID("task-00000000000000000000000000000002")
	repo := ports.Repository{Alias: "demo", Root: "/fixture", Key: "/fixture/.git"}
	spec := ports.FrozenSpec{Repo: repo, Document: ports.JSONDocument(`{"base_ref":""}`)}
	m, err := parent.ReadManifest(ports.JSONDocument(`{"base_commit":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`))
	if err != nil {
		t.Fatal(err)
	}
	def := ports.ParentDefinition{Spec: spec, MaxParallel: 1, Children: []ports.ChildDefinition{{Name: "branch", Spec: spec, Execution: &b.Node}},
		Document: ports.JSONDocument(`{}`), NodeRepositories: map[ports.NodeID]ports.Repository{b.Node: repo}}
	a := &clusterParentFence{p: ports.ParentSnapshot{Task: ports.TaskBinding{ID: id}, Epoch: 1, Definition: def,
		Children: []ports.ChildSnapshot{{Task: ports.TaskBinding{ID: child, ChildName: "branch", Kind: ports.ChildTask}, State: "launching", Manifest: &m, Document: ports.JSONDocument(`{}`)}},
		Document: ports.JSONDocument(`{"nodes":{"branch":{},"__final__":{}}}`),
		Final:    ports.ChildSnapshot{Task: ports.TaskBinding{ChildName: parent.Final, Kind: ports.FinalTask}}}}
	f := ports.ParentFence{ParentID: id, ChildName: "branch", Owner: "scheduler", Fence: 1, ControlEpoch: a.p.Epoch, ManifestSHA: &m.Digest}
	probe := expiredDispatchProbe(func() {
		if a.active {
			t.Fatal("probe held parent transaction")
		}
		a.p.Epoch++
	})
	j := &replayInputJournal{}
	n := &Node{Binding: b, WorkerVersions: probe, Journal: j, Repositories: map[ports.RepoAlias]ports.Repository{repo.Alias: repo},
		Parent: &ParentNode{Authority: a}, ValidatePlacement: func(context.Context, ports.FrozenSpec, bool) error {
			return contract.Error(ports.ErrUnsupportedCapability, nil)
		}}
	if _, err := n.SubmitChild(t.Context(), b, f); errorCode(err) != ports.ErrStaleRequest || a.writes != 2 || probe.calls.Load() != 1 || j.entry != nil {
		t.Fatalf("child dispatched on stale fence: %v, fences %d probes %d", err, a.writes, probe.calls.Load())
	}
	f.ControlEpoch = a.p.Epoch
	if _, err := n.SubmitChild(t.Context(), b, f); errorCode(err) != ports.ErrUnsupportedCapability || probe.calls.Load() != 1 || j.entry != nil {
		t.Fatalf("fresh dispatch bypassed placement or repeated probe: %v, probes %d", err, probe.calls.Load())
	}
}

func TestFailedDispatchProbePreservesExpiry(t *testing.T) {
	probe := expiredDispatchProbe(nil)
	probe.failure = contract.Error(ports.ErrProviderProbeFailed, nil)
	stale := contract.WorkerFact(ports.WorkerPassed, ports.WorkerSandboxSource, time.Now().Add(-2*ports.WorkerDiagnosticTTL), "none")
	probe.report.Store(&ports.DoctorReport{WorkerDiagnostics: []ports.WorkerDiagnostic{{
		Sandbox: []ports.WorkerSandboxDiagnostic{{Mode: ports.SandboxReadOnly, Fact: stale}},
	}}})
	node := Node{WorkerVersions: probe}
	if err := node.refreshBeforeDispatch(t.Context()); err != nil || probe.calls.Load() != 1 || !node.workerEvidenceExpired() {
		t.Fatalf("failed refresh: %v calls %d", err, probe.calls.Load())
	}
	probe.failure = nil
	if err := node.refreshBeforeDispatch(t.Context()); err != nil || probe.calls.Load() != 2 || node.workerEvidenceExpired() {
		t.Fatalf("retry: %v calls %d", err, probe.calls.Load())
	}
}
