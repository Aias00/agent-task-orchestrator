package integrationtests

import (
	"context"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type unavailableChecks struct {
	parent.ChildStore
	task ports.TaskID
}

func (s unavailableChecks) CurrentChecks(ctx context.Context, task ports.TaskID, run *ports.RunID) ([]ports.CheckReceipt, error) {
	if task == s.task {
		return nil, contract.Error(ports.ErrBusy, &task)
	}
	return s.ChildStore.CurrentChecks(ctx, task, run)
}

type parentReadFault struct {
	ports.ChildBackend
	at    string
	stops int
}

func (b *parentReadFault) QueryChild(ctx context.Context, ex ports.ChildExecution) (ports.ChildReport, error) {
	r, err := b.ChildBackend.QueryChild(ctx, ex)
	if err == nil && ex.Child.Task.ChildName == "a" && ex.Child.Artifact != nil && b.at == "query" {
		return ports.ChildReport{}, contract.Error(ports.ErrBusy, nil)
	}
	return r, err
}
func (b *parentReadFault) ExportChild(ctx context.Context, ex ports.ChildExecution) (ports.DependencyProduct, error) {
	if b.at == "export" && ex.Child.Task.ChildName == "a" && ex.Child.Artifact != nil {
		return ports.DependencyProduct{}, contract.Error(ports.ErrProductChanged, nil)
	}
	return b.ChildBackend.ExportChild(ctx, ex)
}
func (b *parentReadFault) StopChild(context.Context, ports.ChildExecution) error {
	b.stops++
	return contract.Error(ports.ErrCleanupBlocked, nil)
}

func TestParentUnconfirmedObservationKeepsPin(t *testing.T) {
	for _, at := range []string{"report", "query", "export"} {
		t.Run(at, func(t *testing.T) {
			g := newGitWorkflowFixture(t, []workflowNode{{name: "a"}, {name: "b", deps: []string{"a"}}, {name: "c", deps: []string{"b"}}}, false)
			g.tick(t)
			g.finish(t, "a")
			before := g.tick(t)
			if before.Children[0].Artifact == nil || before.Children[1].State != "running" {
				t.Fatal("missing fixture pin")
			}
			g.finish(t, "b")
			b := &parentReadFault{ChildBackend: g.engine.Backend, at: at}
			original := g.engine.Backend
			if at == "report" {
				local := original.(parent.LocalBackend)
				local.Store = unavailableChecks{local.Store, before.Children[0].Task.ID}
				b.ChildBackend = local
			}
			g.engine.Backend = b
			after := g.tick(t)
			n := after.Children[0]
			fields := decode[record.Object](t, n.Document)
			if n.State == "invalidated" || n.Artifact == nil || n.Artifact.ProductID != before.Children[0].Artifact.ProductID || b.stops != 0 || len(g.launches) != 2 || after.Children[1].State == "passed" || len(fields["revalidation"]) == 0 {
				t.Fatalf("unconfirmed %s: state=%s, next=%s, stops=%d, launches=%d", at, n.State, after.Children[1].State, b.stops, len(g.launches))
			}
			if at != "export" && record.Get[string](fields, "error") != "BUSY" {
				t.Fatalf("first cause lost: %s", fields["error"])
			}
			g.engine.Backend = original
			if record.Get[record.Object](fields, "revalidation")["next"] != nil {
				updateWorkflowFixture(t, g.authority, after, func(doc map[string]any) {
					doc["nodes"].(map[string]any)["a"].(map[string]any)["revalidation"].(map[string]any)["next"] = "2020-01-01T00:00:00Z"
				})
			} else {
				must(t, g.engine.ControlLocal(g.ctx, g.parentID, parent.Control{Kind: ports.CommandResume, Fence: ports.ParentFence{ChildName: "a"}}))
			}
			recovered := g.tick(t)
			if recovered.Children[0].State != "passed" || recovered.Children[0].Generation != n.Generation || *recovered.Children[0].RunID != *n.RunID || recovered.Children[1].State != "passed" || recovered.Children[2].State != "running" || len(g.launches) != 3 {
				t.Fatalf("failed to recover in place: %s %s %s, %d launches", recovered.Children[0].State, recovered.Children[1].State, recovered.Children[2].State, len(g.launches))
			}
		})
	}
}
