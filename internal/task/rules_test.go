package task

import (
	"context"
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

func TestInputSnapshotAndReplay(t *testing.T) {
	key := ports.RequestKey("synthetic-input")
	request := ports.InputAddRequest{
		Mutation: ports.Mutation{Key: &key, Target: ports.TaskTarget{TaskID: taskID}},
		Text:     "规则 <&>", Materials: []ports.MaterialRef{{Path: pointer("docs/fixture.md")}},
	}
	at := time.Unix(1700000000, 0)
	row, created, err := AppendInput(nil, request, "@local", ports.OriginCLI,
		"input-00000000000000000000000000000001", at, nil, nil)
	expectedPayload := `{"materials":[{"path":"docs/fixture.md"}],"text":"规则 <&>"}`
	if err != nil || !created || row.Digest != contract.SHA256([]byte(expectedPayload)) || row.Bytes != len(expectedPayload) {
		t.Fatalf("input row = %#v, %v, %v", row, created, err)
	}
	replay, created, err := AppendInput([]ports.InputRecord{row}, request, "@local", ports.OriginCLI,
		"", time.Time{}, contract.Error(ports.ErrInputTaskCompleted, nil), nil)
	if err != nil || created || replay.ID != row.ID || !replay.At.Equal(at) {
		t.Fatalf("input replay = %#v, %v, %v", replay, created, err)
	}
	changed := request
	changed.Text = "changed"
	_, _, err = AppendInput([]ports.InputRecord{row}, changed, "@local", ports.OriginCLI,
		"", time.Time{}, nil, nil)
	if err == nil || contract.PublicError(err).Code != ports.ErrRequestConflict {
		t.Fatalf("input conflict = %v", err)
	}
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
	progress := InputProgress(1, &zero, &zero, pointer(ports.Revision(1)), nil, &zero)
	if !progress.Pending || *progress.Covered != 0 {
		t.Fatalf("native acknowledgement counted as coverage: %#v", progress)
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
	digest, _ := contract.ProductChecksDigest([]string{"receipt"})
	product := ports.Product{ID: productID, Base: base, ChecksSHA256: digest,
		Run: ports.RunBinding{Task: ports.TaskBinding{ID: taskID}, RunID: runID, Attempt: attempt}}
	set := ports.CheckSet{Passed: true, Receipts: facts.Checks}
	if err := ValidateHostCheckSet(criteria, set, facts, product); err != nil {
		t.Fatal(err)
	}
	failedBatch := set
	failedBatch.Failure = pointer(ports.ErrProductChanged)
	if err := ValidateHostCheckSet(criteria, failedBatch, facts, product); err == nil {
		t.Fatal("batch failure accepted for publication despite passing command receipts")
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
	if err := ValidateHostCheckSet(criteria, set, facts, product); err == nil {
		t.Fatal("superseded receipt accepted for publication")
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

func TestUnknownAndOwnershipFences(t *testing.T) {
	current := ports.RunBinding{Task: ports.TaskBinding{ID: taskID, Generation: pointer(ports.Generation(1))},
		RunID: runID, Owner: "fixture", OwnerEpoch: pointer(ports.Epoch(2))}
	incoming := current
	incoming.OwnerEpoch = pointer(ports.Epoch(1))
	if err := VerifyRunOwner(current, incoming, false); err == nil || contract.PublicError(err).Code != ports.ErrLeaseLost {
		t.Fatalf("old owner epoch error = %v", err)
	}
	if err := VerifyRunOwner(current, current, true); err == nil || contract.PublicError(err).Code != ports.ErrStopped {
		t.Fatalf("STOP error = %v", err)
	}
	if EffectCanIssue(ports.EffectUnknown) || EffectCanIssue(ports.EffectApplied) ||
		!EffectCanIssue(ports.EffectNotIssued) || !HoldsChildSlot("unknown") {
		t.Fatal("unknown effect or reservation lost its fence")
	}
	if got := IdleBlocker(IdleFacts{InputUnknown: true}); got != ports.ErrInputDeliveryUnknown {
		t.Fatalf("unknown input did not block admission: %s", got)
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
	explained = Explain(facts).FilterActions(func(a ports.ActionHint) bool { return a.Operation == ports.OpEvidence })
	if explained.State != "unknown" || explained.Verified || len(explained.NextActions) != 1 {
		t.Fatalf("filtered stale explanation = %#v", explained)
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
	child.Input = InputProgress(1, pointer(ports.Revision(1)), nil, nil, nil, pointer(ports.Revision(0)))
	deps["upstream"] = DependencyFact{Child: child, ObservedCurrent: true}
	rows, allowed = DependencyGate(def, deps, false)
	if allowed || rows[0].Reason != "input_uncovered" {
		t.Fatalf("uncovered input dependency = %#v, %v", rows, allowed)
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
	rows.events = []ports.Event{{Ref: ports.EventRef{TaskID: "task-00000000000000000000000000000002", ID: 101}}}
	if _, err = ReadTrace(context.Background(), rows, taskID, nil, nil); err == nil {
		t.Fatal("cross-task trace row accepted")
	}
}
