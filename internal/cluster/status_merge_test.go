package cluster

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestStatusMergesOnlyBoundPublicExecutionEvidence(t *testing.T) {
	generation, stale := ports.Generation(4), ports.Generation(3)
	run := ports.RunID("child-run")
	local := ports.TaskBinding{ID: "child", Generation: &generation, Repository: ports.Repository{Root: "/private/tree"}}
	binding := ports.RunBinding{Task: local, RunID: run, Attempt: 2, Owner: "private-owner"}
	node := &ports.StatusView{
		Task: ports.TaskSummary{Task: local, State: "completed"},
		Run:  &ports.RunRecord{Binding: binding, State: ports.RunRunning, Stage: []byte(`{"private":true}`)},
		Execution: ports.ExecutionView{
			Current: true,
			Inputs:  ports.InputProgress{Stored: 6, Pending: true},
			Handoff: &ports.Handoff{Binding: binding, Status: "prepared", Facts: []byte(`{"private":true}`),
				Inputs: ports.InputSnapshot{Revision: 5}, Dispatch: &ports.EventRef{TaskID: local.ID, RunID: &run, ID: 7}},
		},
	}
	result := ports.StatusView{
		Task:      ports.TaskSummary{Task: ports.TaskBinding{ID: local.ID}, State: "reconciling"},
		Execution: ports.ExecutionView{Policy: ports.ObserverOnly, Source: "parent_checkpoint"},
	}
	mergeNodeStatus(&result, node, local.ID, run, &stale)
	mergeNodeStatus(&result, node, local.ID, "older-run", &generation)
	if result.Run != nil || result.Execution.Handoff != nil {
		t.Fatal("mismatched generation or run contributed evidence")
	}
	mergeNodeStatus(&result, node, local.ID, run, &generation)
	if result.Task.State != "reconciling" || result.Execution.Current || result.Execution.Source != "node_read" ||
		result.Execution.Policy != ports.ObserverOnly || result.Execution.Inputs.Stored != 6 {
		t.Fatalf("incorrect authority or input evidence: %+v", result)
	}
	if result.Run == nil || result.Run.Binding.Attempt != 2 || result.Run.Binding.Owner != "" ||
		result.Run.Binding.Task.Repository.Root != "" || len(result.Run.Stage) != 0 {
		t.Fatalf("incorrect public run: %+v", result.Run)
	}
	proof := result.Execution.Handoff
	if proof == nil || proof.Status != "prepared" || proof.Inputs.Revision != 5 ||
		proof.Dispatch == nil || proof.Dispatch.ID != 7 || len(proof.Facts) != 0 {
		t.Fatalf("incorrect public proof: %+v", proof)
	}
}
