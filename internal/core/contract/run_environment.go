package contract

import (
	"bytes"
	"encoding/json"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func RunEnvironmentSnapshotSHA(scope ports.SHA256, snapshot ports.RunEnvironmentSnapshot) ports.SHA256 {
	raw, err := json.Marshal(snapshot)
	if err != nil {
		return ""
	}
	digest, _ := Digest([]any{"run_environment_snapshot_v1", scope, json.RawMessage(raw)})
	return digest
}

func ValidRunEnvironmentSnapshot(scope, digest ports.SHA256, run ports.RunID, snapshot ports.RunEnvironmentSnapshot) bool {
	d := snapshot.Declared
	_, supported := WorkerCapabilityFor(d.Agent, d.Transport)
	// Older frozen rows can omit the agent and sandbox. Preserve that
	// absence without inferring either from the current host.
	legacyWorker := d.Agent == "" && d.Transport == ports.WorkerBatch
	return ValidSHA(scope) && ValidSHA(digest) && snapshot.Version == 1 &&
		snapshot.RunID == run && ValidToken(string(run)) && ValidSHA(snapshot.SpecSHA256) &&
		snapshot.ExecutionPolicy == ports.ObserverOnly &&
		slices.Contains([]ports.RunKind{ports.RunInitial, ports.RunResume, ports.RunRecheck, ports.RunHostGit}, snapshot.Kind) &&
		slices.Contains([]string{"darwin", "linux", "unknown"}, snapshot.Platform) &&
		slices.Contains([]string{"amd64", "arm64", "unknown"}, snapshot.Architecture) &&
		(supported || legacyWorker) && d.Transport != "" && d.WritableRoots >= 0 && d.WritableRoots <= 16 &&
		(d.Sandbox == "" || d.Sandbox == ports.SandboxReadOnly || d.Sandbox == ports.SandboxWorkspaceWrite) &&
		digest == RunEnvironmentSnapshotSHA(scope, snapshot)
}

func ReadRunEnvironmentSnapshot(raw ports.JSONDocument, scope ports.SHA256, run ports.RunID) (ports.RunEnvironmentSnapshotReceipt, error) {
	var receipt ports.RunEnvironmentSnapshotReceipt
	bad := Error(ports.ErrInvalidEvidence, nil)
	if len(raw) > 2048 {
		return receipt, bad
	}
	canonical, err := CanonicalJSON(raw)
	if err != nil || json.Unmarshal(canonical, &receipt) != nil || receipt.Scope != scope ||
		!ValidRunEnvironmentSnapshot(scope, receipt.Digest, run, receipt.Snapshot) {
		return ports.RunEnvironmentSnapshotReceipt{}, bad
	}
	encoded, err := json.Marshal(receipt)
	if err != nil {
		return ports.RunEnvironmentSnapshotReceipt{}, bad
	}
	expected, err := CanonicalJSON(encoded)
	if err != nil || !bytes.Equal(canonical, expected) {
		return ports.RunEnvironmentSnapshotReceipt{}, bad
	}
	return receipt, nil
}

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
