package observer

import (
	"context"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type terminalParentFixture struct {
	ParentReader
	snapshot ports.ParentSnapshot
}

func (f terminalParentFixture) Parent(context.Context, ports.TaskID) (ports.ParentSnapshot, error) {
	return f.snapshot, nil
}

func TestTerminalParentFailure(t *testing.T) {
	root := ports.TaskID("root")
	gen := ports.Generation(2)
	member := ports.TaskBinding{ID: "member", ParentID: &root, Kind: ports.ChildTask, Generation: &gen}
	child := ports.ChildSnapshot{Task: member, Generation: gen}
	p := ports.ParentSnapshot{Task: ports.TaskBinding{ID: root}, Children: []ports.ChildSnapshot{child}, Status: "stopped"}
	check := func(want bool) {
		t.Helper()
		o := Observer{d: Dependencies{Role: LocalAuthority, Parents: terminalParentFixture{snapshot: p}}}
		if o.terminalParent(t.Context(), member) != want {
			t.Fatalf("parent %+v", p)
		}
	}
	check(true)
	p.Status = "running"
	check(false)
	p.Status = "completed"
	check(true)
	p.Mirror = true
	check(false)
	p.Mirror = false
	p.Children[0].Generation++
	check(false)
	p.Children = nil
	check(false)
	member.Kind = ports.FinalTask
	child.Task = member
	p.Final = child
	check(true)
	p.Task.ID = "other"
	check(false)
}
