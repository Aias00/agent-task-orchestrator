package node

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

type reconcileOnlyNode struct{ ports.NodeRPC }

func TestV1ReconcileUsesNodeSettlementAndV1ExecutionShape(t *testing.T) {
	binding := ports.NodeBinding{Cluster: "fixture", Node: "node", Instance: "instance"}
	task := ports.TaskID("task-00000000000000000000000000000001")
	run := "run-00000000000000000000000000000001"
	called := false
	h := Handler{
		Identity: Identity{ClusterID: binding.Cluster, NodeID: binding.Node},
		Node:     reconcileOnlyNode{},
		Binding:  binding,
		ReconcileLegacy: func(_ context.Context, b ports.NodeBinding, lease ports.TaskLease) (ports.StatusView, error) {
			called = true
			if b != binding || lease.TaskID != task || lease.Owner != "fixture-owner" || lease.Epoch != 2 {
				t.Fatalf("fence: %+v %+v", b, lease)
			}
			return ports.StatusView{Document: json.RawMessage(`{"execution":{"state":"running","verified":true,"run_id":"` + run + `","pid":123}}`)}, nil
		},
	}
	got := h.dispatch(context.Background(), RPCRequest{
		Protocol: ProtocolVersion, ClusterID: binding.Cluster, NodeID: binding.Node, Operation: "reconcile",
		Arguments: map[string]any{"task_id": string(task), "owner_id": "fixture-owner", "epoch": json.Number("2")},
	})
	if !called || !got.OK {
		t.Fatalf("reconcile: %+v", got)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var reply struct {
		Data struct {
			Execution map[string]any `json:"execution"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		t.Fatal(err)
	}
	execution := reply.Data.Execution
	if execution["state"] != "active" || execution["run_id"] != run ||
		execution["execution_policy"] != string(ports.ObserverOnly) || execution["pid"] != nil {
		t.Fatalf("execution: %+v", execution)
	}
}
