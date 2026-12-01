package presentation

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestParentOverviewCheckpointDependencies(t *testing.T) {
	root := t.TempDir()
	t.Setenv("ATO_HOME", filepath.Join(root, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	upstream := ports.ChildSnapshot{Task: ports.TaskBinding{ID: "upstream-id", ChildName: "upstream"}, State: "passed"}
	downstream := ports.ChildSnapshot{Task: ports.TaskBinding{ID: "downstream-id", ChildName: "downstream"}, State: "pending",
		Document: json.RawMessage(`{"blocked_by":["upstream-id"]}`)}
	final := ports.ChildSnapshot{Task: ports.TaskBinding{ID: "final-id", ChildName: "__final__", Kind: ports.FinalTask}, State: "pending"}
	parent := ports.ParentSnapshot{
		Definition: ports.ParentDefinition{Children: []ports.ChildDefinition{
			{Name: "upstream"}, {Name: "downstream", DependsOn: []string{"upstream"}},
		}},
		Children: []ports.ChildSnapshot{upstream, downstream, final}, Final: final,
	}
	overview := Overview(parent, nil)
	waiting := overview.Children[1]
	if overview.ChildCount != 2 || overview.Counts["waiting_dependencies"] != 1 ||
		overview.FinalAcceptance.TaskID != final.Task.ID || len(waiting.WaitingFor) != 1 ||
		waiting.WaitingFor[0].TaskID != upstream.Task.ID || waiting.WaitingFor[0].Status != "passed" {
		t.Fatalf("checkpoint dependency or final accounting lost: %+v", overview)
	}

	parent.Children[1].State = "running"
	running := Overview(parent, nil).Children[1]
	if running.Category != "running" || len(running.WaitingFor) != 0 {
		t.Fatalf("historical dependency wait attached to running child: %+v", running)
	}

	parent.Children[1].State, parent.Children[1].Document = "pending", nil
	parent.Children[0].State = "blocked"
	overview = Overview(parent, nil)
	if overview.Children[0].Reason != "unknown" || overview.Children[0].Responsible != "unknown" ||
		overview.Children[1].Category != "waiting_dependencies" || len(overview.Children[1].WaitingFor) != 1 {
		t.Fatalf("legacy checkpoint fabricated a reason or missed a dependency: %+v", overview.Children)
	}

	parent.Stop = true
	stopping := Overview(parent, nil)
	if !stopping.StopRequested || stopping.Children[1].NextStep != "Monitor STOP" || len(stopping.Children[1].WaitingFor) != 0 {
		t.Fatalf("dependency wait overrode the parent STOP: %+v", stopping)
	}
}
