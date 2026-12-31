package sqlite

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

func TestReadStallEffectiveStageAndDecision(t *testing.T) {
	s, ctx, row := fixtureLocal(t)
	id := row.Summary.Task.ID
	const run = "run-00000000000000000000000000000001"
	s.execFixture(t, ctx, "INSERT INTO runs(id,task_id,kind,phase,outcome,created_at) VALUES(?,?,'initial','settled','blocked',0)", run, id)
	s.execFixture(t, ctx, "UPDATE tasks SET active_run_id=?,status='blocked',reason='REVIEW_CHANGES_REQUESTED',reviewer_json=NULL,stage_json=? WHERE id=?", run,
		`{"run_id":"`+run+`","turn":3,"stage_id":"review","repeated_kind":"review_blocker","no_progress_streak":2,"max_no_progress":2,"progress_made":false,"review_rework_rounds":3,"max_review_rounds":3,"execution_failures":1,"max_execution_failures":4,"verification_failures":2,"max_attempts":3}`, id)
	const q = "request-00000000000000000000000000000001"
	s.execFixture(t, ctx, "INSERT INTO questions(id,task_id,kind,question,reason,state,created_at) VALUES(?,?,?,'private','private','open',0)", q, id, ports.ReviewBudgetQuestion)
	s.execFixture(t, ctx, "INSERT INTO events(task_id,run_id,kind,detail_json,created_at) VALUES(?,?,'question_opened',?,0)", id, run, `{"request_id":"`+q+`"}`)
	snap, err := s.ReadStallSnapshot(ctx, row.Summary.Task, nil)
	must(t, err)
	f := snap.Facts
	if f.Binding.Attempt != 3 || f.Retry.Streak == nil || *f.Retry.Streak != 2 || f.Retry.MaxNoProgress == nil || *f.Retry.MaxNoProgress != 2 || f.Question == nil || f.Question.Ref.Event < 1 || f.Question.Text != "" {
		t.Fatalf("unbound retry/decision %+v", f)
	}
	if f.Retry.ReviewApplicable == nil || *f.Retry.ReviewApplicable || f.Retry.MaxReviewRounds != nil {
		t.Fatal("applied review counters to task without reviewer")
	}
	d := task.DiagnoseStall(f)
	if d.RemainingBudget.VerificationLeft == nil || *d.RemainingBudget.VerificationLeft != 1 {
		t.Fatal("wrong verification budget")
	}
	s.execFixture(t, ctx, "UPDATE tasks SET stage_json=json_set(stage_json,'$.run_id','stale') WHERE id=?", id)
	updated, err := s.ReadStallSnapshot(ctx, row.Summary.Task, nil)
	must(t, err)
	if updated.Facts.Retry.Streak != nil {
		t.Fatal("unbound counters")
	}
	s.execFixture(t, ctx, "INSERT INTO events(task_id,run_id,kind,detail_json,created_at) VALUES(?,?,'checks_finished',?,0)", id, run, `{"attempt":3,"product_id":"product-a","input_revision":2,"input_sha256":"ref","dispatch_id":1,"passed":false}`)
	updated, err = s.ReadStallSnapshot(ctx, row.Summary.Task, nil)
	must(t, err)
	if updated.Facts.Verification != nil || task.DiagnoseStall(updated.Facts).Category != "reconcile_first" {
		t.Fatal("unconfirmed dispatch accepted")
	}
}

func TestStallVerificationIsBoundToDispatchAndRun(t *testing.T) {
	db, ctx, row := fixtureLocal(t)
	target := row.Summary.Task
	const run = "run-00000000000000000000000000000002"
	const product = "product-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	db.execFixture(t, ctx, "INSERT INTO runs(id,task_id,kind,phase,outcome,created_at) VALUES(?,?,'initial','settled','blocked',0)", run, target.ID)
	db.execFixture(t, ctx, "UPDATE tasks SET active_run_id=?,status='blocked',reason='CHECKS_FAILED',stage_json=? WHERE id=?", run, `{"run_id":"`+run+`","stage_id":"verify","turn":2,"verification_failures":2,"max_attempts":3}`, target.ID)
	insert := func(id int, kind string, v any) {
		raw, err := json.Marshal(v)
		must(t, err)
		db.execFixture(t, ctx, `INSERT INTO events(id,task_id,run_id,kind,detail_json,created_at) VALUES(?,?,?,?,?,0)`, id, target.ID, run, kind, string(raw))
	}
	receipt := map[string]any{"product_id": product, "attempt": 2, "input_revision": 7, "input_sha256": strings.Repeat("c", 64), "source": "checks"}
	spec := []byte(`{"worker_contract":{"acceptance":[{"id":"unit","kind":"command","checks":[["go","private"],["node","hidden"]]},{"id":"lint","kind":"command","checks":[["npm","private"]]}]}}`)
	row.Spec.Base = ports.GitOID(strings.Repeat("a", 40))
	db.execFixture(t, ctx, "UPDATE tasks SET base_commit=?,spec_json=?,spec_sha256=? WHERE id=?", row.Spec.Base, string(spec), contract.SHA256(spec), target.ID)
	insert(78, "worker_dispatch_open", map[string]any{"attempt": 2, "revision": 7, "input_sha256": strings.Repeat("c", 64)})
	boundary := ports.AttemptBoundary{AttemptIdentity: ports.AttemptIdentity{Task: target.ID, AttemptSelector: ports.AttemptSelector{Run: run, Attempt: 2}}, Dispatch: 78, Snapshot: &ports.AttemptSnapshot{Base: row.Spec.Base, Tree: row.Spec.Base, Head: row.Spec.Base, Product: product}, Artifact: ports.SHA256(strings.Repeat("d", 64))}
	insert(79, ports.AttemptBeforeEvent, boundary)
	insert(80, ports.AttemptAfterEvent, boundary)
	insert(81, "verification_dispatch_open", receipt)
	db.execFixture(t, ctx, `INSERT INTO checks(id,task_id,run_id,criterion_id,state,receipt_id,output_excerpt,attempt,diagnostic_json,product_id,base_commit,created_at)
        VALUES(51,?,?,'unit','failed','receipt-a','never-public',2,?,?,?,0)`, target.ID, run, `{"command_index":1,"returncode":17,"code":"PROCESS_ERROR","failure_ids":["never-public"]}`, product, row.Spec.Base)
	insertLint := func() {
		db.execFixture(t, ctx, `INSERT INTO checks(id,task_id,run_id,criterion_id,state,receipt_id,output_excerpt,attempt,diagnostic_json,product_id,base_commit,created_at)
 VALUES(52,?,?,'lint','failed','receipt-b','never-public',2,?,?,?,0)`, target.ID, run, `{"command_index":1,"returncode":18,"code":"PROCESS_ERROR"}`, product, row.Spec.Base)
	}
	insertLint()
	// The writer sorts failed names independently of receipt and issue order.
	receipt["failed_criteria"] = []string{"lint", "unit"}
	receipt["passed"], receipt["dispatch_id"], receipt["check_row_ids"] = false, 81, []int{51, 52}
	insert(82, "checks_finished", receipt)
	dispatch := ports.EventID(81)
	issues := []ports.VerificationIssue{}
	for i, name := range []string{"unit", "lint"} {
		id := int64(51 + i)
		c := ports.CheckReceipt{Criterion: name, Proof: ports.ProofRef{RowID: &id, ReceiptID: []string{"receipt-a", "receipt-b"}[i]}, Diagnostic: &ports.CheckDiagnostic{Code: "PROCESS_ERROR", CommandIndex: 1, ExitCode: 17 + i}}
		if i == 0 {
			c.Diagnostic.FailureIDs = []string{"never-public"}
		}
		issue, e := contract.CheckVerificationIssue(c)
		must(t, e)
		issue.AutoReworks = 1
		issues = append(issues, issue)
	}
	disposition := ports.VerificationDisposition{Policy: ports.VerificationFingerprintV1, Run: run, Attempt: 2, Product: product, InputRevision: 7, Dispatch: &dispatch, Action: "controller_review", Reason: "fingerprint_rework_consumed", Issues: issues}
	insert(83, ports.VerificationDispositionEvent, disposition)
	snap, err := db.ReadStallSnapshot(ctx, target, nil)
	must(t, err)
	if snap.Facts.Binding.Dispatch != 78 || len(snap.Checks) != 2 || snap.Checks[0].Command != "go …" || snap.Checks[1].Command != "npm …" || snap.Checks[0].Exit == nil || *snap.Checks[0].Exit != 17 || snap.Facts.FailureEvent != 81 || snap.Facts.Verification == nil || snap.Facts.Verification.Event != 83 {
		t.Fatalf("missing linked receipts %+v", snap)
	}
	for _, mismatch := range []struct {
		field string
		value any
	}{
		{"check_row_id", 52}, {"receipt_id", "receipt-b"}, {"criterion_id", "lint"}, {"command_index", 2},
	} {
		t.Run(mismatch.field, func(t *testing.T) {
			db.execFixture(t, ctx, `UPDATE events SET detail_json=json_set(detail_json,?,?) WHERE id=83`, "$.issues[0]."+mismatch.field, mismatch.value)
			broken, e := db.ReadStallSnapshot(ctx, target, nil)
			must(t, e)
			if broken.Facts.Verification != nil || broken.Facts.RepairEligible || len(broken.Checks) != 0 || broken.Facts.Diagnostic != nil || task.DiagnoseStall(broken.Facts).Category != "reconcile_first" {
				t.Fatal("trusted mismatched issue")
			}
			db.execFixture(t, ctx, "UPDATE events SET detail_json=? WHERE id=83", mustStallJSON(t, disposition))
		})
	}
	for _, idx := range []int{0, 2, 3} {
		db.execFixture(t, ctx, `UPDATE checks SET diagnostic_json=json_set(diagnostic_json,'$.command_index',?) WHERE id=51`, idx)
		id := int64(51)
		changed := disposition
		changed.Issues = slices.Clone(issues)
		linked, err := contract.CheckVerificationIssue(ports.CheckReceipt{Criterion: "unit", Proof: ports.ProofRef{RowID: &id, ReceiptID: "receipt-a"}, Diagnostic: &ports.CheckDiagnostic{CommandIndex: idx, ExitCode: 17, Code: "PROCESS_ERROR", FailureIDs: []string{"never-public"}}})
		must(t, err)
		changed.Issues[0] = linked
		db.execFixture(t, ctx, "UPDATE events SET detail_json=? WHERE id=83", mustStallJSON(t, changed))
		got, e := db.ReadStallSnapshot(ctx, target, nil)
		must(t, e)
		if idx == 2 {
			if len(got.Checks) != 2 || got.Checks[0].Command != "node …" || got.Checks[0].Index != 2 || *got.Checks[0].Exit != 17 {
				t.Fatal("last command not bound")
			}
		} else if len(got.Checks) != 0 || got.Facts.Verification != nil {
			t.Fatal("unknown command index guessed")
		}
	}
	db.execFixture(t, ctx, `UPDATE checks SET diagnostic_json=json_set(diagnostic_json,'$.command_index',1) WHERE id=51`)
	db.execFixture(t, ctx, "UPDATE events SET detail_json=? WHERE id=83", mustStallJSON(t, disposition))
	restored, e := db.ReadStallSnapshot(ctx, target, nil)
	must(t, e)
	if restored.Facts.Verification == nil || restored.Facts.Verification.Event != 83 || restored.Facts.Verification.Run != run ||
		len(restored.Facts.Verification.Issues) != 2 || restored.Facts.Verification.Issues[0].AutoReworks != 1 ||
		restored.Facts.Verification.Issues[0].Attribution != issues[0].Attribution || len(restored.Checks) != 2 {
		t.Fatal("failed to recover complete decision")
	}
	for wire, missing := range map[string]string{"check_row_ids": "lint", "failed_criteria": "unit"} {
		db.execFixture(t, ctx, "UPDATE events SET detail_json=json_remove(detail_json,?) WHERE id=82", "$."+wire+"[1]")
		snap, e := db.ReadStallSnapshot(ctx, target, nil)
		must(t, e)
		if snap.Facts.Verification != nil || len(snap.Checks) > 0 || task.DiagnoseStall(snap.Facts).Category != "reconcile_first" ||
			!slices.ContainsFunc(snap.Facts.Missing, func(g task.StallGap) bool { return g.Critical && g.Criterion == missing }) {
			t.Fatal("accepted partial receipt " + wire)
		}
		db.execFixture(t, ctx, "UPDATE events SET detail_json=? WHERE id=82", mustStallJSON(t, receipt))
	}
	db.execFixture(t, ctx, "DELETE FROM checks WHERE id=52")
	broken, e := db.ReadStallSnapshot(ctx, target, nil)
	must(t, e)
	if broken.Facts.Verification != nil || broken.Facts.Diagnostic != nil || task.DiagnoseStall(broken.Facts).Category != "reconcile_first" || !slices.ContainsFunc(broken.Facts.Missing, func(g task.StallGap) bool { return g.Scope == "checks" && g.Critical && g.Criterion == "lint" }) {
		t.Fatal("trusted clipped set")
	}
	insertLint()
	restored, e = db.ReadStallSnapshot(ctx, target, nil)
	must(t, e)
	if restored.Facts.Verification == nil || restored.Facts.Verification.Event != 83 || restored.Facts.Verification.Issues[0].AutoReworks != 1 || len(restored.Checks) != 2 {
		t.Fatal("restoring the missing row did not restore the linked decision")
	}
	db.execFixture(t, ctx, `UPDATE events SET detail_json=json_set(detail_json,'$.input_revision',8) WHERE id=83`)
	snap, err = db.ReadStallSnapshot(ctx, target, nil)
	must(t, err)
	if snap.Facts.Verification != nil || task.DiagnoseStall(snap.Facts).Category != "reconcile_first" {
		t.Fatal("decision from changed inputs")
	}
}

func TestStallRecheckTracesOriginalAttemptAndPanel(t *testing.T) {
	db, ctx, row := fixtureLocal(t)
	b := row.Summary.Task
	old := ports.RunID("run-00000000000000000000000000000001")
	current := ports.RunID("run-00000000000000000000000000000002")
	base := ports.GitOID(strings.Repeat("a", 40))
	product := ports.ProductID("product-" + strings.Repeat("b", 64))
	digest := strings.Repeat("c", 64)
	for _, run := range []ports.RunID{old, current} {
		db.execFixture(t, ctx, "INSERT INTO runs(id,task_id,kind,phase,outcome,created_at) VALUES(?,?,'initial','settled','blocked',0)", run, b.ID)
	}
	db.execFixture(t, ctx, "UPDATE runs SET kind='recheck' WHERE id=?", current)
	insert := func(id int, run ports.RunID, kind string, data any) {
		raw, err := json.Marshal(data)
		must(t, err)
		db.execFixture(t, ctx, "INSERT INTO events(id,task_id,run_id,kind,detail_json,created_at) VALUES(?,?,?,?,?,0)", id, b.ID, run, kind, string(raw))
	}
	insert(81, old, "run_prepared", map[string]any{})
	insert(82, old, "worker_dispatch_open", map[string]any{"attempt": 1, "revision": 2, "input_sha256": digest})
	boundary := ports.AttemptBoundary{AttemptIdentity: ports.AttemptIdentity{Task: b.ID, AttemptSelector: ports.AttemptSelector{Run: old, Attempt: 1}},
		Dispatch: 82, Snapshot: &ports.AttemptSnapshot{Base: base, Tree: base, Head: base, Product: product}, Artifact: ports.SHA256(digest)}
	insert(83, old, ports.AttemptBeforeEvent, boundary)
	insert(84, old, ports.AttemptAfterEvent, boundary)
	insert(85, current, "run_prepared", map[string]any{"verification_only": true})
	productJSON, err := json.Marshal(map[string]any{"run_id": current, "producing_run_id": old, "attempt": 1, "base": base, "product_id": product,
		"task_input": map[string]any{"revision": 2, "sha256": digest, "run_id": old}})
	must(t, err)
	db.execFixture(t, ctx, "UPDATE tasks SET base_commit=?,active_run_id=?,status='blocked',reason='REVIEW_CHANGES_REQUESTED',product_json=?,stage_json=? WHERE id=?",
		base, current, string(productJSON), `{"run_id":"`+string(current)+`","turn":1,"stage_id":"review"}`, b.ID)
	// Checks carry the input revision. Each later reviewer dispatch carries
	// only the digest, just as executeReviewAttempt records it.
	dispatch := map[string]any{"attempt": 1, "source": "checks", "product_id": product, "input_revision": 2, "input_sha256": digest}
	insert(87, current, "verification_dispatch_open", dispatch)
	insert(88, current, "verification_dispatch_open", map[string]any{"source": "reviewer", "attempt": 1, "round": 1, "member_id": "reviewer-a", "product_id": product, "input_sha256": digest})
	for i, run := range []ports.RunID{old, current} {
		group := i + 1
		verdict := `{"verdict":"request_changes","findings":[{"severity":"blocker","category":"correctness","file":"main.go","title":"Missing result"}]}`
		db.execFixture(t, ctx, `INSERT INTO review_groups(id,task_id,run_id,round,product_id,product_fingerprint,config_sha256,policy,state,verdict_json,created_at)
            VALUES(?,?,?,1,?,'fingerprint','config','all','completed',?,0)`, group, b.ID, run, product, verdict)
		db.execFixture(t, ctx, `INSERT INTO reviews(task_id,run_id,round,reviewer_kind,verdict,verdict_json,product_id,reviewer_sha256,created_at)
            VALUES(?,?,1,'panel','request_changes',?,?,'config',0)`, b.ID, run, verdict, product)
		for pos, member := range []string{"reviewer-a", "reviewer-b"} {
			db.execFixture(t, ctx, `INSERT INTO review_members(group_id,member_id,position,config_sha256,config_json,state)
                VALUES(?,?,?,'same-model','{}','completed')`, group, member, pos)
		}
		insert(86+i*3, run, "review_result_recorded", map[string]any{"attempt": 1, "group_id": group, "round": 1, "product_id": product, "verdict": "request_changes"})
	}
	db.execFixture(t, ctx, "UPDATE tasks SET product_json=json_set(product_json,'$.run_id',?) WHERE id=?", old, b.ID)
	snap, err := db.ReadStallSnapshot(ctx, b, nil)
	must(t, err)
	d := task.DiagnoseStall(snap.Facts)
	if !d.VerificationOnly || d.Binding.Run != current || d.Binding.Attempt != 1 || !slices.ContainsFunc(d.Refs, func(r task.StallEvidenceRef) bool {
		return r.Run == current && r.Event == 87 && r.InputRevision != nil && *r.InputRevision == 2
	}) || len(d.AttemptDeltas) != 1 || d.AttemptDeltas[0].Ref.Run != old ||
		len(d.ReviewHistory) != 2 || d.ReviewHistory[1].Producer.Run != old || d.ReviewHistory[1].Ref.Run != current ||
		len(d.ReviewParticipants) != 4 || len(d.OpenBlockers) != 1 || d.ReviewParticipants[0].ID == d.ReviewParticipants[1].ID {
		t.Fatalf("recheck evidence %s", mustStallJSON(t, d))
	}
	// A subsequent checks-only pass reuses the intermediate reviewers.
	next := ports.RunID("run-00000000000000000000000000000003")
	db.execFixture(t, ctx, "INSERT INTO runs(id,task_id,kind,phase,outcome,created_at) VALUES(?,?,'recheck','settled','blocked',0)", next, b.ID)
	prepare := map[string]any{"verification_only": true, "checks_only": true}
	insert(188, next, "run_prepared", prepare)

	insert(189, next, "verification_dispatch_open", dispatch)
	// Publication still names the older run after verification fails.
	db.execFixture(t, ctx, "UPDATE tasks SET active_run_id=?,stage_json=NULL WHERE id=?", next, b.ID)
	read := func(which *ports.RunID) task.StallDiagnosis {
		t.Helper()
		snap, e := db.ReadStallSnapshot(ctx, b, which)
		must(t, e)
		return task.DiagnoseStall(snap.Facts)
	}
	chain := read(nil)
	if chain.Binding.Run != next || len(chain.ReviewHistory) != 2 || len(chain.ReviewParticipants) != 4 || len(chain.AttemptDeltas) != 1 || len(chain.OpenBlockers) != 1 || chain.ReviewHistory[1].Ref.Run != current {
		t.Fatalf("lost retained history %s", mustStallJSON(t, chain))
	}
	if !slices.ContainsFunc(chain.Missing, func(g task.StallGap) bool { return g.Reason == "recheck_verdict_unavailable" }) {
		t.Fatal("unobserved verdict silently accepted")
	}
	// Successful revalidation records a publication and no new worker.
	approved := `{"verdict":"approve","findings":[]}`
	db.execFixture(t, ctx, "UPDATE reviews SET verdict='approve',verdict_json=? WHERE run_id=?", approved, current)
	db.execFixture(t, ctx, "UPDATE review_groups SET verdict_json=? WHERE run_id=?", approved, current)
	db.execFixture(t, ctx, `UPDATE events SET detail_json=json_set(detail_json,'$.verdict','approve') WHERE id=89`)
	db.execFixture(t, ctx, "UPDATE runs SET outcome='completed' WHERE id IN (?,?)", current, next)
	db.execFixture(t, ctx, "UPDATE tasks SET active_run_id=?,status='completed',reason=NULL,product_json=json_set(product_json,'$.run_id',?) WHERE id=?", current, current, b.ID)
	insert(90, current, "recheck_completed", map[string]any{"checks_only": false, "passed": true, "product_id": product})
	published := read(nil)
	if published.Binding.Run != current || published.Binding.Product != product || len(published.ReviewHistory) != 2 ||
		published.ReviewHistory[1].Producer.Run != old || published.ReviewHistory[1].Producer.Attempt != 1 ||
		published.ReviewHistory[1].Ref.Run != current || len(published.OpenBlockers) != 0 || len(published.ReviewParticipants) != 4 {
		t.Fatalf("publication %s", mustStallJSON(t, published))
	}
	// A recorded checks-only completion reuses the last approved panel.
	db.execFixture(t, ctx, "UPDATE tasks SET active_run_id=? WHERE id=?", next, b.ID)
	insert(190, next, "recheck_completed", map[string]any{"checks_only": true, "passed": true, "product_id": product})
	reused := read(nil)
	if len(reused.ReviewHistory) != 2 || reused.ReviewHistory[1].Ref.Run != current || len(reused.ReviewParticipants) != 4 || !slices.ContainsFunc(reused.ReviewParticipants, func(p task.StallParticipant) bool {
		return p.Ref.Run == current && p.Ref.Round == 1 && p.ID == "reviewer-a"
	}) || len(reused.OpenBlockers) != 0 ||
		!slices.ContainsFunc(reused.Refs, func(r task.StallEvidenceRef) bool { return r.Event == 190 && r.Run == next }) ||
		slices.ContainsFunc(reused.Missing, func(g task.StallGap) bool { return g.Reason == "recheck_verdict_unavailable" }) {
		t.Fatalf("checks-only approval provenance %s", mustStallJSON(t, reused))
	}
	// Rebuild a historical observation after the task document moves on.
	db.execFixture(t, ctx, "UPDATE tasks SET product_json=json_set(product_json,'$.run_id',?) WHERE id=?", next, b.ID)
	historical := read(&current)
	if !historical.Historical || len(historical.ReviewHistory) != 2 || len(historical.ReviewParticipants) != 4 || historical.ReviewHistory[1].Producer.Run != old || historical.ReviewHistory[1].Ref.Run != current {
		t.Fatalf("historical chain: %s", mustStallJSON(t, historical))
	}
	issueID := ports.EventID(94)
	insert(94, old, ports.VerificationDispositionEvent, ports.VerificationDisposition{Run: old, Attempt: 1, Product: product, InputRevision: 2})
	pin := ports.VerificationRecheckEvidence{Run: next, Product: product, WorkerRun: old, WorkerAttempt: 1, FailureEvent: issueID}
	insert(191, next, ports.VerificationRecheckEvent, pin)
	db.execFixture(t, ctx, "UPDATE tasks SET product_json=NULL WHERE id=?", b.ID)
	recovery := read(nil)
	if len(recovery.AttemptDeltas) != 1 || recovery.AttemptDeltas[0].Ref.Run != old || recovery.AttemptDeltas[0].Ref.Attempt != 1 || len(recovery.ReviewParticipants) != 4 || !slices.ContainsFunc(recovery.Refs, func(r task.StallEvidenceRef) bool { return r.Event == issueID && r.Run == old }) {
		t.Fatalf("recovery %s", mustStallJSON(t, recovery))
	}
	for _, change := range []struct {
		event int
		key   string
		value any
	}{
		{189, "input_sha256", strings.Repeat("f", 64)}, {189, "product_id", "product-" + strings.Repeat("d", 64)}, {191, "failure_event_id", 85}, {191, "worker_attempt", 2}, {81, "generation", 7},
	} {
		t.Run(change.key, func(t *testing.T) {
			db.execFixture(t, ctx, "UPDATE events SET detail_json=json_set(detail_json,?,?) WHERE id=?", "$."+change.key, change.value, change.event)
			rejected := read(nil)
			if len(rejected.ReviewParticipants) != 0 || len(rejected.AttemptDeltas) != 0 || rejected.Category != "reconcile_first" {
				t.Fatalf("wrong lineage: %s", mustStallJSON(t, rejected))
			}
			original := map[int]any{189: dispatch, 191: pin, 81: map[string]any{}}[change.event]
			db.execFixture(t, ctx, "UPDATE events SET detail_json=? WHERE id=?", mustStallJSON(t, original), change.event)
		})
	}
	db.execFixture(t, ctx, "DELETE FROM events WHERE id=84")
	if got := read(nil); got.Category != "reconcile_first" || len(got.ReviewParticipants) != 0 || !slices.ContainsFunc(got.Missing, func(g task.StallGap) bool { return g.Scope == "binding" && g.Critical }) {
		t.Fatal("missing producer still accepted")
	}

}
func TestStallCurrentDispatchAndParticipation(t *testing.T) {
	db, ctx, row := fixtureLocal(t)
	b := row.Summary.Task
	old := ports.RunID("run-00000000000000000000000000000001")
	current := ports.RunID("run-00000000000000000000000000000002")
	base := ports.GitOID(strings.Repeat("a", 40))
	product := ports.ProductID("product-" + strings.Repeat("b", 64))
	digest := strings.Repeat("c", 64)
	for _, run := range []ports.RunID{old, current} {
		db.execFixture(t, ctx, "INSERT INTO runs(id,task_id,kind,phase,outcome,created_at) VALUES(?,?,'initial','settled','blocked',0)", run, b.ID)
	}
	db.execFixture(t, ctx, "UPDATE runs SET kind='recheck' WHERE id=?", current)
	insert := func(id int, run ports.RunID, kind string, data any) {
		raw, err := json.Marshal(data)
		must(t, err)
		db.execFixture(t, ctx, "INSERT INTO events(id,task_id,run_id,kind,detail_json,created_at) VALUES(?,?,?,?,?,0)", id, b.ID, run, kind, string(raw))
	}
	insert(81, old, "run_prepared", map[string]any{})
	insert(82, old, "worker_dispatch_open", map[string]any{"attempt": 1, "revision": 2, "input_sha256": digest})
	boundary := ports.AttemptBoundary{AttemptIdentity: ports.AttemptIdentity{Task: b.ID, AttemptSelector: ports.AttemptSelector{Run: old, Attempt: 1}},
		Dispatch: 82, Snapshot: &ports.AttemptSnapshot{Base: base, Tree: base, Head: base, Product: product}, Artifact: ports.SHA256(digest)}
	insert(83, old, ports.AttemptBeforeEvent, boundary)
	insert(84, old, ports.AttemptAfterEvent, boundary)

	db.execFixture(t, ctx, "UPDATE runs SET kind='resume' WHERE id=?", current)
	insert(85, current, "run_prepared", map[string]any{})
	insert(86, current, "worker_dispatch_open", map[string]any{"attempt": 1, "revision": 2, "input_sha256": digest})
	boundary.Run = current
	boundary.Dispatch = 86
	insert(87, current, ports.AttemptBeforeEvent, boundary)
	insert(88, current, ports.AttemptAfterEvent, boundary)
	doc := mustStallJSON(t, map[string]any{"run_id": current, "producing_run_id": current, "attempt": 1, "base": base, "product_id": product, "task_input": map[string]any{"revision": 2, "sha256": digest, "run_id": current}})
	db.execFixture(t, ctx, "UPDATE tasks SET base_commit=?,active_run_id=?,status='blocked',reason='REVIEW_CHANGES_REQUESTED',product_json=?,stage_json=? WHERE id=?", base, current, doc, `{"run_id":"`+string(current)+`","turn":1,"stage_id":"review"}`, b.ID)
	verdict := `{"verdict":"request_changes","findings":[{"severity":"blocker","category":"correctness","file":"main.go","title":"Missing result"}]}`
	db.execFixture(t, ctx, `INSERT INTO review_groups(id,task_id,run_id,round,product_id,product_fingerprint,config_sha256,policy,state,created_at)
 VALUES(1,?,?,1,?,'fingerprint','config','all','running',0)`, b.ID, current, product)
	db.execFixture(t, ctx, `INSERT INTO review_members(group_id,member_id,position,config_sha256,config_json,state)
 VALUES(1,'a',0,'model','{}','completed'),(1,'b',1,'model','{}','pending'),(1,'c',2,'model','{}','pending')`)
	turn := func(event int, member, phase string) {
		insert(event, current, "review_turn_recorded", map[string]any{"group_id": 1, "round": 1, "member_id": member, "review_phase": phase})
	}
	turn(89, "a", "initial")
	read := func() task.StallDiagnosis {
		t.Helper()
		snap, e := db.ReadStallSnapshot(ctx, b, nil)
		must(t, e)
		return task.DiagnoseStall(snap.Facts)
	}
	checkPartial := func(count int) {
		t.Helper()
		d := read()
		if len(d.ReviewParticipants) != count || len(d.ReviewHistory) != 0 || d.ReviewParticipants[0].ID != "a" || d.ReviewParticipants[0].Ref.Run != current || d.ReviewParticipants[0].Ref.Round != 1 || !slices.ContainsFunc(d.Missing, func(g task.StallGap) bool { return g.Scope == "review" && g.Ref != nil && g.Ref.Group == 1 }) {
			t.Fatalf("participants %d history %d gaps %+v", len(d.ReviewParticipants), len(d.ReviewHistory), d.Missing)
		}
	}
	checkPartial(1)
	db.execFixture(t, ctx, "UPDATE review_groups SET state='incomplete' WHERE id=1")
	db.execFixture(t, ctx, "UPDATE review_members SET state='not_run' WHERE member_id='c'")
	db.execFixture(t, ctx, "UPDATE review_members SET state='error' WHERE member_id='b'")
	insert(90, current, "review_group_interrupted", map[string]any{"group_id": 1, "round": 1})
	checkPartial(1)
	db.execFixture(t, ctx, "UPDATE review_groups SET cross_review=1 WHERE id=1")
	db.execFixture(t, ctx, "UPDATE review_members SET state='completed'")
	turn(91, "b", "initial")
	turn(92, "c", "initial")
	turn(93, "a", "response")
	db.execFixture(t, ctx, "INSERT INTO review_responses(group_id,member_id,state) VALUES(1,'a','completed'),(1,'b','error'),(1,'c','not_run')")
	checkPartial(3)
	db.execFixture(t, ctx, "UPDATE review_responses SET state='completed'")
	db.execFixture(t, ctx, "UPDATE review_groups SET state='completed',verdict_json=? WHERE id=1", verdict)
	db.execFixture(t, ctx, `INSERT INTO reviews(task_id,run_id,round,reviewer_kind,verdict,verdict_json,product_id,reviewer_sha256,created_at) VALUES(?,?,1,'panel','request_changes',?,?,'config',0)`, b.ID, current, verdict, product)
	checkPartial(3)
	insert(94, current, "review_result_recorded", map[string]any{"attempt": 1, "group_id": 1, "round": 1, "product_id": product, "verdict": "request_changes"})
	complete := read()
	if complete.Binding.Attempt != 1 || complete.Binding.Dispatch != 86 || len(complete.ReviewParticipants) != 3 || len(complete.OpenBlockers) != 1 || len(complete.ReviewHistory) != 1 {
		t.Fatalf("aggregate %s", mustStallJSON(t, complete))
	}
	db.execFixture(t, ctx, "DELETE FROM review_responses WHERE member_id='c'")
	db.execFixture(t, ctx, "DELETE FROM review_members WHERE member_id='c'")
	trimmed := read()
	if len(trimmed.ReviewParticipants) != 2 || !slices.ContainsFunc(trimmed.Missing, func(g task.StallGap) bool { return g.Scope == "review" }) {
		t.Fatal("trimmed panel treated as complete")
	}
	db.execFixture(t, ctx, "INSERT INTO review_members(group_id,member_id,position,config_sha256,config_json,state) VALUES(1,'c',2,'model','{}','completed')")
	db.execFixture(t, ctx, "INSERT INTO review_responses(group_id,member_id,state) VALUES(1,'c','completed')")
	db.execFixture(t, ctx, "UPDATE tasks SET stage_json=?,reason='GUARDRAIL_VIOLATION' WHERE id=?", `{"run_id":"`+string(current)+`","turn":2,"stage_id":"verify"}`, b.ID)
	insert(95, current, "worker_dispatch_open", map[string]any{"attempt": 2, "revision": 3, "input_sha256": digest})
	db.execFixture(t, ctx, "UPDATE runs SET phase='running',outcome=NULL WHERE id=?", current)
	checkTail := func(status, gap string) {
		t.Helper()
		d := read()
		if status == "not_applicable" && slices.ContainsFunc(d.Missing, func(g task.StallGap) bool {
			return g.Reason == "product_not_observed" || g.Reason == "unverified_boundary" || g.Reason == "latest_product_unconfirmed" || g.Reason == "unbound_attempt"
		}) {
			t.Fatalf("pending dispatch reported as lost: %+v", d.Missing)
		}
		if d.Binding.ProductStatus != status || !slices.ContainsFunc(d.Missing, func(g task.StallGap) bool {
			return g.Reason == gap && g.Ref != nil && g.Ref.Dispatch == 95
		}) || d.Binding.Attempt != 2 || d.Binding.Dispatch != 95 || d.Binding.Product != "" || len(d.AttemptDeltas) != 1 || len(d.OpenBlockers) != 1 || len(d.ReviewParticipants) != 3 || len(d.Missing) == 0 {
			t.Fatalf("lost earlier round attempt=%d dispatch=%d product=%s rounds=%d open=%d participants=%d", d.Binding.Attempt, d.Binding.Dispatch, d.Binding.Product, len(d.AttemptDeltas), len(d.OpenBlockers), len(d.ReviewParticipants))
		}
	}
	checkTail("not_applicable", "snapshot_pending")
	insert(96, current, "worker_finished", map[string]any{"attempt": 2, "dispatch_id": 95, "status": "blocked"})
	checkTail("unknown", "snapshot_unobserved")
	db.execFixture(t, ctx, "UPDATE runs SET phase='settled',outcome='blocked' WHERE id=?", current)
	boundary.Dispatch = 95
	boundary.Attempt = 2
	insert(97, current, ports.AttemptBeforeEvent, boundary)
	second := ports.ProductID("product-" + strings.Repeat("d", 64))
	boundary.Snapshot.Product = second
	insert(98, current, ports.AttemptAfterEvent, boundary)
	failed := map[string]any{"product_id": second, "attempt": 2, "input_revision": 3, "input_sha256": digest, "source": "checks"}
	insert(99, current, "guardrail_violation", failed)
	guard := ports.EventID(99)
	decision := ports.VerificationDisposition{Policy: ports.VerificationFingerprintV1, Run: current, Attempt: 2, Product: second, InputRevision: 3, Guardrail: &guard, Action: "controller_review"}
	insert(100, current, ports.VerificationDispositionEvent, decision)
	d := read()
	if d.Binding.Product != second || d.Binding.Attempt != 2 || d.FailureEvent != 99 || d.Verification == nil || d.Verification.Event != 100 || len(d.AttemptDeltas) != 2 || len(d.OpenBlockers) != 1 || len(d.AttemptDeltas[1].Resolved) != 0 {
		t.Fatalf("guard binding %s", mustStallJSON(t, d))
	}
	db.execFixture(t, ctx, "UPDATE tasks SET reason=? WHERE id=?", ports.ErrProductChanged, b.ID)
	insert(101, current, "verification_dispatch_open", failed)
	failed["dispatch_id"] = 101
	failed["failure"] = ports.ErrProductChanged
	failed["passed"] = false
	insert(102, current, "checks_finished", failed)
	issue, e := contract.CheckBatchVerificationIssue(ports.ErrProductChanged)
	must(t, e)
	decision.Guardrail = nil
	dispatchID := ports.EventID(101)
	decision.Dispatch = &dispatchID
	decision.Issues = []ports.VerificationIssue{issue}
	insert(103, current, ports.VerificationDispositionEvent, decision)
	d = read()
	if d.FailureEvent != 101 || d.Binding.Attempt != 2 || d.Verification == nil || d.Verification.Event != 103 || d.Binding.Product != second || len(d.ReviewHistory) != 1 {
		t.Fatalf("batch gaps %+v receipts %+v", d.Missing, d.Verification)
	}
	db.execFixture(t, ctx, "DELETE FROM events WHERE id=98")
	if got := read(); got.Category != "reconcile_first" || len(got.OpenBlockers) != 1 {
		t.Fatal("unconfirmed product or prior blocker lost")
	}
	insert(98, current, ports.AttemptAfterEvent, boundary)
	db.execFixture(t, ctx, "DELETE FROM events WHERE id>=99")
	db.execFixture(t, ctx, "UPDATE tasks SET reason='REVIEW_CHANGES_REQUESTED' WHERE id=?", b.ID)
	approved := `{"verdict":"approve","findings":[]}`
	db.execFixture(t, ctx, `INSERT INTO reviews(id,task_id,run_id,round,reviewer_kind,verdict,verdict_json,product_id,reviewer_sha256,created_at) VALUES(2,?,?,2,'single','approve',?,?,'config',0)`, b.ID, current, approved, second)
	insert(104, current, "review_result_recorded", map[string]any{"attempt": 2, "review_id": 2, "round": 2, "product_id": second, "verdict": "approve"})
	d = read()
	if len(d.ReviewHistory) != 2 || len(d.OpenBlockers) != 0 || len(d.AttemptDeltas) != 2 || len(d.AttemptDeltas[1].Resolved) != 1 {
		t.Fatalf("complete comparison %s", mustStallJSON(t, d))
	}
	db.execFixture(t, ctx, "UPDATE tasks SET product_json=json_set(product_json,'$.attempt',2,'$.product_id',?) WHERE id=?", second, b.ID)
	db.execFixture(t, ctx, "DELETE FROM events WHERE id=95")
	clipped := read()
	if clipped.Category != "reconcile_first" || !slices.ContainsFunc(clipped.Missing, func(g task.StallGap) bool { return g.Scope == "binding" && g.Critical }) {
		t.Fatal("published product with clipped dispatch treated as bound")
	}
}
func mustStallJSON(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	must(t, err)
	return string(data)
}
