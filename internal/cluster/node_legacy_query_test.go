package cluster

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
)

func TestLegacyWorkflowQueryPhaseAndErrorsMatchFrozenPython(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ATO_HOME", home)
	t.Setenv("CODEX_HOME", filepath.Join(home, "codex"))
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "compat", "integration", "node-v1-closure.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Query map[string]map[string]any `json:"workflow_query"`
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	id := ports.TaskID("task-00000000000000000000000000000001")
	gen := ports.Generation(0)
	binding := ports.TaskBinding{ID: id, Generation: &gen}
	ex := ports.ChildExecution{Child: ports.ChildSnapshot{Task: binding}, Frozen: ports.FrozenSpec{Reviewer: &ports.ReviewerConfig{}}}
	previous := ports.RunID("run-00000000000000000000000000000008")
	code := ports.ErrInputDeliveryUnknown
	observedAt := time.Unix(12, 0)
	for _, tc := range []struct {
		name, report string
		phase        ports.RunState
		state        ports.TaskState
		stop         bool
		obs          ports.WorkflowRunObservation
	}{
		{name: "launching", phase: ports.RunLaunching, report: "unknown", obs: ports.WorkflowRunObservation{LaunchPending: true}},
		{name: "vanished", phase: ports.RunRunning, report: "unknown"},
		{name: "cleanup", phase: ports.RunSettled, report: "unknown", obs: ports.WorkflowRunObservation{ChildCleanupPending: true}},
		{name: "input_unknown", phase: ports.RunSettled, report: "unknown", obs: ports.WorkflowRunObservation{Input: map[string]any{"acknowledgement_unknown": true}}},
		{name: "waiting", phase: ports.RunSettled, report: "waiting_input", state: "waiting_input"},
		{name: "stopped", phase: ports.RunSettled, report: "blocked", state: "stopped", stop: true},
		{name: "verified", phase: ports.RunSettled, report: "verified", state: "completed"},
		{name: "live", phase: ports.RunRunning, report: "unknown", obs: ports.WorkflowRunObservation{
			ExecutorLive: true, Owner: &ports.RuntimeInstance{ObservedAt: &observedAt,
				Declaration: ports.RuntimeDeclaration{Policy: ports.ObserverOnly, Schema: ports.LocalSchemaVersion, Handover: ports.RuntimeHandoverVersion},
				Process:     &ports.ProcessIdentity{PID: 999, Birth: "private-birth"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := ports.RunRecord{Binding: ports.RunBinding{Task: binding, RunID: previous}, State: tc.phase, Stop: tc.stop, Reason: &code}
			status := ports.StatusView{Task: ports.TaskSummary{Task: binding, State: tc.state}, Run: &run, LegacyWorkflow: &tc.obs,
				Document: json.RawMessage(`{"run_history":[{"run_id":"run-00000000000000000000000000000008","kind":"initial","phase":"settled","created_at":10,"timeout_seconds":60,"timeout_source":"spec"}]}`)}
			report := ports.ChildReport{State: tc.report, Product: &ports.Product{ID: "product-fixture"}}
			var pending []map[string]any
			if tc.state == "waiting_input" {
				pending = []map[string]any{{"request_id": "request-00000000000000000000000000000022"}}
			}
			bits, err := json.Marshal(legacyWorkflowReport(ex, report, status, pending, 15))
			if err != nil {
				t.Fatal(err)
			}
			var wire map[string]any
			if err := json.Unmarshal(bits, &wire); err != nil {
				t.Fatal(err)
			}
			for k, value := range fixture.Query[tc.name] {
				if actual, ok := wire[k]; !ok || !reflect.DeepEqual(actual, value) {
					t.Fatalf("%s = %+v, want %+v (%s)", k, actual, value, bits)
				}
			}
			if wire["elapsed_seconds"] != float64(5) || wire["timeout_source"] != "spec" {
				t.Fatalf("clock/timeout evidence: %s", bits)
			}
			if tc.name == "live" && (wire["state"] != "running" || wire["handover"] != "compatible" || strings.Contains(string(bits), "private-birth")) {
				t.Fatalf("runtime ownership was not safely projected: %s", bits)
			}
		})
	}
}

func TestLegacyWorkflowDiffDiagnosticsAndRedaction(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ATO_HOME", home)
	t.Setenv("CODEX_HOME", filepath.Join(home, "codex"))
	t.Setenv("ATO_SERVER_TOKEN_FIXTURE", "fixture-private-token")
	frozen, err := os.ReadFile(filepath.Join("..", "..", "testdata", "compat", "integration", "node-v1-closure.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Diff map[string]map[string]any `json:"workflow_diff"`
	}
	if err := json.Unmarshal(frozen, &fixture); err != nil {
		t.Fatal(err)
	}
	id := ports.TaskID("task-00000000000000000000000000000001")
	for name, stat := range map[string]bool{"stat": true, "full": false} {
		view := ports.DiffView{LegacyBranch: "ato/" + string(id), LegacyWorktreeState: "removed", Truncated: !stat,
			Patch: []byte("+synthetic\n")}
		wire := presentation.LegacyWorkflowDiff(view, id, stat)
		for key, expected := range fixture.Diff[name] {
			if got := wire[key]; !reflect.DeepEqual(got, expected) {
				t.Fatalf("%s %s = %+v, want %+v", name, key, got, expected)
			}
		}
	}
	raw, err := contract.Encode(map[string]any{"branch": "ato/member", "worktree_state": "removed", "patch_truncated": true,
		"patch": "+Bearer fixture-private-token " + home + "/checkout"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := publicLegacyWorkflowDocument(raw, ports.Repository{Root: home})
	if err != nil || strings.Contains(string(got), "fixture-private-token") || strings.Contains(string(got), home) ||
		!strings.Contains(string(got), `"patch_truncated":true`) || !strings.Contains(string(got), `"worktree_state":"removed"`) {
		t.Fatalf("unexpected diagnostic projection: %s %v", got, err)
	}
}
