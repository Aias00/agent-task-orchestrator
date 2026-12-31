package parent

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

type stallPermission struct{ member ports.TaskBinding }

func (a stallPermission) Authorize(ctx context.Context, r ports.AuthorityRequest) (ports.AuthorizedScope, error) {
	if r.Task == nil || r.Task.TaskID != a.member.ID {
		return ports.AuthorizedScope{}, &ports.APIError{Code: ports.ErrForbidden}
	}
	return ports.AuthorizedScope{Task: &a.member}, nil
}
func TestStallGraphFiltersDependenciesAndHistory(t *testing.T) {
	root := ports.TaskID("task-00000000000000000000000000000001")
	gen := ports.Generation(2)
	member := func(id ports.TaskID, name string) ports.ChildSnapshot {
		return ports.ChildSnapshot{Task: ports.TaskBinding{ID: id, ParentID: &root, Kind: ports.ChildTask, Generation: &gen, ChildName: name}, State: "blocked", Generation: gen}
	}
	a := member("task-00000000000000000000000000000002", "up")
	b := member("task-00000000000000000000000000000003", "down")
	b.Document = []byte(`{"dependency_hold":{"reason":"unobserved"},"last_revalidation":{"failures":1,"last_error":"NODE_TIMEOUT"}}`)
	p := ports.ParentSnapshot{Task: ports.TaskBinding{ID: root, Kind: ports.ParentTask}, Epoch: 14, Status: "running", Children: []ports.ChildSnapshot{a, b},
		Definition: ports.ParentDefinition{Children: []ports.ChildDefinition{{Name: "up"}, {Name: "down", DependsOn: []string{"up"}}}}}
	g := StallGraphFacts(t.Context(), stallPermission{b.Task}, ports.Caller{}, p)
	if len(g.Members) != 1 || g.Members[0].Binding.Child != b.Task.ID || len(g.Members[0].WaitingFor) > 0 || len(g.Root.Refs) != 1 {
		t.Fatalf("unauthorized member %+v", g)
	}
	f, ok := g.UndispatchedStall(&b, nil)
	if !ok || !f.DependencyHold || f.Revalidation != nil || f.LastRevalidation == nil || task.DiagnoseStall(f).Category != "dependency_wait" {
		t.Fatalf("dependency %+v", f)
	}
	old := task.StallFacts{}
	old.Binding = f.Binding
	old.Historical = true
	g.JoinStallMember(&old)
	if old.DependencyHold || old.LastRevalidation != nil || len(old.Refs) != 0 {
		t.Fatal("historical graph mixed with current checkpoint")
	}
	if _, ok := g.UndispatchedStall(&a, nil); ok {
		t.Fatal("exposed unreadable member")
	}
}

func TestStallGraphRevalidationTracksPinAndRecovery(t *testing.T) {
	root := ports.TaskID("task-00000000000000000000000000000001")
	key := ports.TaskID("task-00000000000000000000000000000002")
	run := ports.RunID("run-00000000000000000000000000000001")
	gen := ports.Generation(1)
	b := ports.TaskBinding{ID: key, ParentID: &root, Kind: ports.ChildTask, Generation: &gen, ChildName: "up"}
	oid := ports.GitOID(strings.Repeat("a", 40))
	pin := ports.DependencyProduct{TaskID: key, ChildName: "up", Generation: gen, RunID: run, Tree: oid, Commit: oid, ProductID: ports.ProductID("product-" + strings.Repeat("b", 64))}
	checkpoint := ports.ChildSnapshot{Task: b, RunID: &run, Generation: gen, Artifact: &pin, State: "blocked",
		Document: []byte(`{"error":"NODE_TIMEOUT","revalidation":{"first_error":"NODE_UNAVAILABLE","last_error":"NODE_TIMEOUT","first_step":"inspect","last_step":"export","failures":1,"next":"2026-01-02T00:00:00Z"}}`)}
	p := ports.ParentSnapshot{Task: ports.TaskBinding{ID: root}, Epoch: 4, Status: "running", Children: []ports.ChildSnapshot{checkpoint},
		Definition: ports.ParentDefinition{Children: []ports.ChildDefinition{{Name: "up", Spec: ports.FrozenSpec{Contract: ports.WorkerContract{MaxAttempts: 2}}}}}}
	g := StallGraphFacts(t.Context(), stallPermission{b}, ports.Caller{}, p)
	f := g.Members[0]
	d := task.DiagnoseStall(f)
	if d.Category != "environment" || d.RecommendedAction != "wait_environment_and_recheck" || d.RetainedProduct != pin.ProductID || d.RemainingBudget.ExecutionLeft != nil {
		t.Fatalf("active observation %+v", d)
	}
	p.Children[0].State = "passed"
	p.Children[0].Document = []byte(strings.ReplaceAll(string(checkpoint.Document), `"revalidation"`, `"last_revalidation"`))
	latest := StallGraphFacts(t.Context(), stallPermission{b}, ports.Caller{}, p)
	d = task.DiagnoseStall(latest.Members[0])
	if d.Category != "not_stalled" || d.Revalidation != nil || d.LastRevalidation == nil || g.Root.Binding.GraphRevision == latest.Root.Binding.GraphRevision {
		t.Fatalf("recovered observation %+v", d)
	}

	for _, row := range []struct {
		state  string
		reason ports.ErrorCode
		want   string
	}{
		{"unknown", "NODE_TIMEOUT", "reconcile_first"},
		{"unknown", "CLEANUP_BLOCKED", "reconcile_first"},
		{"unknown", "MUTATION_VIOLATION", "reconcile_first"},
		{"awaiting_acceptance", "", "awaiting_acceptance"},
		{"resuming", "", "resuming"},
		{"retry_pending", "", "retry_pending"},
		{"invalidating", ports.ErrProductChanged, "invalidating"},
		{"invalidated", ports.ErrProductChanged, "invalidated"},
		{"blocked", ports.ErrProductChanged, "product_changed"},
	} {
		t.Run(row.state+string(row.reason), func(t *testing.T) {
			c := checkpoint
			c.State = row.state
			c.Document = []byte(`{"error":"` + string(row.reason) + `"}`)
			p.Children[0] = c
			graph := StallGraphFacts(t.Context(), stallPermission{b}, ports.Caller{}, p)
			m := graph.Members[0]
			var node task.StallFacts
			node.Binding = m.Binding
			node.State = "blocked"
			node.Reason = "REVIEW_CHANGES_REQUESTED"
			node.Question = &task.StallQuestion{Kind: ports.ReviewBudgetQuestion}
			node.RetainedProduct = pin.ProductID
			node.Binding.Product = pin.ProductID
			graph.JoinStallMember(&node)
			got := task.DiagnoseStall(node)
			if got.State != m.State || got.Reason != row.reason || got.Question != nil {
				t.Fatalf("ignored graph %+v", got)
			}
			switch row.want {
			case "reconcile_first":
				if got.Category != row.want || got.RecommendedAction != "reconcile_state" {
					t.Fatal("unknown overwritten")
				}
			case "invalidating", "invalidated", "product_changed":
				if got.RetainedProduct != "" || m.RetainedProduct != "" || got.Binding.Product != "" || len(got.AffectedDependents) != 0 || len(m.WaitingFor) != 0 {
					t.Fatal("invalidated pin survived")
				}
			default:
				if !slices.Contains(got.Constraints, row.want) || got.RecommendedAction != "none" {
					t.Fatalf("state %s constraints %v action %s", got.State, got.Constraints, got.RecommendedAction)
				}
			}
			node.Historical = true
			node.State = "completed"
			node.Reason = ""
			node.Binding.GraphRevision = ""
			graph.JoinStallMember(&node)
			if node.State != "completed" || node.Reason != "" || node.Binding.GraphRevision != "" {
				t.Fatal("historical view inherited checkpoint")
			}
		})
	}
	dependent := ports.ChildSnapshot{Task: ports.TaskBinding{ID: "task-00000000000000000000000000000003", ParentID: &root, Kind: ports.ChildTask, Generation: &gen, ChildName: "down"}, Generation: gen, State: "pending"}
	p.Children = []ports.ChildSnapshot{checkpoint, dependent}
	p.Definition.Children = append(p.Definition.Children, ports.ChildDefinition{Name: "down", DependsOn: []string{"up"}})
	visible := map[ports.TaskID]bool{key: true, dependent.Task.ID: true}
	up := memberStallFacts(p, checkpoint, visible)
	down := memberStallFacts(p, dependent, visible)
	if !slices.Equal(up.AffectedDependents, []ports.TaskID{dependent.Task.ID}) || len(down.WaitingFor) != 1 || down.WaitingFor[0].TaskID != key {
		t.Fatal("missing visible upstream")
	}
	for _, state := range []string{"invalidating", "invalidated"} {
		dependent.State = state
		dependent.Artifact = &pin
		dependent.Document = []byte(`{"dependency_hold":{},"error":"` + string(ports.ErrProductChanged) + `"}`)
		p.Children[1] = dependent
		up = memberStallFacts(p, checkpoint, visible)
		down = memberStallFacts(p, dependent, visible)
		if len(up.AffectedDependents) > 0 || down.DependencyHold || len(down.WaitingFor) > 0 || down.RetainedProduct != "" || down.Reason != ports.ErrProductChanged {
			t.Fatalf("stale dependency after %s", state)
		}
	}
	p.Children = p.Children[:1]
	p.Stop = true
	p.Children[0].Document = []byte(`{"error":"REVIEW_CHANGES_REQUESTED"}`)
	for _, status := range []ports.TaskState{"stopping", "stopped"} {
		p.Status = status
		graph := StallGraphFacts(t.Context(), stallPermission{b}, ports.Caller{}, p)
		node := task.StallFacts{}
		node.Binding = graph.Members[0].Binding
		node.State, node.Reason = "blocked", "REVIEW_CHANGES_REQUESTED"
		node.Question = &task.StallQuestion{ID: "grant", Kind: ports.ReviewBudgetQuestion, Ref: task.StallEvidenceRef{StallBinding: node.Binding, Source: "question"}}
		limit := 1
		node.Retry.ReviewReworks, node.Retry.MaxReviewRounds = &limit, &limit
		if task.DiagnoseStall(node).RecommendedAction != "decide_review_budget" {
			t.Fatal("fixture must expose the local budget decision")
		}
		graph.JoinStallMember(&node)
		got := task.DiagnoseStall(node)
		if !got.StopRequested || got.Question != nil || got.RecommendedAction != "none" || len(got.AlternativeActions) != 0 {
			t.Fatalf("lost graph stop at %s: %+v", status, got)
		}
	}
	p.Status = "running"
	p.Stop = false
	p.Children[0].State = "passed"
	p.Children[0].Generation++
	broken := StallGraphFacts(t.Context(), stallPermission{b}, ports.Caller{}, p)
	if len(broken.Root.Missing) == 0 || broken.Members[0].RetainedProduct != "" || broken.Root.Missing[0].Ref.Child != key {
		t.Fatalf("unconfirmed member %+v", broken)
	}
	newGen := p.Children[0].Generation
	renewed := b
	renewed.Generation = &newGen
	p.Children[0].Task = renewed
	newPin := pin
	newPin.Generation = newGen
	newPin.ProductID = ports.ProductID("product-" + strings.Repeat("d", 64))
	p.Children[0].Artifact = &newPin
	p.Children[0].Document = []byte(`{}`)
	recovered := StallGraphFacts(t.Context(), stallPermission{renewed}, ports.Caller{}, p)
	if len(recovered.Root.Missing) > 0 || len(recovered.Members) != 1 || recovered.Members[0].RetainedProduct != newPin.ProductID || *recovered.Members[0].Binding.Generation != newGen || recovered.Root.Binding.GraphRevision == latest.Root.Binding.GraphRevision {
		t.Fatalf("old graph %+v", recovered)
	}
}
