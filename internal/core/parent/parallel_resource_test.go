package parent

import (
	"context"
	"errors"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type resourceInventory struct {
	nodes []ports.NodeObservation
	err   error
}

func (f resourceInventory) NodeInventory(context.Context) ([]ports.NodeObservation, error) {
	return f.nodes, f.err
}

type resourceReceipts []ports.WorkerDiagnosticReceipt

func (f resourceReceipts) WorkerDiagnosticReceipts(_ context.Context, node *ports.NodeBinding, repos map[ports.RepoAlias]ports.Repository) ([]ports.WorkerDiagnosticReceipt, error) {
	if node != nil || repos != nil {
		return nil, errors.New("expected local receipt read")
	}
	return f, nil
}

func TestParallelResourceDecision(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	a, b := ports.NodeID("a"), ports.NodeID("b")
	agent := ports.AgentSelection{Kind: ports.ProviderCodex, Transport: ports.WorkerAppServer}
	workflow := func(t *testing.T, cluster bool) ports.ParentSnapshot {
		t.Helper()
		auth, _, _, _, _, _, _ := newTargetedReworkFixture(t)
		p := auth.snapshot
		p.Definition.MaxParallel = 4
		for i := range p.Children {
			p.Children[i].State = "pending"
			p.Definition.Children[i].Spec.Contract.Agent = agent
			if cluster {
				p.Definition.Children[i].Execution = &a
			}
		}
		p.Final.State = "pending"
		if cluster {
			p.Definition.Children[2].Execution = &b
			p.Definition.Integration, p.Definition.FinalExecution = &a, &b
			p.Definition.NodeRepositories = map[ports.NodeID]ports.Repository{a: {Alias: "demo"}, b: {Alias: "demo"}}
		}
		return p
	}
	node := func(id ports.NodeID, capacity, reservations int) ports.NodeObservation {
		return ports.NodeObservation{Binding: ports.NodeBinding{Cluster: "fixture", Node: id, Instance: "instance"},
			Current: true, Ready: true, Capacity: capacity, Reservations: reservations}
	}
	check := func(t *testing.T, got ParallelResourceDecision, occupied, additional int, reason string, node ports.NodeID) {
		t.Helper()
		if got.Occupied != occupied || got.Additional != additional ||
			!slices.Contains(got.Reasons, ParallelResourceReason{Signal: reason, Node: node}) {
			t.Fatalf("want occupied=%d additional=%d reason=%s on %q, got %+v", occupied, additional, reason, node, got)
		}
	}
	unknown := func(t *testing.T, got ParallelResourceDecision, signal string, node ports.NodeID) {
		t.Helper()
		if !slices.Contains(got.Unknown, ParallelResourceReason{Signal: signal, Node: node}) {
			t.Fatalf("missing unknown %s on %q in %+v", signal, node, got)
		}
	}
	t.Run("local runtime ceiling and graph limit", func(t *testing.T) {
		p := workflow(t, false)
		s := (ParallelResourceSource{}).Read(t.Context(), p.Definition)
		if s.LocalParallelism != runtime.GOMAXPROCS(0) {
			t.Fatalf("local ceiling = %d", s.LocalParallelism)
		}
		got := DecideParallelResources(p, 4, "export", ParallelResources{LocalParallelism: 3}, now)
		check(t, got, 0, 3, "runtime_parallelism", "")
		unknown(t, got, "load", "")
		unknown(t, got, "worker_quota", "")
		check(t, DecideParallelResources(p, 2, "export", ParallelResources{LocalParallelism: 3}, now), 0, 2, "graph_limit", "")
		check(t, DecideParallelResources(p, 9, "export", ParallelResources{LocalParallelism: 20}, now), 0, 4, "graph_limit", "")
	})
	t.Run("uncertain launches and cleanup keep their slots across shrink", func(t *testing.T) {
		p := workflow(t, false)
		s := ParallelResources{LocalParallelism: 4}
		for _, state := range []string{"reserved", "preparing", "launching", "running", "unknown", "resuming", "invalidating", "resetting"} {
			p.Children[0].State = state
			got := DecideParallelResources(p, 2, "docs", s, now)
			if got.Additional != 1 || got.Occupied != 1 {
				t.Fatalf("%s lost its reservation: %+v", state, got)
			}
		}
		p.Children[0].State, p.Children[1].State, p.Final.State = "unknown", "invalidating", "resetting"
		s.LocalParallelism = 1
		check(t, DecideParallelResources(p, 4, "docs", s, now), 3, 0, "runtime_parallelism", "")
		if p.Children[0].State != "unknown" || p.Children[1].State != "invalidating" || p.Final.State != "resetting" {
			t.Fatal("shrinking the ceiling changed an existing slot")
		}
		s.LocalParallelism = 4
		check(t, DecideParallelResources(p, 4, "docs", s, now), 3, 1, "graph_limit", "")
		check(t, DecideParallelResources(p, 2, "docs", s, now), 3, 0, "graph_limit", "")
	})
	t.Run("remote capacity uses net slots and recovers by target", func(t *testing.T) {
		p := workflow(t, true)
		p.Children[1].State = "unknown"
		source := ParallelResourceSource{Inventory: resourceInventory{nodes: []ports.NodeObservation{node(b, 6, 1), node(a, 3, 2)}}}
		s := source.Read(t.Context(), p.Definition)
		if s.LocalParallelism != 0 {
			t.Fatal("cluster read sampled the controller runtime")
		}
		s.LocalParallelism = 1 // Even an injected local sample cannot cap a remote launch.
		check(t, DecideParallelResources(p, 4, "export", s, now), 1, 1, "node_capacity", a)
		s.Nodes[1].Reservations = 3
		check(t, DecideParallelResources(p, 4, "export", s, now), 1, 0, "node_capacity", a)
		check(t, DecideParallelResources(p, 4, "docs", s, now), 1, 3, "graph_limit", "")
		s.Nodes[1].Capacity = 2
		check(t, DecideParallelResources(p, 4, "export", s, now), 1, 0, "node_capacity", a)
		s.Nodes[1].Capacity = 5
		check(t, DecideParallelResources(p, 4, "export", s, now), 1, 2, "node_capacity", a)
	})
	t.Run("pressure belongs to its target and expires", func(t *testing.T) {
		p := workflow(t, true)
		p.Children[1].State = "running"
		s := ParallelResources{Nodes: []ports.NodeObservation{node(a, 6, 1), node(b, 6, 0)},
			Pressure: map[ports.NodeID]ParallelHeadroom{a: {Remaining: 1, ObservedAt: now, ExpiresAt: now.Add(time.Minute)}}}
		check(t, DecideParallelResources(p, 4, "export", s, now), 1, 1, "load", a)
		check(t, DecideParallelResources(p, 4, "docs", s, now), 1, 3, "graph_limit", "")
		free := DecideParallelResources(p, 4, "export", s, now.Add(time.Minute))
		check(t, free, 1, 3, "graph_limit", "")
		unknown(t, free, "load", a)
		storage := contract.WorkerFact(ports.WorkerFailedState, ports.WorkerStorageSource, now, "check_storage")
		s.Nodes[0].Capabilities.WorktreeStorage = &storage
		check(t, DecideParallelResources(p, 4, "export", s, now), 1, 0, "worktree_storage", a)
		check(t, DecideParallelResources(p, 4, "docs", s, now), 1, 3, "graph_limit", "")
		expired := DecideParallelResources(p, 4, "export", s, *storage.ExpiresAt)
		check(t, expired, 1, 3, "graph_limit", "")
		unknown(t, expired, "worktree_storage", a)
	})
	t.Run("missing or stale inventory preserves transactional admission", func(t *testing.T) {
		p := workflow(t, true)
		n := node(a, 1, 1)
		n.Current = false
		source := ParallelResourceSource{Inventory: resourceInventory{nodes: []ports.NodeObservation{node(a, 1, 1)}, err: errors.New("inventory unavailable")}}
		for _, s := range []ParallelResources{{}, {Nodes: []ports.NodeObservation{n}}, source.Read(t.Context(), p.Definition)} {
			got := DecideParallelResources(p, 3, "export", s, now)
			check(t, got, 0, 3, "graph_limit", "")
			unknown(t, got, "node_capacity", a)
			unknown(t, got, "worker_quota", a)
		}
		p.Final.Task.ID = ""
		filtered := DecideParallelResources(p, 3, "export", ParallelResources{}, now)
		unknown(t, filtered, "occupancy", "")
		if filtered.Additional != 0 {
			t.Fatalf("filtered snapshot authorized new slots: %+v", filtered)
		}
		p = workflow(t, true)
		n.Current, n.Ready = true, false
		check(t, DecideParallelResources(p, 3, "export", ParallelResources{Nodes: []ports.NodeObservation{n}}, now), 0, 0, "node_unavailable", a)
	})
	// The diagnostic projection of sessionBudgetExceeded has a generic quota
	// fact and the full diagnostic TTL. The provider error code is lost.
	quotaReceipt := func(c ports.ChildSnapshot) ports.WorkerDiagnosticReceipt {
		return ports.WorkerDiagnosticReceipt{Provider: agent.Kind, Protocol: contract.WorkerProtocol(agent.Kind, agent.Transport),
			Kind: "quota", Task: c.Task.ID, Run: *c.RunID, Generation: &c.Generation, EventID: 2,
			Fact: contract.WorkerFact(ports.WorkerFailedState, ports.WorkerFailureSource, now, "check_quota")}
	}
	t.Run("local session budget from another task leaves quota unknown", func(t *testing.T) {
		p := workflow(t, false)
		session := quotaReceipt(p.Children[1])
		session.Generation = nil // Standalone task.
		s := (ParallelResourceSource{Local: resourceReceipts{session}}).Read(t.Context(), p.Definition)
		s.LocalParallelism = 3
		got := DecideParallelResources(p, 4, "export", s, now)
		check(t, got, 0, 3, "runtime_parallelism", "")
		unknown(t, got, "worker_quota", "")
		got = DecideParallelResources(p, 2, "export", s, now)
		check(t, got, 0, 2, "graph_limit", "")
		unknown(t, got, "worker_quota", "")
	})
	t.Run("session budget stays with its member on the same node and repository", func(t *testing.T) {
		p := workflow(t, true)
		n := node(a, 3, 0)
		session := quotaReceipt(p.Children[1])
		session.Node, session.Repository = &n.Binding, "demo"
		n.Capabilities.WorkerReceipts = []ports.WorkerDiagnosticReceipt{session}
		s := (ParallelResourceSource{Inventory: resourceInventory{nodes: []ports.NodeObservation{n}}}).Read(t.Context(), p.Definition)
		got := DecideParallelResources(p, 4, "export", s, now)
		check(t, got, 0, 3, "node_capacity", a)
		unknown(t, got, "worker_quota", a)
	})
	reset := now.Add(time.Minute)
	// QuotaStatus carries the account reset for one specific run and event.
	bindQuota := func(c *ports.ChildSnapshot, receipt ports.WorkerDiagnosticReceipt) {
		c.Task.Generation = &c.Generation
		c.Observation = &ports.StatusView{
			Task: ports.TaskSummary{Task: c.Task}, Execution: ports.ExecutionView{Current: true},
			Run: &ports.RunRecord{Binding: ports.RunBinding{Task: c.Task, RunID: *c.RunID}},
			Quota: &ports.QuotaStatus{Provider: agent.Kind, Run: receipt.Run, Evidence: receipt.EventID,
				Code: ports.ErrProviderQuota, EarliestResume: &reset},
		}
	}
	t.Run("a matching run alone cannot prove account exhaustion", func(t *testing.T) {
		p := workflow(t, false)
		c := &p.Children[0]
		r := quotaReceipt(*c)
		s := ParallelResources{LocalParallelism: 3, LocalReceipts: []ports.WorkerDiagnosticReceipt{r}}
		bindQuota(c, r)
		q := c.Observation.Quota
		q.Code, q.EarliestResume = "sessionBudgetExceeded", nil
		got := DecideParallelResources(p, 4, "export", s, now)
		check(t, got, 0, 3, "runtime_parallelism", "")
		unknown(t, got, "worker_quota", "")

		q.Code = ports.ErrProviderQuota
		// Even a shorter diagnostic TTL cannot supply a missing account reset.
		s.LocalReceipts[0].Fact.ExpiresAt = &reset
		got = DecideParallelResources(p, 4, "export", s, now)
		check(t, got, 0, 3, "runtime_parallelism", "")
		unknown(t, got, "worker_quota", "")
	})
	t.Run("unrelated session budget cannot extend a matching account reset", func(t *testing.T) {
		p := workflow(t, true)
		n := node(a, 3, 0)
		session := quotaReceipt(p.Children[1])
		session.Node, session.Repository = &n.Binding, "demo"
		account := quotaReceipt(p.Children[0])
		account.Node, account.Repository = &n.Binding, "demo"
		account.Fact.ExpiresAt = &reset
		bindQuota(&p.Children[0], account)
		n.Capabilities.WorkerReceipts = []ports.WorkerDiagnosticReceipt{session, account}
		s := ParallelResources{Nodes: []ports.NodeObservation{n}}
		check(t, DecideParallelResources(p, 4, "export", s, reset.Add(-time.Second)), 0, 0, "worker_quota", a)
		if !session.Fact.ExpiresAt.After(reset) {
			t.Fatal("session receipt must still be fresh at account reset")
		}
		got := DecideParallelResources(p, 4, "export", s, reset)
		check(t, got, 0, 3, "node_capacity", a)
		unknown(t, got, "worker_quota", a)
	})
	t.Run("quota applies only to a current matching worker until reset", func(t *testing.T) {
		p := workflow(t, true)
		n := node(a, 3, 0)
		r := quotaReceipt(p.Children[0])
		r.Node, r.Repository = &n.Binding, "demo"
		r.Fact.ExpiresAt = &reset
		bindQuota(&p.Children[0], r)
		n.Capabilities.WorkerReceipts = []ports.WorkerDiagnosticReceipt{r}
		s := ParallelResources{Nodes: []ports.NodeObservation{n, node(b, 4, 0)}}
		check(t, DecideParallelResources(p, 4, "export", s, now), 0, 0, "worker_quota", a)
		check(t, DecideParallelResources(p, 4, "docs", s, now), 0, 4, "node_capacity", b)
		for _, at := range []time.Time{reset, now.Add(-time.Second)} {
			got := DecideParallelResources(p, 4, "export", s, at)
			check(t, got, 0, 3, "node_capacity", a)
			unknown(t, got, "worker_quota", a)
		}
		for _, change := range []func(*ports.WorkerDiagnosticReceipt){
			func(r *ports.WorkerDiagnosticReceipt) { r.Repository = "other" },
			func(r *ports.WorkerDiagnosticReceipt) { r.Node = &s.Nodes[1].Binding },
			func(r *ports.WorkerDiagnosticReceipt) {
				r.Protocol = contract.WorkerProtocol(agent.Kind, ports.WorkerBatch)
			},
			func(r *ports.WorkerDiagnosticReceipt) { r.EventID = 0 },
			func(r *ports.WorkerDiagnosticReceipt) { r.EventID++ },
			func(r *ports.WorkerDiagnosticReceipt) { r.Task = p.Children[1].Task.ID },
			func(r *ports.WorkerDiagnosticReceipt) { r.Run = *p.Children[1].RunID },
			func(r *ports.WorkerDiagnosticReceipt) { r.Generation = nil },
			func(r *ports.WorkerDiagnosticReceipt) { r.Fact.Source = ports.WorkerConfigSource },
		} {
			other := r
			change(&other)
			s.Nodes[0].Capabilities.WorkerReceipts = []ports.WorkerDiagnosticReceipt{other}
			got := DecideParallelResources(p, 4, "export", s, now)
			check(t, got, 0, 3, "node_capacity", a)
			unknown(t, got, "worker_quota", a)
		}
		local := workflow(t, false)
		r.Node, r.Repository = nil, ""
		bindQuota(&local.Children[0], r)
		signals := (ParallelResourceSource{Local: resourceReceipts{r}}).Read(t.Context(), local.Definition)
		check(t, DecideParallelResources(local, 4, "export", signals, now), 0, 0, "worker_quota", "")
		recovered := DecideParallelResources(local, 4, "export", signals, reset)
		if recovered.Additional <= 0 {
			t.Fatalf("reset still blocks dispatch: %+v", recovered)
		}
		unknown(t, recovered, "worker_quota", "")
	})
	t.Run("final stage needs both reservations", func(t *testing.T) {
		p := workflow(t, true)
		s := ParallelResources{Nodes: []ports.NodeObservation{node(a, 1, 1), node(b, 2, 0)}}
		check(t, DecideParallelResources(p, 4, Final, s, now), 0, 0, "node_capacity", a)
		p.Definition.Integration = &b
		check(t, DecideParallelResources(p, 4, Final, s, now), 0, 2, "node_capacity", b)
	})
}
