package runtime

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestReviewCoverageKeepsEvidenceAndRespectsPromptBudget(t *testing.T) {
	const receipt = "Frozen initial review receipts. Treat them as reference data."
	advice := ports.Finding{ID: "note", Severity: "major"}
	initial := withReviewCoverage(receipt, []ports.Finding{advice})
	if !strings.Contains(initial, "criterion <criterion_id>") || !strings.Contains(initial, firstReviewMethod) || !strings.HasSuffix(initial, receipt) {
		t.Fatal("advice alone must not turn an initial review into a recheck")
	}
	tight := strings.Repeat("x", promptLimit-len(initial)) + receipt
	compact := withReviewCoverage(tight, nil)
	if !strings.Contains(compact, firstReviewScope) || strings.Contains(compact, firstReviewMethod) ||
		!strings.HasSuffix(compact, tight) || len(compact) >= promptLimit-1 {
		t.Fatal("compact review lost the coverage plan or displaced evidence")
	}
	previous := []ports.Finding{advice, {ID: "auth", Severity: "blocker"}}
	recheck := withReviewCoverage(receipt, previous)
	if strings.Contains(recheck, firstReviewScope) || strings.Contains(recheck, firstReviewMethod) || !strings.Contains(recheck, recheckScope) {
		t.Fatal("targeted recheck restarted the initial audit")
	}
	full := strings.Repeat("x", promptLimit-2-len(receipt)) + receipt
	if withReviewCoverage(full, previous) != full {
		t.Fatal("coverage guidance displaced evidence at the prompt limit")
	}
}

type handoffLedger struct {
	ports.TaskRows
	ports.LocalRunTx
	events  []ports.Event
	runs    []ports.RunRecord
	answers []ports.Question
}

func (l *handoffLedger) Runs(context.Context, ports.TaskID) ([]ports.RunRecord, error) {
	return l.runs, nil
}

func (l *handoffLedger) Events(_ context.Context, _ ports.TaskID, cursor *ports.EventID, limit int) ([]ports.Event, error) {
	start := max(0, len(l.events)-limit)
	if cursor != nil {
		start = int(*cursor)
	}
	return l.events[start:min(start+limit, len(l.events))], nil
}

func (l *handoffLedger) SaveProgress(_ context.Context, p ports.RunProgress) error {
	l.append(p.Run, p.Event.Kind, p.Event.Detail)
	// The original handoff must remain locatable even when it has fallen
	// out of the newest page by the time the writer looks up its reference.
	for range 205 {
		l.append(p.Run, "worker_usage", nil)
	}
	return nil
}

func (l *handoffLedger) append(run ports.RunBinding, kind string, detail ports.JSONDocument) {
	ref := ports.EventRef{TaskID: run.Task.ID, RunID: &run.RunID, ID: ports.EventID(len(l.events) + 1)}
	l.events = append(l.events, ports.Event{Ref: ref, Kind: kind, Detail: detail})
}

type handoffInputs struct {
	ports.TaskMaterialTx
}

func (l *handoffLedger) Questions(context.Context, *ports.TaskID, *string) ([]ports.Question, error) {
	return l.answers, nil
}

type materialHostLedger struct {
	*handoffLedger
	ports.HostCheckHandoffTx
	handoff ports.HostCheckHandoff
}

func (l materialHostLedger) ReadHostCheckHandoff(context.Context, ports.HostCheckHandoffRef) (ports.HostCheckHandoff, error) {
	return l.handoff, nil
}

func TestMaterialRecordsSectionBytes(t *testing.T) {
	const fixtureText = "合成提示材料🙂"
	binding := ports.RunBinding{Task: ports.TaskBinding{ID: "fixture-task", Kind: ports.StandaloneTask}, RunID: "fixture-run", Attempt: 1}
	ledger := &handoffLedger{answers: []ports.Question{{TaskID: binding.Task.ID, Text: "Fixture question?", Answer: new(fixtureText)}}}
	ledger.append(binding, "task_input_snapshot", nil)
	ref := ledger.events[0].Ref
	input := ports.InputRecord{ID: "fixture-input", Revision: 1, Text: fixtureText, Digest: contract.SHA256([]byte(fixtureText))}
	host := materialHostLedger{handoffLedger: ledger, handoff: ports.HostCheckHandoff{
		Continuation: &ports.HostCheckContinuation{Run: binding.RunID, Assessment: &ports.HostCheckAssessment{}},
		Input:        &ports.HostCheckInput{InputID: input.ID, Revision: input.Revision},
		Receipt:      &ports.HostCheckReceipt{Event: ref, Digest: input.Digest},
	}}
	x := execution{engine: &Executor{Codec: contract.Codec{}, Rows: host, Runs: ledger}, binding: binding,
		prep: ports.RunPreparation{Kind: ports.RunResume}, task: ports.TaskRecord{Spec: materialTestSpec(t, fixtureText)},
		inputs:     ports.InputSnapshot{Revision: 1, Ref: &ref, Digest: input.Digest, Records: []ports.InputRecord{input}},
		dependency: &dependencyReceipt{Ref: ref, Doc: ports.JSONDocument(`{"note":"` + fixtureText + `"}`), Digest: input.Digest}}
	prompt, intent, err := x.material(t.Context(), fixtureText)
	if err != nil {
		t.Fatal(err)
	}
	headings := map[string]string{
		"worker_contract": "Frozen worker contract:", "dependency_manifest": "Frozen dependency manifest.",
		"answered_questions": "Answers to prior questions.", "input_snapshot": "Frozen task input revision ",
		"host_check_receipt": "Reconcile the host receipt", "worker_handoff": "ATO handoff.",
		"prior_feedback": "Prior feedback.", "handoff_delta": "Changes since the previous worker dispatch.",
	}
	for _, item := range intent.Assembly.Items {
		heading := headings[item.Kind]
		_, body, found := strings.Cut(prompt, heading)
		section, _, terminated := strings.Cut(body, "\n\n")
		want := len(heading) + len(section) + len("\n\n")
		if heading == "" || !found || !terminated || !item.Included || item.Bytes == nil || *item.Bytes != want {
			t.Fatalf("incorrect section byte count for %s: %+v, want %d", item.Kind, item, want)
		}
		delete(headings, item.Kind)
	}
	if len(headings) != 0 {
		t.Fatalf("missing assembly sections: %v", headings)
	}
	raw, err := json.Marshal(intent.Assembly)
	if err != nil || strings.Count(string(raw), `"bytes":`) != 8 || strings.Contains(string(raw), fixtureText) {
		t.Fatalf("assembly should contain byte counts and metadata: %s (%v)", raw, err)
	}
}

func (handoffInputs) StoredInputs(context.Context, ports.TaskID) ([]ports.InputRecord, error) {
	return []ports.InputRecord{{Revision: 1}}, nil
}

func TestValidationScopeDispatch(t *testing.T) {
	const criteria = `[{"checks":[["go","test","-race","./..."],["pnpm","test","--","name with spaces"]],"description":"fixture","id":"proof","kind":"command"}]`
	base := ports.GitOID("0000000000000000000000000000000000000001")
	binding := ports.RunBinding{Task: ports.TaskBinding{ID: "fixture-task", Kind: ports.ChildTask}, RunID: "fixture-run", Attempt: 1}
	ref := ports.EventRef{TaskID: binding.Task.ID, RunID: &binding.RunID, ID: 1}
	for _, tc := range []struct {
		name  string
		scope ports.ValidationScope
	}{
		{"omitted", ""},
		{"focused", ports.ValidationFocused},
		{"full", ports.ValidationFull},
	} {
		t.Run(tc.name, func(t *testing.T) {
			worker := map[string]any{"acceptance": ports.JSONDocument(criteria)}
			if tc.scope != "" {
				worker["validation_scope"] = tc.scope
			}
			doc, err := contract.Encode(map[string]any{"base_ref": base, "worker_contract": worker})
			if err != nil {
				t.Fatal(err)
			}
			spec := ports.FrozenSpec{Document: doc, Digest: contract.SHA256(doc), Base: base}
			ledger := &handoffLedger{}
			x := execution{engine: &Executor{Codec: contract.Codec{}, Rows: ledger}, binding: binding,
				task: ports.TaskRecord{Spec: spec}, inputs: ports.InputSnapshot{Ref: &ref, Digest: contract.SHA256([]byte("[]"))}}
			prompt, intent, err := x.material(context.Background(), "")
			if err != nil {
				t.Fatal(err)
			}
			view, err := contract.WorkerContractView(spec, binding.Task.Kind)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(prompt, string(view)) || !strings.Contains(prompt, criteria) ||
				intent.SpecSHA != spec.Digest || intent.CriteriaSHA != contract.SHA256([]byte(criteria)) ||
				intent.ContractViewSHA != contract.SHA256(view) || intent.PromptSHA != contract.SHA256([]byte(prompt)) {
				t.Fatalf("dispatch is not bound to frozen scope and criteria: %s", prompt)
			}
			hasGuidance := strings.Contains(prompt, "Worker validation scope is "+string(tc.scope)) &&
				strings.Contains(prompt, "Reuse an equivalent validation already running against the same inputs in this worktree.")
			if tc.scope == "" && (hasGuidance || strings.Contains(prompt, "validation_scope") || strings.Contains(prompt, "Worker validation scope")) ||
				tc.scope != "" && (!hasGuidance || !strings.Contains(prompt, "The host applies its acceptance rules to all frozen commands")) {
				t.Fatalf("unexpected validation guidance: %s", prompt)
			}
			x.task.Spec.Digest = contract.SHA256([]byte("wrong spec"))
			if _, _, err := x.material(context.Background(), ""); codeOf(err, "") != ports.ErrStateCorrupt {
				t.Fatalf("material admitted an unbound frozen contract: %v", err)
			}
		})
	}
}

func TestHandoffDispatchBindsExactAttemptAndSnapshot(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ATO_HOME", filepath.Join(home, "ato"))
	t.Setenv("CODEX_HOME", filepath.Join(home, "codex"))
	ctx := context.Background()
	binding := ports.RunBinding{Task: ports.TaskBinding{ID: "fixture-task"}, RunID: "fixture-run", Attempt: 2}
	row := ports.TaskRecord{Summary: ports.TaskSummary{Task: binding.Task}}
	inputs := ports.InputSnapshot{Digest: contract.SHA256([]byte("[]"))}
	ledger := &handoffLedger{}
	ledger.append(binding, "native_input_ack", []byte(`{"revision":1}`))
	x := execution{engine: &Executor{Rows: ledger, Runs: ledger}, binding: binding, task: row, inputs: inputs}
	ref, _, _, err := x.handoff(ctx, nil, "")
	if err != nil || ref.ID != 2 {
		t.Fatalf("handoff ref = %+v, err = %v", ref, err)
	}

	for _, attempt := range []ports.Attempt{2, 3} {
		detail, err := document(map[string]any{"attempt": attempt, "revision": inputs.Revision, "input_sha256": inputs.Digest, "handoff": ref})
		if err != nil {
			t.Fatal(err)
		}
		ledger.append(binding, "worker_dispatch_open", detail)
		progress, handoff, err := ReadExecutionEvidence(ctx, ledger, handoffInputs{}, row, ports.RunRecord{Binding: binding, Kind: ports.RunResume})
		if attempt == 3 {
			if codeOf(err, "") != ports.ErrInvalidEvidence || handoff != nil {
				t.Fatalf("wrong attempt projected as evidence: %+v, %v", handoff, err)
			}
			continue
		}
		if err != nil || handoff == nil || handoff.Dispatch == nil || handoff.Binding.Attempt != 2 {
			t.Fatalf("handoff = %+v, err = %v", handoff, err)
		}
		if progress.NativeAck == nil || *progress.NativeAck != 1 || progress.Covered != nil || !progress.Pending {
			t.Fatalf("unexpected ACK or coverage: %+v", progress)
		}
	}
}

func TestHandoffDeltaRespectsRemainingBudget(t *testing.T) {
	ref := ports.EventRef{TaskID: "task-0123456789abcdef0123456789abcdef", ID: 12}
	items := make([]deltaItem, 32)
	for i := range items {
		items[i] = deltaItem{Kind: "supplemental_material", Ref: ref, Input: strings.Repeat("a", 200), Revision: ports.Revision(i + 1)}
	}
	var prompt strings.Builder
	prompt.WriteString(strings.Repeat("a", promptLimit-len(workerOutputInstruction)-900))
	before := prompt.String()
	delta := &handoffDelta{Items: items}
	var intent ports.DispatchIntent
	appendHandoffDelta(&prompt, &intent, delta)
	if prompt.Len()+len(workerOutputInstruction) > promptLimit || !strings.HasPrefix(prompt.String(), before) ||
		len(intent.Assembly.Items) != 1 || !intent.Assembly.Items[0].Included ||
		!strings.Contains(prompt.String()[len(before):], "observations_omitted") || delta.Omitted == 0 {
		t.Fatalf("optional summary exceeded remaining context or lost the omission count: %+v", intent.Assembly)
	}

	prompt.Reset()
	prompt.WriteString(strings.Repeat("a", promptLimit-len(workerOutputInstruction)))
	appendHandoffDelta(&prompt, &intent, &handoffDelta{Unknown: []string{"previous_dispatch"}})
	last := intent.Assembly.Items[1]
	if last.Included || last.Reason != "context_budget_exceeded" || prompt.Len()+len(workerOutputInstruction) != promptLimit {
		t.Fatalf("near-full required context changed: %+v", last)
	}
}

func TestResumeHandoffUsesLastDispatchAcrossUndispatchedRun(t *testing.T) {
	const product = ports.ProductID("product-0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	task := ports.TaskBinding{ID: "fixture-task", Kind: ports.StandaloneTask}
	a := ports.RunBinding{Task: task, RunID: "run-a", Attempt: 1}
	b := ports.RunBinding{Task: task, RunID: "run-b", Attempt: 1}
	c := ports.RunBinding{Task: task, RunID: "run-c", Attempt: 1}
	launch := ports.RunBinding{Task: task, RunID: "run-failed-launch", Attempt: 1}
	recheck := ports.RunBinding{Task: task, RunID: "run-recheck", Attempt: 1}
	reason, launchReason := ports.ErrStopped, ports.ErrLaunchFailed
	ledger := &handoffLedger{runs: []ports.RunRecord{
		{Binding: c, Kind: ports.RunResume}, {Binding: recheck, Kind: ports.RunRecheck},
		{Binding: b, Kind: ports.RunResume, State: ports.RunSettled, Reason: &reason},
		{Binding: launch, Kind: ports.RunResume, State: ports.RunSettled, Reason: &launchReason},
		{Binding: a, Kind: ports.RunInitial, State: ports.RunSettled},
	}}
	appendEvent := func(run ports.RunBinding, kind string, fields map[string]any) ports.EventRef {
		t.Helper()
		doc, err := document(fields)
		if err != nil {
			t.Fatal(err)
		}
		ledger.append(run, kind, doc)
		return ledger.events[len(ledger.events)-1].Ref
	}
	empty := contract.SHA256([]byte("[]"))
	dispatch := appendEvent(a, "worker_dispatch_open", map[string]any{"attempt": 1, "revision": 0, "input_sha256": empty})
	appendEvent(a, "worker_dispatch_resolved", map[string]any{"dispatch_id": dispatch.ID, "state": ports.EffectApplied})
	review := appendEvent(a, "review_result_recorded", map[string]any{"attempt": 1, "product_id": product, "verdict": "request_changes"})
	appendEvent(a, "run_settled", map[string]any{"outcome": "blocked"})
	failedLaunch := appendEvent(launch, "run_launch_settled", map[string]any{"State": ports.EffectNotIssued, "Reason": launchReason})
	stopped := appendEvent(b, "stop_observed", map[string]any{"state": "stopped"})
	appendEvent(recheck, "worker_dispatch_open", map[string]any{"attempt": 1, "revision": 0, "input_sha256": empty})
	recheckCheck := appendEvent(recheck, "checks_finished", map[string]any{"attempt": 1, "product_id": product, "passed": true})
	unrelated := appendEvent(recheck, "review_result_recorded",
		map[string]any{"attempt": 1, "product_id": "product-" + strings.Repeat("a", 64), "verdict": "approve"})
	recheckReview := appendEvent(recheck, "review_result_recorded",
		map[string]any{"attempt": 1, "product_id": product, "verdict": "request_changes"})
	row := ports.InputRecord{ID: "fixture-input", Revision: 1, Text: "Supplement after review.", Digest: contract.SHA256([]byte("supplement"))}
	supplement := appendEvent(c, "task_input_stored", map[string]any{"input_id": row.ID, "revision": row.Revision, "sha256": row.Digest})
	snapshot := appendEvent(c, "task_input_snapshot", map[string]any{"revision": row.Revision})
	spec := materialTestSpec(t, "fixture")
	x := execution{engine: &Executor{Rows: ledger, Runs: ledger, Codec: contract.Codec{}}, binding: c,
		task: ports.TaskRecord{Spec: spec}, prep: ports.RunPreparation{Kind: ports.RunResume},
		inputs: ports.InputSnapshot{Ref: &snapshot, Revision: 1, Digest: row.Digest, Records: []ports.InputRecord{row}}}
	prompt, _, err := x.material(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	_, section, found := strings.Cut(prompt, "Changes since the previous worker dispatch.")
	_, summary, hasLine := strings.Cut(section, "\n")
	var delta handoffDelta
	if !found || !hasLine || json.NewDecoder(strings.NewReader(summary)).Decode(&delta) != nil {
		t.Fatalf("missing handoff summary: %s", prompt)
	}
	if delta.PriorRun == nil || *delta.PriorRun != a.RunID || delta.Dispatch == nil ||
		delta.Dispatch.Ref.ID != dispatch.ID || delta.Dispatch.Revision != 0 {
		t.Fatalf("incremental baseline = %+v", delta)
	}
	want := map[ports.EventID]deltaItem{
		review.ID:        {Kind: "review_result_recorded", Product: product, Result: "request_changes"},
		stopped.ID:       {Kind: "intervening_run_settled", Result: string(reason)},
		failedLaunch.ID:  {Kind: "intervening_run_settled", Result: string(launchReason)},
		recheckCheck.ID:  {Kind: "checks_finished", Product: product, Result: "passed"},
		recheckReview.ID: {Kind: "review_result_recorded", Product: product, Result: "request_changes"},
		supplement.ID:    {Kind: "supplemental_material", Input: row.ID, Revision: row.Revision},
	}
	for _, item := range delta.Items {
		if item.Ref.ID == unrelated.ID {
			t.Fatalf("included an unrelated recheck result: %+v", item)
		}
		if expected, ok := want[item.Ref.ID]; ok {
			if item.Kind != expected.Kind || item.Product != expected.Product || item.Result != expected.Result ||
				item.Input != expected.Input || item.Revision != expected.Revision {
				t.Fatalf("observation = %+v, want %+v", item, expected)
			}
			delete(want, item.Ref.ID)
		}
	}
	if len(want) != 0 {
		t.Fatalf("missing observations: %v", want)
	}
}

func TestHandoffRetryKeepsBaselineAcrossNotIssuedAttempt(t *testing.T) {
	run := ports.RunID("run-a")
	delta := handoffDelta{retryRun: run, retryAttempt: 3, runs: map[ports.RunID]ports.RunRecord{run: {}}}
	observe := func(id ports.EventID, kind string, detail string) {
		t.Helper()
		delta.observe(ports.Event{Ref: ports.EventRef{RunID: &run, ID: id}, Kind: kind, Detail: ports.JSONDocument(detail)})
	}
	observe(1, "worker_dispatch_open", `{"attempt":1}`)
	observe(2, "worker_dispatch_resolved", `{"dispatch_id":1,"state":"applied"}`)
	observe(3, "review_result_recorded", `{"attempt":1,"verdict":"request_changes"}`)
	observe(4, "worker_dispatch_open", `{"attempt":2}`)
	observe(5, "worker_dispatch_resolved", `{"dispatch_id":1,"state":"not_issued"}`)
	if delta.Dispatch == nil || delta.Dispatch.Ref.ID != 1 || delta.open == nil || delta.open.Ref.ID != 4 {
		t.Fatalf("a receipt for another dispatch changed the baseline or pending dispatch: %+v", delta)
	}
	observe(6, "worker_dispatch_resolved", `{"dispatch_id":4,"state":"not_issued"}`)
	observe(7, "worker_finished", `{"attempt":2,"status":"failed"}`)
	observe(8, "worker_dispatch_open", `{"attempt":3}`)
	delta.finish()
	if delta.Dispatch == nil || delta.Dispatch.Ref.ID != 1 || len(delta.Items) != 2 ||
		delta.Items[0].Ref.ID != 3 || delta.Items[0].Kind != "review_result_recorded" ||
		delta.Items[1].Ref.ID != 6 || delta.Items[1].Dispatch != 4 || delta.Items[1].Result != string(ports.EffectNotIssued) {
		t.Fatalf("retry lost the preceding attempt and its observations: %+v", delta)
	}
}

func TestInitialRepairMemberHandoffFitsRemainingMaterialBudget(t *testing.T) {
	for _, name := range []string{"new_generation", "repair_input"} {
		t.Run(name, func(t *testing.T) {
			task := ports.TaskBinding{ID: "fixture-task", Kind: ports.ChildTask}
			binding := ports.RunBinding{Task: task, RunID: "fixture-run", Attempt: 1}
			ref := ports.EventRef{TaskID: task.ID, RunID: &binding.RunID, ID: 1}
			ledger := &handoffLedger{}
			ledger.append(binding, "task_input_snapshot", nil)
			input := ports.InputRecord{ID: "fixture-input", Revision: 1, Text: "frozen material"}
			input.Digest = contract.SHA256([]byte(input.Text))
			x := execution{engine: &Executor{Rows: ledger, Runs: ledger, Codec: contract.Codec{}}, binding: binding,
				task: ports.TaskRecord{Spec: materialTestSpec(t, "fixture")}, prep: ports.RunPreparation{Kind: ports.RunInitial},
				inputs: ports.InputSnapshot{Ref: &ref, Revision: 1, Digest: input.Digest, Records: []ports.InputRecord{input}}}
			ordinary, _, err := x.material(t.Context(), "")
			if err != nil {
				t.Fatal(err)
			}
			x.task.Spec = materialTestSpec(t, "fixture"+strings.Repeat("x", promptLimit-len(ordinary)-16))
			if name == "new_generation" {
				generation := ports.Generation(1)
				x.binding.Task.Generation = &generation
			} else {
				input.Repair = &ports.RepairInputSource{Task: "task-0123456789abcdef0123456789abcdef"}
			}
			x.inputs.Records[0] = input
			prompt, intent, err := x.material(t.Context(), "")
			if err != nil || len(prompt) != promptLimit-16 || !strings.Contains(prompt, input.Text) ||
				intent.Inputs.Digest != x.inputs.Digest || intent.Handoff == nil || intent.PromptSHA != contract.SHA256([]byte(prompt)) {
				t.Fatalf("near-full initial dispatch material bytes=%d handoff=%+v err=%v", len(prompt), intent.Handoff, err)
			}
			items := map[string]ports.ContextItem{}
			for _, item := range intent.Assembly.Items {
				items[item.Kind] = item
			}
			for _, kind := range []string{"worker_handoff", "handoff_delta"} {
				if item := items[kind]; item.Required || item.Included || item.Bytes != nil || item.Reason != "context_budget_exceeded" {
					t.Fatalf("omission of %s missing from assembly: %+v", kind, item)
				}
			}
			const notice = "Changes since the previous worker dispatch omitted due to the context budget.\n\n"
			x.task.Spec = materialTestSpec(t, "fixture"+strings.Repeat("x", promptLimit-len(ordinary)-len(notice)))
			prompt, intent, err = x.material(t.Context(), "")
			if err != nil || len(prompt) != promptLimit || !strings.HasSuffix(prompt, notice+workerOutputInstruction) {
				t.Fatalf("prompt with handoff notice: bytes=%d err=%v", len(prompt), err)
			}
			item := intent.Assembly.Items[len(intent.Assembly.Items)-1]
			if item.Kind != "handoff_delta" || item.Included || item.Reason != "context_budget_exceeded" ||
				item.Bytes == nil || *item.Bytes != len(notice) {
				t.Fatalf("handoff notice bytes: %+v", item)
			}
			x.prep.Kind = ports.RunResume
			if _, _, err := x.material(t.Context(), ""); codeOf(err, "") != "WORKER_CONTEXT_TOO_LARGE" {
				t.Fatalf("resume must retain the required handoff: %v", err)
			}
		})
	}
}

func materialTestSpec(t *testing.T, checkArg string) ports.FrozenSpec {
	t.Helper()
	base := ports.GitOID("0000000000000000000000000000000000000001")
	criteria := []map[string]any{{"id": "fixture", "kind": "command", "description": "Fixture check", "checks": [][]string{{"fixture-check", checkArg}}}}
	builder := map[string]any{"base_ref": base, "worker_contract": map[string]any{
		"acceptance": criteria, "objective": "Fixture objective", "scope": "Fixture scope", "authorization": "Fixture authorization",
	}}
	doc, err := contract.Encode(builder)
	if err != nil {
		t.Fatal(err)
	}
	return ports.FrozenSpec{Document: doc, Digest: contract.SHA256(doc), Base: base}
}

func TestReviewCorrectionDraftBudgetAndPanel(t *testing.T) {
	r := execution{engine: &Executor{Redact: func(s string) string { return strings.ReplaceAll(s, "private-marker", "[redacted]") }}}
	result := ports.ReviewResult{
		Verdict:   &ports.ReviewVerdict{Verdict: "request_changes", Summary: "private-marker"},
		Responses: []ports.FindingResponse{{FindingID: "peer1", Disposition: "agree", Rationale: "observed"}},
	}
	draft := r.reviewDraft(result, ports.ReviewResponse)
	var panel struct {
		Responses []struct {
			ID string `json:"finding_id"`
		}
		Verdict struct{ Summary string }
	}
	if err := json.Unmarshal([]byte(draft), &panel); err != nil || len(panel.Responses) != 1 || panel.Responses[0].ID != "peer1" || panel.Verdict.Summary != "[redacted]" {
		t.Fatalf("incorrect panel draft %s", draft)
	}
	initial := r.reviewDraft(result, ports.ReviewInitial)
	if strings.Contains(initial, "peer1") || !strings.Contains(initial, "[redacted]") {
		t.Fatalf("leaked panel response: %s", initial)
	}
	const original = "original frozen evidence"
	got := reviewCorrection(original, "missing case", draft, nil)
	if !strings.Contains(got, original) || !strings.HasSuffix(got, draft) || !strings.Contains(got, firstReviewScope) {
		t.Fatal("lost evidence or correction")
	}
	tight := reviewCorrection(original, "missing case", strings.Repeat("z", promptLimit), nil)
	if !strings.Contains(tight, original) || !strings.Contains(tight, "missing case") || !strings.Contains(tight, firstReviewScope) || strings.Contains(tight, "Rejected draft") || len(tight) >= promptLimit-1 {
		t.Fatal("partial draft or displaced evidence")
	}
	if reviewCorrection(strings.Repeat("x", promptLimit), "error", draft, nil) != "" {
		t.Fatal("lost required coverage at limit")
	}
	r.engine.Redact = nil
	if r.reviewDraft(result, ports.ReviewResponse) != "" {
		t.Fatal("replayed without redaction")
	}
}
