package cluster

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type activityRPC struct {
	ports.NodeRPC
	read func(ports.NodeBinding, ports.ParentFence, ports.NodeEvidenceRequest) (ports.NodeEvidence, error)
}

func (r activityRPC) ChildEvidence(_ context.Context, b ports.NodeBinding, f ports.ParentFence, req ports.NodeEvidenceRequest) (ports.NodeEvidence, error) {
	return r.read(b, f, req)
}

func TestParentActivitySummary(t *testing.T) {
	pid := ports.TaskID("task-00000000000000000000000000000001")
	node := ports.NodeBinding{Cluster: "fixture", Node: "node", Instance: "pinned"}
	repo := ports.Repository{Alias: "fixture", Root: "/fixture/repo", Key: "/fixture/repo/.git"}
	run := ports.RunID("run-00000000000000000000000000000001")
	a := ports.ChildSnapshot{State: "running", Generation: 2, RunID: &run, Task: ports.TaskBinding{
		ID: "task-00000000000000000000000000000002", Kind: ports.ChildTask, ParentID: &pid, ChildName: "first", Repository: repo}}
	offline := a
	offline.Task.ID, offline.Task.ChildName = "task-00000000000000000000000000000003", "offline"
	stale := a
	stale.Task.ID, stale.Task.ChildName = "task-00000000000000000000000000000004", "stale"
	p := ports.ParentSnapshot{Task: ports.TaskBinding{ID: pid, Kind: ports.ParentTask, Owner: "owner", Repository: repo},
		Status: "running", Epoch: 3, Children: []ports.ChildSnapshot{a, offline, stale}, Final: ports.ChildSnapshot{Task: ports.TaskBinding{ChildName: "__final__", Kind: ports.FinalTask}},
		Document: ports.JSONDocument(`{"nodes":{"first":{},"offline":{},"stale":{},"__final__":{}}}`),
		Definition: ports.ParentDefinition{MaxParallel: 3, NodeRepositories: map[ports.NodeID]ports.Repository{node.Node: repo},
			Children: []ports.ChildDefinition{{Name: "first", Execution: &node.Node}, {Name: "offline", Execution: &node.Node}, {Name: "stale", Execution: &node.Node}}}}
	authority := clusterReviewAuthority{historyListFixture: historyListFixture{parents: map[ports.TaskID]ports.ParentSnapshot{pid: p}},
		node: ports.NodeObservation{Binding: node}, members: map[ports.TaskID]ports.TaskBinding{a.Task.ID: a.Task, offline.Task.ID: offline.Task, stale.Task.ID: stale.Task}}
	var calls atomic.Int32
	rpc := activityRPC{read: func(b ports.NodeBinding, f ports.ParentFence, req ports.NodeEvidenceRequest) (ports.NodeEvidence, error) {
		calls.Add(1)
		w := req.Activity
		if b != node || req.Operation != ports.OpStatus || w == nil || w.Parent != pid || w.Task != req.TaskID ||
			f.ParentID != w.Parent || f.ControlEpoch != w.Epoch || f.Generation != w.Generation || f.RunID == nil || *f.RunID != w.Run {
			t.Errorf("activity request escaped the frozen binding: %+v, %+v, %+v", b, f, req)
			return ports.NodeEvidence{}, contract.Error(ports.ErrBindingChanged, nil)
		}
		if req.TaskID == offline.Task.ID {
			return ports.NodeEvidence{}, contract.Error(ports.ErrNodeUnavailable, nil)
		}
		sample := &ports.MemberActivity{Binding: *w, At: time.Now().UTC(), Stage: "implement",
			ChildLive: true, Scan: "complete", Worktree: contract.SHA256([]byte("fixture")),
			Checks: []ports.GoTestActivity{{Kind: ports.GoTestFullRace}}}
		if req.TaskID == stale.Task.ID {
			sample.Binding.Generation--
		}
		return ports.NodeEvidence{Activity: sample}, nil
	}}
	grants := Grants{Authority: authority, Principals: map[ports.PrincipalID]PrincipalGrant{
		"owner":  {Scopes: map[ports.Scope]bool{ports.ScopeRead: true}, Repositories: map[ports.NodeID]map[ports.RepoAlias]bool{node.Node: {repo.Alias: true}}},
		"denied": {Scopes: map[ports.Scope]bool{ports.ScopeRead: true, ports.ScopeHuman: true}},
	}}
	s := Service{Authority: authority, Auth: grants, NodesRPC: rpc, RPCTimeout: time.Second}
	query := ports.StatusRequest{Target: ports.TaskTarget{TaskID: pid}, Overview: true}
	c := ports.Caller{Authority: ports.ClusterAuthority, Origin: ports.OriginMCP, Principal: "denied"}
	if _, err := s.Status(t.Context(), c, query); errorCode(err) != ports.ErrNotFound || calls.Load() != 0 {
		t.Fatalf("denied status error %v, node reads %d", err, calls.Load())
	}
	c.Principal = "owner"
	out, err := s.Status(t.Context(), c, query)
	if err != nil || out.Parent == nil || out.Parent.Activity == nil {
		t.Fatalf("parent status %+v %v", out.Parent, err)
	}
	progress := out.Parent.Activity
	if progress.Running != 3 || progress.Observed != 1 || progress.FullRace != 1 ||
		progress.Members[0].TaskID != a.Task.ID || progress.Members[0].Stage != "" ||
		progress.Members[0].Attempt != 0 || progress.Members[0].ChildProcess != "running" || calls.Load() != 3 {
		t.Fatalf("partial node activity %+v, node reads %d", progress, calls.Load())
	}
	if samples := s.ParentActivity(t.Context(), p); len(samples) != 1 || samples[0].Binding.Task != a.Task.ID {
		t.Fatalf("scheduled activity %+v", samples)
	}
	delete(grants.Principals, "owner")
	before := calls.Load()
	if samples := s.ParentActivity(t.Context(), p); len(samples) != 0 || calls.Load() != before {
		t.Fatalf("revoked owner received %+v, node reads %d", samples, calls.Load()-before)
	}
}
