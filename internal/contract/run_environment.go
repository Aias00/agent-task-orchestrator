package contract

import "github.com/Aias00/agent-task-orchestrator/internal/ports"

func DeclaredRunEnvironment(contract ports.WorkerContract) ports.RunEnvironmentPolicy {
	worker := EffectiveWorker(contract)
	policy := contract.Sandbox
	return ports.RunEnvironmentPolicy{Agent: worker.Kind, Transport: worker.Transport, Sandbox: policy.Mode,
		NetworkAccess: policy.NetworkAccess, WritableRoots: len(policy.WritableRoots)}
}

// RunEnvironmentScope binds an observation without exposing the placement or
// borrowing the current generation of a different run.
func RunEnvironmentScope(task ports.TaskBinding, run ports.RunID) ports.SHA256 {
	var node []string
	if task.Node != nil {
		node = []string{string(task.Node.Cluster), string(task.Node.Node), string(task.Node.Instance)}
	}
	digest, _ := Digest([]any{"run_environment_v1", task.ID, run, node, task.Generation})
	return digest
}

func RunProcessFingerprint(run ports.RunID, process ports.ProcessIdentity) ports.SHA256 {
	digest, _ := Digest([]any{"run_process_v1", run, process.PID, process.Birth})
	return digest
}

func RunEnvironmentPolicySHA(policy ports.RunEnvironmentPolicy) ports.SHA256 {
	fields := object{"agent": policy.Agent, "transport": policy.Transport, "sandbox": policy.Sandbox,
		"additional_writable_root_count": policy.WritableRoots}
	if policy.NetworkAccess != nil {
		fields["network_access"] = *policy.NetworkAccess
	}
	digest, _ := Digest(fields)
	return digest
}
