package cluster

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type recheckParentRPC struct {
	ports.NodeRPC
	node  ports.NodeBinding
	fence ports.ParentFence
	calls int
}

func (r *recheckParentRPC) ResumeChild(_ context.Context, b ports.NodeBinding, f ports.ParentFence) (ports.RunID, error) {
	r.node, r.fence = b, f
	r.calls++
	return "run-00000000000000000000000000000002", nil
}

func TestRemoteFinalRecheckUsesFrozenDispatch(t *testing.T) {
	priorRun := ports.RunID("run-00000000000000000000000000000001")
	finalNode := ports.NodeBinding{Cluster: "fixture", Node: "final-node", Instance: "fixture-instance"}
	final := ports.ChildSnapshot{Task: ports.TaskBinding{ID: "task-00000000000000000000000000000001",
		Kind: ports.FinalTask, ChildName: contract.FinalChild, Node: &finalNode},
		State: "resuming", Generation: 3, RunID: &priorRun,
		Manifest: &ports.IntegrationManifest{Digest: "frozen-manifest"},
		Document: json.RawMessage(`{"resume_from":"run-00000000000000000000000000000001","retry_kind":"recheck","checks_only":true,"launch_attempts":1}`)}
	if kind := childLaunchKind(record.Get[record.Object](record.Object{"child": final.Document}, "child")); kind != ports.RunRecheck {
		t.Fatalf("wrong retained launch kind: %s", kind)
	}
	p := ports.ParentSnapshot{Task: ports.TaskBinding{ID: "parent"}, Final: final, Epoch: 2,
		Definition: ports.ParentDefinition{Integration: &finalNode.Node, FinalExecution: &finalNode.Node}}
	fence := ports.ParentFence{ParentID: p.Task.ID, ChildName: contract.FinalChild, Generation: final.Generation, ControlEpoch: p.Epoch, RunID: &priorRun,
		ManifestSHA: &final.Manifest.Digest}
	ex := ports.ChildExecution{Parent: p.Task.ID, Child: final, Manifest: *final.Manifest, Control: fence}
	cmd, _, err := launchCommand(ex, ports.RunRecheck)
	if err != nil || cmd.Kind != ports.CommandRecheck {
		t.Fatalf("recheck used the wrong command: %+v, %v", cmd, err)
	}
	var payload struct {
		PriorRun   ports.RunID `json:"prior_run_id"`
		ChecksOnly bool        `json:"checks_only"`
	}
	if err := json.Unmarshal(cmd.Payload, &payload); err != nil || payload.PriorRun != priorRun || !payload.ChecksOnly {
		t.Fatalf("recheck lost its input fence: %s, %v", cmd.Payload, err)
	}
	a := remoteInputAuthority{snapshot: p, node: ports.NodeObservation{Binding: finalNode}}
	probe := &recheckParentRPC{}
	backend := RemoteBackend{Authority: a, Inventory: a, Nodes: probe, Timeout: time.Second}
	got, err := backend.LaunchChild(t.Context(), ex, ports.RunRecheck)
	if err != nil || got == "" || probe.calls != 1 || probe.node != finalNode || probe.fence != fence {
		t.Fatalf("wrong final dispatch: run=%s err=%v rpc=%+v", got, err, probe)
	}
	ex.Child.Generation--
	if _, err = backend.LaunchChild(t.Context(), ex, ports.RunRecheck); errorCode(err) != ports.ErrStaleRequest || probe.calls != 1 {
		t.Fatalf("stale final generation escaped the controller: %v, calls=%d", err, probe.calls)
	}
}
