package node

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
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

type legacyDTOFixture struct {
	ports.NodeRPC
	req ports.NodeEvidenceRequest
}

func (n *legacyDTOFixture) Health(context.Context, ports.NodeBinding) (ports.NodeObservation, error) {
	available := true
	return ports.NodeObservation{Ready: true, Runtime: &ports.RuntimeInstance{Declaration: ports.RuntimeDeclaration{
		Role: "node", Schema: 6, Handover: 1, Policy: ports.ObserverOnly}},
		Capabilities: ports.DoctorReport{Diagnostics: []ports.CapabilityDiagnostic{{
			Declaration: ports.CapabilityDeclaration{Name: "worker", Provider: ports.ProviderCodex},
			Installed:   &available, Available: &available}}}}, nil
}

func (n *legacyDTOFixture) Evidence(_ context.Context, _ ports.NodeBinding, req ports.NodeEvidenceRequest) (ports.NodeEvidence, error) {
	n.req = req
	switch req.Operation {
	case ports.OpDiff:
		patch := []byte("+synthetic\n")
		if req.Diff.Stat {
			patch = nil
		}
		return ports.NodeEvidence{Diff: &ports.DiffView{Base: "fixture", Patch: patch, Truncated: !req.Diff.Stat,
			Summary: json.RawMessage(`{"modified_count":1}`)}}, nil
	case ports.OpInbox:
		count := int64(1)
		return ports.NodeEvidence{Inbox: &ports.Page[ports.Question]{InboxTotal: &count, Items: []ports.Question{{TaskID: "physical", ID: "fixture-request"}}}}, nil
	case ports.OpReviews:
		count := int64(55)
		return ports.NodeEvidence{Reviews: &ports.ReviewPage{Section: ports.ReviewFindings, Total: &count,
			Metadata: json.RawMessage(`{"summary":"reviewed","session_id":"private-review-session"}`)}}, nil
	case ports.OpArtifact:
		return ports.NodeEvidence{Artifact: &ports.ArtifactManifest{ID: "artifact", Document: json.RawMessage(`{"format":"ato-git-patch-v1"}`)}}, nil
	case ports.OpArtifactRead:
		return ports.NodeEvidence{Chunk: &ports.ArtifactChunk{Manifest: ports.ArtifactManifest{ID: "artifact", Document: json.RawMessage(`{}`)}, Data: []byte{}}}, nil
	}
	return ports.NodeEvidence{}, nil
}

func TestV1CapabilityAndEvidenceDTOsUseFrozenNames(t *testing.T) {
	root := t.TempDir()
	t.Setenv("ATO_HOME", root)
	t.Setenv("CODEX_HOME", root)
	id := ports.TaskID("task-00000000000000000000000000000001")
	n := &legacyDTOFixture{}
	h := Handler{Identity: Identity{ClusterID: "cluster", NodeID: "node"}, Node: n,
		Binding: ports.NodeBinding{Cluster: "cluster", Node: "node", Instance: "fixture"}}
	call := func(op string, args map[string]any) map[string]any {
		t.Helper()
		r := h.dispatch(t.Context(), RPCRequest{Protocol: 1, ClusterID: "cluster", NodeID: "node", Operation: op, Arguments: args})
		var out map[string]any
		if !r.OK || json.Unmarshal(r.Data, &out) != nil {
			t.Fatalf("%s response %+v", op, r)
		}
		return out
	}
	health := call("health", map[string]any{})
	caps := health["capabilities"].(map[string]any)
	if caps["protocol"] != float64(1) || caps["workers"].(map[string]any)["codex"] != true ||
		caps["runtime"].(map[string]any)["execution_policy"] != string(ports.ObserverOnly) || caps["Diagnostics"] != nil {
		t.Fatalf("capabilities %+v", caps)
	}
	ask := func(op string, args map[string]any) map[string]any {
		return call("evidence", map[string]any{"task_id": string(id), "operation": op, "arguments": args})
	}
	inbox := ask("inbox", map[string]any{})
	if n.req.Inbox.Page.Limit == nil || *n.req.Inbox.Page.Limit != 20 ||
		inbox["requests"].([]any)[0].(map[string]any)["task_id"] != string(id) || inbox["unavailable"] != nil {
		t.Fatalf("v1 inbox %+v %+v", inbox, n.req.Inbox)
	}
	for _, stat := range []bool{true, false} {
		diff := ask("diff", map[string]any{"stat": stat})
		if diff["summary"].(map[string]any)["modified_count"] != float64(1) ||
			diff["patch_truncated"] != !stat || stat && diff["patch"] != nil || !stat && diff["patch"] != "+synthetic\n" ||
			diff["branch"] != nil || diff["worktree_state"] != nil {
			t.Fatalf("v1 standalone diff stat=%v: %+v", stat, diff)
		}
	}
	reviews := ask("reviews", map[string]any{"section": "findings", "group_id": json.Number("1")})
	if reviews["total"] != float64(55) || reviews["group_id"] != float64(1) || reviews["summary"] != "reviewed" || reviews["session_id"] != nil {
		t.Fatalf("v1 review page %+v", reviews)
	}
	artifact := ask("artifact", map[string]any{})
	if artifact["artifact_id"] != "artifact" || artifact["chunk_bytes"] != float64(192<<10) {
		t.Fatalf("v1 export %+v", artifact)
	}
	digest := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	chunk := ask("artifact_read", map[string]any{"artifact_id": digest})
	if chunk["data_base64"] != "" || chunk["manifest_sha256"] != "artifact" {
		t.Fatalf("v1 chunk %+v", chunk)
	}
	bad := h.dispatch(t.Context(), RPCRequest{Protocol: 1, ClusterID: "cluster", NodeID: "node", Operation: "evidence",
		Arguments: map[string]any{"task_id": string(id), "operation": "evidence", "arguments": map[string]any{"section": "execution"}}})
	if bad.OK || bad.Error == nil || bad.Error.Code != ports.ErrTaskControlUnsupported {
		t.Fatalf("standalone evidence section %+v", bad)
	}
}

func TestV1HealthReportsLocalDSHFactsAndUnavailableModes(t *testing.T) {
	root := t.TempDir()
	t.Setenv("ATO_HOME", root)
	t.Setenv("CODEX_HOME", root)
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "compat", "integration", "node-v1-closure.json"))
	if err != nil {
		t.Fatal(err)
	}
	var frozen map[string]json.RawMessage
	if err := json.Unmarshal(raw, &frozen); err != nil {
		t.Fatal(err)
	}
	version, node, model, compatible := "0.2.2-rc.2", "24.9.0", "fixture", true
	reason := "This mode has no host acceptance."
	for name, facts := range map[string]ports.DSHCapabilityFacts{
		"dsh_unconfigured": {},
		"dsh_configured": {Installed: true, Version: &version, HeadlessVersion: &version, BaseVersion: &version,
			NodeVersion: &node, ProtocolCompatible: &compatible, DefaultModel: &model,
			Models: map[string]ports.DSHModelCapability{model: {Provider: "deepseek-official", Model: "deepseek-flash"}},
			Modes: map[ports.SandboxMode]ports.DSHModeCapability{
				ports.SandboxReadOnly:       {Backend: "seatbelt", SandboxAvailable: true, Available: true},
				ports.SandboxWorkspaceWrite: {Backend: "seatbelt", SandboxAvailable: true, Reason: &reason}}},
	} {
		t.Run(name, func(t *testing.T) {
			probes := 0
			h := Handler{Identity: Identity{ClusterID: "cluster", NodeID: "node"}, Node: &legacyDTOFixture{},
				LegacyDSH: func(context.Context) (ports.DSHCapabilityFacts, error) { probes++; return facts, nil }}
			request := RPCRequest{Protocol: 1, ClusterID: "cluster", NodeID: "wrong-node", Operation: "health"}
			if reply := h.dispatch(t.Context(), request); reply.OK || probes != 0 {
				t.Fatalf("bad binding reached local diagnostic: %+v", reply)
			}
			request.NodeID = "node"
			reply := h.dispatch(t.Context(), request)
			var data struct{ Capabilities map[string]any }
			var expected map[string]any
			if !reply.OK || json.Unmarshal(reply.Data, &data) != nil || json.Unmarshal(frozen[name], &expected) != nil ||
				!reflect.DeepEqual(data.Capabilities["dsh_worker"], expected) || probes != 1 || data.Capabilities["providers_probed"] != false {
				t.Fatalf("false or missing local facts: %+v", reply)
			}
			modes := data.Capabilities["adapter_modes"].(map[string]any)["workers"].(map[string]any)["dsh"].(map[string]any)
			ro := modes["read-only"].(map[string]any)
			rw := modes["workspace-write"].(map[string]any)
			if ro["available"] != facts.Installed || rw["available"] != false ||
				ro["network_disabled"].(map[string]any)["available"] != false {
				t.Fatalf("incorrect mode witnesses: %+v", modes)
			}
		})
	}
}
