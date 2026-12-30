package presentation

import (
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/parent/activity"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/execution"
)

func TestParentRevalidationAcrossSurfaces(t *testing.T) {
	run := ports.RunID("run")
	p := ports.ParentSnapshot{Task: ports.TaskBinding{ID: "parent", Kind: ports.ParentTask}, Status: "reconciling", Document: ports.JSONDocument(`{"reason":"CLEANUP_BLOCKED"}`)}
	for _, name := range []string{"one", "two", "three", "four", "storage", "dag", "board"} {
		ch := ports.ChildSnapshot{Task: ports.TaskBinding{ID: ports.TaskID(name), ChildName: name, Kind: ports.ChildTask}, State: "passed"}
		def := ports.ChildDefinition{Name: name}
		switch name {
		case "storage":
			ch.State = "invalidated"
			ch.RunID = &run
			ch.Document = ports.JSONDocument(`{"error":"PRODUCT_CHANGED"}`)
		case "dag":
			def.DependsOn = []string{"storage"}
			ch.State = "invalidating"
			ch.RunID = &run
			ch.Document = ports.JSONDocument(`{"error":"CLEANUP_BLOCKED","stop_recovery_pending":true}`)
		case "board":
			def.DependsOn = []string{"dag"}
			ch.State = "invalidated"
			ch.Document = ports.JSONDocument(`{"error":"PRODUCT_CHANGED"}`)
		}
		p.Children = append(p.Children, ch)
		p.Definition.Children = append(p.Definition.Children, def)
	}
	p.Final = ports.ChildSnapshot{Task: ports.TaskBinding{ID: "final", ChildName: "__final__", Kind: ports.FinalTask}, State: "invalidated"}
	summary := parentactivity.Summary(p, nil, time.Now())
	v := Overview(p, nil)
	if summary.Passed != 4 || summary.Blocked != 2 || summary.Running != 0 || summary.Queued != 1 || v.Counts["completed"] != summary.Passed || v.Counts["blocked"] != summary.Blocked || v.Counts["waiting_dependencies"] != 1 || v.FinalAcceptance.Category != "waiting_dependencies" {
		t.Fatalf("inconsistent summary=%+v counts=%+v final=%s", summary, v.Counts, v.FinalAcceptance.Category)
	}
	if v.Summary.Primary.Member == nil || v.Summary.Primary.Member.ChildKey != "dag" {
		t.Fatalf("misleading primary %+v", v.Summary.Primary)
	}
	for _, f := range []ports.ExecutionPhaseFacts{execution.ParentExecutionPhaseFacts(p), execution.MemberExecutionPhaseFacts(p, p.Children[5], false)} {
		if card := execution.ProjectExecutionPhase(p.Task.ID, f); card.DisplayPhase != ports.PhaseBlocked {
			t.Errorf("phase=%s", card.DisplayPhase)
		}
	}
	ch := p.Children[6]
	if card := execution.ProjectExecutionPhase(p.Task.ID, execution.MemberExecutionPhaseFacts(p, ch, false)); card.DisplayPhase != ports.PhaseWaitingDependency {
		t.Fatalf("downstream phase=%s", card.DisplayPhase)
	}
}
