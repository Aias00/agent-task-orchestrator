package presentation

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestParentRequirementCoverage(t *testing.T) {
	binding := ports.TaskBinding{ID: "task-parent", Kind: ports.ParentTask}
	view := ports.StatusView{
		Task: ports.TaskSummary{Task: binding, State: "completed"},
		Parent: &ports.ParentSnapshot{Task: binding, Status: "completed",
			Final: ports.ChildSnapshot{Task: ports.TaskBinding{ID: "task-final", Kind: ports.FinalTask}, State: "passed"}},
		RequirementProduct: &ports.RequirementProduct{ID: "private-product-witness"},
		RequirementCoverage: []ports.RequirementCoverage{{
			ID: "proof", Kind: ports.CommandCriterion, Description: "Verify integration", Status: "passed",
			Contributions: []ports.RequirementEvidence{},
			FinalEvidence: &ports.RequirementEvidence{
				TaskID: "task-final", CriterionID: "proof", Status: "passed", Source: ports.ProofHostCheck, ReceiptID: "receipt",
			},
		}},
	}
	p := New()
	for _, asCheckpoint := range []bool{false, true} {
		if asCheckpoint {
			view.Document = json.RawMessage(`{"final_acceptance":{"task_id":"task-final","state":"passed"}}`)
			view.Parent = nil // Cluster controller status can carry the checkpoint as a document.
		}
		doc, err := json.Marshal(p.Status(view))
		if err != nil {
			t.Fatal(err)
		}
		var wire struct {
			Coverage []ports.RequirementCoverage `json:"requirement_coverage"`
			Final    json.RawMessage             `json:"final_acceptance"`
		}
		if err := json.Unmarshal(doc, &wire); err != nil || len(wire.Coverage) != 1 || wire.Coverage[0].FinalEvidence == nil ||
			wire.Coverage[0].FinalEvidence.ReceiptID != "receipt" || !bytes.Contains(wire.Final, []byte(`"status":"passed"`)) ||
			bytes.Contains(doc, []byte("private-product-witness")) {
			t.Fatalf("coverage or legacy final projection invalid: %s, %v", doc, err)
		}
	}
	view.RequirementCoverage = nil
	if _, ok := p.Status(view)["requirement_coverage"]; ok {
		t.Fatal("legacy status emitted an empty coverage field")
	}
}
