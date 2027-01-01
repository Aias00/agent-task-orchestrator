package cluster

import (
	"context"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type memberPlacement struct {
	ports.ParentAuthority
	snapshot ports.ParentSnapshot
	nodes    []ports.NodeObservation
}

func (p memberPlacement) Parent(context.Context, ports.TaskID) (ports.ParentSnapshot, error) {
	return p.snapshot, nil
}

func (p memberPlacement) NodeInventory(context.Context) ([]ports.NodeObservation, error) {
	return p.nodes, nil
}

type ordinaryMemberRPC struct {
	ports.NodeRPC
	calls []ports.NodeID
}

func (r *ordinaryMemberRPC) SubmitChild(_ context.Context, b ports.NodeBinding, _ ports.ParentFence) (ports.RunID, error) {
	r.calls = append(r.calls, b.Node)
	return "legacy", nil
}

type successorMemberRPC struct{ *ordinaryMemberRPC }

func (r successorMemberRPC) LaunchSuccessorMember(_ context.Context, b ports.NodeBinding, _ ports.ParentFence, _ ports.RunKind) (ports.RunID, error) {
	return "new", nil
}

func (r successorMemberRPC) SyncSuccessorMember(context.Context, ports.NodeBinding, ports.ParentFence) error {
	return nil
}

func TestMixedVersionMemberDispatch(t *testing.T) {
	ctx := t.Context()
	fresh := ports.NodeBinding{Node: "new", Cluster: "fixture", Instance: "instance"}
	legacy := ports.NodeBinding{Node: "old", Cluster: "fixture", Instance: "instance"}
	d := &ports.GraphSuccessor{Head: ports.BudgetHead{Location: ports.ExecutionLocation{Site: ports.ExecutionSite{Node: fresh}}}}
	p := ports.ParentSnapshot{Task: ports.TaskBinding{ID: "parent"}, Graph: []ports.GraphRevision{{Receipt: ports.GraphReceipt{Child: "a"}, Successor: d}}}
	for _, name := range []string{"a", "b", "downstream"} {
		node := legacy.Node
		if name == "a" {
			node = fresh.Node
		}
		p.Definition.Children = append(p.Definition.Children, ports.ChildDefinition{Name: name, Execution: &node})
		p.Children = append(p.Children, ports.ChildSnapshot{Task: ports.TaskBinding{ID: ports.TaskID(name), Kind: ports.ChildTask, ChildName: name}})
	}
	a := memberPlacement{snapshot: p, nodes: []ports.NodeObservation{{Binding: fresh}, {Binding: legacy}}}
	old := &ordinaryMemberRPC{}
	backend := RemoteBackend{Authority: a, Inventory: a, Nodes: old, Timeout: time.Second}
	launch := func(index int) (ports.RunID, error) {
		return backend.LaunchChild(ctx, ports.ChildExecution{Parent: p.Task.ID, Child: p.Children[index]}, ports.RunInitial)
	}
	if _, err := launch(0); !ports.Is(err, ports.ErrUnsupportedCapability) || len(old.calls) != 0 {
		t.Fatalf("unsafe fallback %v %v", err, old.calls)
	}
	backend.Nodes = successorMemberRPC{old}
	if run, err := launch(0); err != nil || run != "new" {
		t.Fatalf("missing successor route %s %v", run, err)
	}
	for _, index := range []int{1, 2} {
		if run, err := launch(index); err != nil || run != "legacy" {
			t.Fatalf("ordinary member %s %v", run, err)
		}
	}
	if len(old.calls) != 2 || old.calls[0] != legacy.Node || old.calls[1] != legacy.Node {
		t.Fatal(old.calls)
	}
}
