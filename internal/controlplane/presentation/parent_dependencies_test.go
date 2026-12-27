package presentation

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestParentDependencyIndexPreservesCurrentBindingsAndDeliverables(t *testing.T) {
	run := ports.RunID("run-provider")
	provider := ports.ChildSnapshot{
		Task: ports.TaskBinding{ID: "task-provider", ChildName: "provider"}, Generation: 2, State: "passed", RunID: &run,
		Artifact: &ports.DependencyProduct{TaskID: "task-provider", Generation: 2, RunID: run, ProductID: "product-provider"},
	}
	consumer := ports.ChildSnapshot{
		Task: ports.TaskBinding{ID: "task-consumer", ChildName: "consumer"}, State: "pending",
	}
	parent := ports.ParentSnapshot{
		Children: []ports.ChildSnapshot{provider, consumer},
		Definition: ports.ParentDefinition{Children: []ports.ChildDefinition{
			{Name: "provider"},
			{Name: "consumer", DependsOn: []string{"provider"}, Consumes: []ports.DeliverableConsumption{
				{ChildKey: "provider", Deliverable: "binary"}, {ChildKey: "provider", Deliverable: "schema"},
				{ChildKey: "unrelated", Deliverable: "other"},
			}},
		}},
	}
	index := parentDependencyIndex(parent)
	forward := index["task-consumer"].DependsOn[0]
	reverse := index["task-provider"].DependedBy[0]
	if forward.TaskID != provider.Task.ID || forward.ChildKey != "provider" || forward.Status != "passed" ||
		!forward.Satisfied || forward.Gap != "" || forward.RunID == nil || *forward.RunID != run ||
		forward.ProductID == nil || *forward.ProductID != provider.Artifact.ProductID {
		t.Fatalf("incorrect upstream binding: %+v", forward)
	}
	if reverse.TaskID != consumer.Task.ID || reverse.ChildKey != "consumer" || reverse.Status != "pending" ||
		!reverse.Satisfied || reverse.Gap != forward.Gap || reverse.RunID != nil || reverse.ProductID != nil {
		t.Fatalf("incorrect downstream binding: %+v", reverse)
	}
	if !slices.Equal(forward.Deliverables, []string{"binary", "schema"}) || !slices.Equal(reverse.Deliverables, forward.Deliverables) {
		t.Fatalf("incorrect consumption: upstream %+v, downstream %+v", forward, reverse)
	}

	parent.Children[0].State = "running"
	parent.Children[0].Document = json.RawMessage(`{"run_outcome":"completed"}`)
	parent.Children[0].Artifact.Generation--
	index = parentDependencyIndex(parent)
	forward, reverse = index["task-consumer"].DependsOn[0], index["task-provider"].DependedBy[0]
	if forward.Satisfied || reverse.Satisfied || forward.ProductID != nil ||
		forward.Gap != waitingParentRegistration || reverse.Gap != waitingParentRegistration {
		t.Fatalf("settled run exposed a stale product or missed the registration gap: %+v %+v", forward, reverse)
	}

	parent.Children[0].State = "awaiting_acceptance"
	parent.Children[0].Artifact.Generation++
	forward = parentDependencyIndex(parent)["task-consumer"].DependsOn[0]
	if forward.Satisfied || forward.Gap != "upstream_not_passed" || forward.ProductID == nil {
		t.Fatalf("registered product awaiting acceptance treated as unregistered or passed: %+v", forward)
	}
}

func TestParentDependencyIndexFiltersMembersBeforeLinking(t *testing.T) {
	parent := ports.ParentSnapshot{
		Definition: ports.ParentDefinition{Children: []ports.ChildDefinition{
			{Name: "private-provider"},
			{Name: "consumer", DependsOn: []string{"private-provider"}, Consumes: []ports.DeliverableConsumption{
				{ChildKey: "private-provider", Deliverable: "private-deliverable"},
			}},
			{Name: "private-consumer", DependsOn: []string{"consumer"}},
		}},
		Children: []ports.ChildSnapshot{
			{Task: ports.TaskBinding{ID: "private-provider-id", ChildName: "private-provider"}, State: "passed"},
			{Task: ports.TaskBinding{ID: "consumer-id", ChildName: "consumer"}, State: "pending"},
			{Task: ports.TaskBinding{ID: "private-consumer-id", ChildName: "private-consumer"}, State: "pending"},
		},
	}
	allowed := func(hint ports.ActionHint) bool { return hint.Target.TaskID == "consumer-id" }
	overview := Overview(VisibleParent(parent, allowed), allowed)
	consumer := overview.Children[0]
	if len(consumer.DependsOn) != 1 || len(consumer.DependedBy) != 0 || len(*overview.DependencyIndex) != 1 {
		t.Fatalf("unexpected visible dependency graph: %+v", overview)
	}
	edge := consumer.DependsOn[0]
	if edge.Status != "unknown" || edge.Gap != "upstream_unknown" || edge.Satisfied {
		t.Fatalf("missing unknown dependency: %+v", edge)
	}
	wire, err := json.Marshal(overview)
	if err != nil || strings.Contains(string(wire), "private-") {
		t.Fatalf("overview leaked a hidden member reference: %s, %v", wire, err)
	}
}
