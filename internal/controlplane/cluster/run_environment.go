package cluster

import (
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func boundRunEnvironment(environment *ports.RunEnvironment, node ports.NodeBinding, local ports.TaskID, generation *ports.Generation, run *ports.RunID) *ports.RunEnvironment {
	if environment == nil || node.Instance == "" || run == nil || environment.Evidence.RunID != *run {
		return nil
	}
	binding := ports.TaskBinding{ID: local, Generation: generation, Node: &node}
	if environment.Scope != contract.RunEnvironmentScope(binding, *run) {
		return nil
	}
	evidence := environment.Evidence
	if evidence.Snapshot != nil {
		if !contract.ValidRunEnvironmentSnapshot(environment.Scope, evidence.SnapshotSHA256, *run, *evidence.Snapshot) ||
			evidence.PolicySHA256 != contract.RunEnvironmentPolicySHA(evidence.Snapshot.Declared) ||
			evidence.PolicySHA256 != contract.RunEnvironmentPolicySHA(evidence.Declared) {
			return nil
		}
	} else if evidence.SnapshotSHA256 != "" {
		return nil
	}
	return environment
}

func filterRunEnvironment(data *ports.NodeEvidence, node ports.NodeBinding, local ports.TaskID, generation *ports.Generation, expected *ports.RunID) {
	if data.Status != nil {
		data.Status.Execution.Environment = boundRunEnvironment(data.Status.Execution.Environment, node, local, generation, expected)
	}
	if data.Evidence != nil {
		data.Evidence.Environment = boundRunEnvironment(data.Evidence.Environment, node, local, generation, expected)
	}
}

func environmentRun(request ports.NodeEvidenceRequest, fallback *ports.RunID) *ports.RunID {
	if request.Operation == ports.OpEvidence && request.Evidence != nil && request.Evidence.RunEnvironment != nil {
		return &request.Evidence.RunEnvironment.RunID
	}
	return fallback
}

func snapshotRunID(task ports.ClusterTask) *ports.RunID {
	if task.Snapshot == nil {
		return nil
	}
	state := record.Get[record.Object](record.Object{"task": task.Snapshot.Document}, "task")
	snapshot := record.Get[record.Object](state, "execution")
	return record.Get[*ports.RunID](snapshot, "run_id")
}
