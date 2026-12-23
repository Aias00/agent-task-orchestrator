package task

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

const taskID = ports.TaskID("task-00000000000000000000000000000001")
const runID = ports.RunID("run-00000000000000000000000000000001")
const base = ports.GitOID("0000000000000000000000000000000000000001")
const productID = ports.ProductID("product-0000000000000000000000000000000000000000000000000000000000000001")

func pointer[T any](v T) *T { return &v }

func TestExplainRecoveryAfterStop(t *testing.T) {
	for _, tc := range []struct {
		state ports.TaskState
		stop  bool
		want  bool
	}{
		{"stop_requested", false, true},
		{"unknown", true, true},
		{"completed", false, false},
		{"stopped", true, false},
	} {
		t.Run(string(tc.state), func(t *testing.T) {
			got := Explain(StatusFacts{Task: ports.TaskSummary{State: tc.state}, Stop: tc.stop,
				ReportedState: "unknown", Recoverable: true, RunID: pointer(runID)})
			if slices.Contains(got.ActionNames, "recover") != tc.want {
				t.Fatalf("actions = %v, want recovery %t", got.ActionNames, tc.want)
			}
			if tc.want && got.Reason != "STOP_REQUESTED" {
				t.Fatalf("reason = %s", got.Reason)
			}
		})
	}
}

func TestUnknownActionStateIgnoresHistoricalTerminalReason(t *testing.T) {
	reason := pointer(ports.ErrExecutionUnknown)
	for _, state := range []string{"completed", "stopped"} {
		if UnknownActionState(state, reason) {
			t.Fatalf("historical reason made %s actionable", state)
		}
	}
	if !UnknownActionState("blocked", reason) {
		t.Fatal("live reconciliation disappeared")
	}
}

func TestInputSnapshotAndReplay(t *testing.T) {
	path := "docs/fixture.md"
	row := ports.InputRecord{ID: "input-00000000000000000000000000000001", TaskID: taskID, Revision: 1,
		Actor: "@local", Origin: ports.OriginCLI, Key: "synthetic-input", At: time.Unix(1700000000, 0), Text: "规则 <&>",
		Materials: []ports.MaterialRef{{Path: &path}}}
	payload, err := InputPayload(ports.InputAddRequest{Text: row.Text, Materials: row.Materials}, nil)
	if err != nil {
		t.Fatal(err)
	}
	row.Digest, row.Bytes = contract.SHA256(payload), len(payload)
	doc, err := InputRecordDocument(row)
	if err != nil || !strings.Contains(string(doc), `"created_at":1700000000.0`) {
		t.Fatalf("input record = %s, %v", doc, err)
	}
	docs := []ports.JSONDocument{doc}
	zero := ports.Revision(0)
	first, err := FreezeInputDocuments(taskID, docs, &zero)
	if err != nil || first.Revision != 0 || first.Digest != contract.SHA256([]byte("[]")) {
		t.Fatalf("zero snapshot = %#v, %v", first, err)
	}
	second, err := FreezeInputDocuments(taskID, docs, nil)
	if err != nil || second.Revision != 1 || len(second.Records) != 1 ||
		second.Digest != contract.SHA256(append(append([]byte{'['}, doc...), ']')) {
		t.Fatalf("selected snapshot = %#v, %v", second, err)
	}
}

func TestEvidenceAndHostCheckBinding(t *testing.T) {
	attempt := ports.Attempt(2)
	criteria := []ports.Criterion{{ID: "check", Kind: ports.CommandCriterion}, {ID: "manual", Kind: ports.ManualCriterion}}
	binding := ports.ProofBinding{TaskID: taskID, RunID: pointer(runID), Attempt: &attempt, ProductID: pointer(productID), Base: pointer(base)}
	check := ports.CheckReceipt{Criterion: "check", State: "passed", Proof: ports.ProofRef{Binding: binding,
		Source: ports.ProofHostCheck, RowID: pointer(int64(7)), ReceiptID: "receipt"}}
	facts := CriterionFacts{TaskID: taskID, RunID: pointer(runID), Attempt: &attempt, ProductID: pointer(productID), Base: base,
		Checks: []ports.CheckReceipt{check}}
	proof := CriterionEvidence(criteria, facts)
	if proof[0].State != "passed" || proof[0].Reason != nil || proof[0].Source == nil ||
		proof[1].State != "pending" || proof[1].Source != nil {
		t.Fatalf("evidence = %#v", proof)
	}
	legacyFailure := check
	legacyFailure.State = "failed"
	legacyFailure.RawDiagnostic = ports.JSONDocument(`{"code": "PROCESS_ERROR"}`)
	failedFacts := facts
	failedFacts.Checks = []ports.CheckReceipt{legacyFailure}
	failedProof := CriterionEvidence(criteria, failedFacts)[0]
	if failedProof.State != "failed" || failedProof.Source == nil || failedProof.Source.ReceiptID != check.Proof.ReceiptID ||
		failedFacts.Checks[0].Invocations != nil || failedFacts.Checks[0].Diagnostic != nil ||
		string(failedFacts.Checks[0].RawDiagnostic) != `{"code": "PROCESS_ERROR"}` {
		t.Fatalf("legacy evidence = %#v, receipt = %#v", failedProof, failedFacts.Checks[0])
	}
	facts.Checks[0].Superseded = true
	proof = CriterionEvidence(criteria, facts)
	if proof[0].State != "pending" || proof[0].Reason == nil || *proof[0].Reason != "superseded_check" {
		t.Fatalf("superseded receipt = %#v", proof[0])
	}
}

func TestStandaloneProductGateRequiresCurrentProof(t *testing.T) {
	approve := ports.ProofRef{Source: ports.ProofHuman, Binding: ports.ProofBinding{
		RunID: pointer(runID), ProductID: pointer(productID),
	}}
	view := ports.StatusView{
		Task: ports.TaskSummary{State: "completed"},
		Run:  &ports.RunRecord{Binding: ports.RunBinding{RunID: runID}, State: ports.RunSettled},
		Criteria: []ports.CriterionEvidence{{
			Criterion: ports.Criterion{Kind: ports.ManualCriterion}, State: "passed", Source: &approve,
		}},
	}
	document, err := contract.Encode(map[string]any{"product": map[string]any{"run_id": runID, "product_id": productID}})
	if err != nil {
		t.Fatal(err)
	}
	view.Document = document
	if got := StandaloneProductGate(view, runID, productID); got != "passed" {
		t.Fatalf("current manual proof: %s", got)
	}
	approve.Binding.RunID = pointer(ports.RunID("run-00000000000000000000000000000002"))
	if got := StandaloneProductGate(view, runID, productID); got != "awaiting_acceptance" {
		t.Fatalf("prior manual proof: %s", got)
	}
	view.Run.Stop = true
	if got := StandaloneProductGate(view, runID, productID); got != "completed" {
		t.Fatalf("stopped run was promoted: %s", got)
	}
}

func TestExplanationAndDependencyShareBoundFacts(t *testing.T) {
	resolve := ports.TaskSummary{Task: ports.TaskBinding{ID: taskID, Kind: ports.ChildTask}, State: "integration_conflict"}
	facts := StatusFacts{Task: resolve, ReportedState: "idle", Current: true}
	explained := Explain(facts)
	if explained.Phase != "integration" || !explained.Verified || len(explained.NextActions) != 2 ||
		explained.NextActions[1].Operation != ports.OpResolve {
		t.Fatalf("explanation = %#v", explained)
	}
	facts.Current = false
	explained = Explain(facts)
	if explained.State != "unknown" || explained.Verified {
		t.Fatalf("stale explanation = %#v", explained)
	}
	child := ports.ChildSnapshot{Task: ports.TaskBinding{ID: taskID}, Generation: 1, State: "passed", RunID: pointer(runID),
		Artifact: &ports.DependencyProduct{ChildName: "upstream", TaskID: taskID, RunID: runID, Generation: 1,
			ProductID: productID, Commit: base, Tree: base}}
	deps := map[string]DependencyFact{"upstream": {Child: child, ObservedCurrent: false}}
	def := ports.ChildDefinition{DependsOn: []string{"upstream"}}
	rows, allowed := DependencyGate(def, deps, false)
	if allowed || len(rows) != 1 || rows[0].Reason != "dependency_unobserved" {
		t.Fatalf("unobserved dependency = %#v, %v", rows, allowed)
	}
	deps["upstream"] = DependencyFact{Child: child, ObservedCurrent: true}
	rows, allowed = DependencyGate(def, deps, false)
	if !allowed || rows[0].Reason != "" {
		t.Fatalf("witnessed dependency = %#v, %v", rows, allowed)
	}
	child.Input = ports.InputProgress{Stored: 1, Covered: pointer(ports.Revision(0)), Pending: true}
	deps["upstream"] = DependencyFact{Child: child, ObservedCurrent: true}
	rows, allowed = DependencyGate(def, deps, false)
	if allowed || rows[0].Reason != "input_uncovered" {
		t.Fatalf("uncovered input dependency = %#v, %v", rows, allowed)
	}
}

func TestStoppedTaskDoesNotReenterUnknownRecovery(t *testing.T) {
	facts := StatusFacts{
		Task:          ports.TaskSummary{Task: ports.TaskBinding{ID: taskID}, State: "stopped"},
		RunID:         pointer(runID),
		ReportedState: "unknown",
		Current:       false,
		Recoverable:   true,
	}
	got := Explain(facts)
	if got.Phase != "stopped" || got.Reason != "STOPPED" || got.Responsible != "operator" || len(got.NextActions) != 0 {
		t.Fatalf("stopped explanation reopened recovery: %+v", got)
	}
}

type traceRows struct {
	ports.TaskRows
	events []ports.Event
	cursor *ports.EventID
	limit  int
}

func (rows *traceRows) Events(_ context.Context, _ ports.TaskID, cursor *ports.EventID, limit int) ([]ports.Event, error) {
	rows.cursor, rows.limit = cursor, limit
	return rows.events, nil
}

func TestTraceUsesScopedEventCursor(t *testing.T) {
	events := []ports.Event{
		{Ref: ports.EventRef{TaskID: taskID, ID: 101}},
		{Ref: ports.EventRef{TaskID: taskID, ID: 367}},
		{Ref: ports.EventRef{TaskID: taskID, ID: 539}},
	}
	rows := &traceRows{events: events}
	page, err := ReadTrace(context.Background(), rows, taskID, pointer(ports.EventID(100)), pointer(2))
	if err != nil || rows.cursor == nil || *rows.cursor != 100 || rows.limit != 3 || len(page.Events) != 2 ||
		!page.Paginated || !page.HasMore || page.NextCursor == nil || *page.NextCursor != 367 {
		t.Fatalf("trace page = %#v, %v", page, err)
	}
	legacy, err := ReadTrace(context.Background(), rows, taskID, nil, nil)
	if err != nil || rows.cursor != nil || rows.limit != 200 || legacy.Paginated || legacy.NextCursor != nil {
		t.Fatalf("legacy trace = %#v, %v", legacy, err)
	}
}
