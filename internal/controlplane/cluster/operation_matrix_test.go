package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestOperationMatrixNodeV2(t *testing.T) {
	binding := ports.NodeBinding{Cluster: "fixture", Node: "node", Instance: "current"}
	observations := 0
	node := &Node{Binding: binding, Observation: func(context.Context) (ports.NodeObservation, error) {
		observations++
		return ports.NodeObservation{Binding: binding, Ready: true}, nil
	}}
	h := RPCHandler{Node: node, ControllerToken: "fixture-token", AllowedHosts: map[string]bool{"node.invalid": true}}
	operations := []string{
		"health", "validate", "apply", "reconcile", "evidence", "workflow_validate",
		"workflow_query", "workflow_evidence", "workflow_submit", "workflow_resume",
		"successor_read", "successor_apply", "successor_reconcile",
		"workflow_successor_submit", "workflow_successor_resume", "workflow_successor_input",
		"workflow_stop", "workflow_sync_input", "workflow_answer", "workflow_recover",
		"workflow_control_reconcile", "workflow_integrate", "workflow_resolve", "workflow_artifact",
		"workflow_bundle_read", "workflow_bundle_receive", "workflow_bundle_publish", "workflow_bundle_status",
	}
	for _, operation := range operations {
		t.Run(operation, func(t *testing.T) {
			invoke := func(version int, instance ports.InstanceID, peer, arguments string) rpcResponse {
				t.Helper()
				doc, err := json.Marshal(rpcRequest{Version: version, Cluster: binding.Cluster, Node: binding.Node,
					Instance: instance, Operation: operation, Arguments: json.RawMessage(arguments)})
				if err != nil {
					t.Fatal(err)
				}
				req := httptest.NewRequest(http.MethodPost, "https://node.invalid"+NodeRPCPath, bytes.NewReader(doc))
				req.Header.Set("Authorization", "Bearer "+peer)
				req.Header.Set("Content-Type", "application/json")
				res := httptest.NewRecorder()
				h.ServeHTTP(res, req)
				var reply rpcResponse
				if err := json.Unmarshal(res.Body.Bytes(), &reply); err != nil {
					t.Fatalf("response %s: %v", res.Body, err)
				}
				if reply.Version != RPCVersion || reply.Cluster != binding.Cluster ||
					reply.Node != binding.Node || reply.Instance != binding.Instance {
					t.Fatalf("bad response binding: %+v", reply)
				}
				return reply
			}
			const malformed = `{"unexpected_fixture_field":true}`
			rejections := []struct {
				version  int
				instance ports.InstanceID
				peer     string
				want     ports.ErrorCode
			}{
				{RPCVersion, binding.Instance, "public-credential", ports.ErrNodeAuthRequired},
				{1, binding.Instance, h.ControllerToken, ports.ErrUnsupportedVersion},
				{RPCVersion, "retired", h.ControllerToken, ports.ErrNodeIdentityMismatch},
				// With valid authority the typed decoder must recognize the
				// operation and reject malformed arguments before its effect.
				{RPCVersion, binding.Instance, h.ControllerToken, ports.ErrUsage},
			}
			before := observations
			for _, tc := range rejections {
				reply := invoke(tc.version, tc.instance, tc.peer, malformed)
				if reply.OK || reply.Error == nil || reply.Error.Code != tc.want {
					t.Fatalf("got %+v, want %s", reply, tc.want)
				}
			}
			if observations != before {
				t.Fatal("a rejected request evaluated the health observation")
			}
			if operation == "health" {
				reply := invoke(RPCVersion, "", h.ControllerToken, "{}")
				var health ports.NodeObservation
				if err := json.Unmarshal(reply.Data, &health); err != nil || !reply.OK ||
					health.Binding != binding || !health.Ready || observations != before+1 {
					t.Fatalf("unexpected health result %s: %v", reply.Data, err)
				}
			}
		})
	}
}
