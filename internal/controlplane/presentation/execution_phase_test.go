package presentation

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/execution"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

func phaseFixture() ports.ExecutionPhaseFacts {
	run, generation := ports.RunID("run-current"), ports.Generation(2)
	f := ports.ExecutionPhaseFacts{
		ExecutionProductBinding: ports.ExecutionProductBinding{
			ExecutionBinding: ports.ExecutionBinding{TaskID: "task-child", RunID: &run, Generation: &generation},
			ProductID:        "product-current", InputSHA: "input-current",
		},
		Kind: ports.ChildTask, ChildKey: "build", RawStatus: "running",
		ParentCheckpoint: &ports.ExecutionParentCheckpoint{},
	}
	f.Run = &ports.ExecutionRunObservation{ExecutionBinding: f.ExecutionBinding, Current: true, Active: true, Stage: "implement"}
	return f
}

func phaseQuestion(f ports.ExecutionPhaseFacts) ports.ExecutionQuestion {
	id := ports.RequestID("request-" + strings.Repeat("a", 32))
	o := task.BindDecision(ports.DecisionOccurrence{TaskID: f.TaskID, RunID: f.RunID, Generation: f.Generation, Kind: ports.CommandAnswer, QuestionID: id})
	return ports.ExecutionQuestion{CanAnswer: true, Item: ports.ActionItem{Type: ports.ActionQuestion, ID: string(id), TaskID: f.TaskID,
		RunID: f.RunID, Generation: f.Generation, Freshness: "current", Occurrence: &o, Source: "node-a"}}
}

func phasePassedChecks(f ports.ExecutionPhaseFacts) *ports.ExecutionTechnicalFacts {
	return &ports.ExecutionTechnicalFacts{CommandCriteria: []string{"build", "tests"},
		Checks: &ports.ExecutionCheckEvidence{Binding: f.ExecutionProductBinding, PassedCriteria: []string{"build", "tests"}}}
}

func TestPhaseProjectionPriority(t *testing.T) {
	cases := []struct {
		name string
		set  func(*ports.ExecutionPhaseFacts)
		want ports.DisplayPhase
		who  ports.ExecutionResponsible
	}{
		{"stop awaiting cleanup overrides stopped and acceptance", func(f *ports.ExecutionPhaseFacts) {
			f.StopRequested, f.RawStatus, f.ManualPending = true, "stopped", &f.ExecutionProductBinding
		}, ports.PhaseStopping, ports.ResponsibleExecutionHost},
		{"settled stop overrides a live sample", func(f *ports.ExecutionPhaseFacts) {
			f.StopRequested, f.StopSettled, f.RawStatus = true, true, "cancelled"
		}, ports.PhaseStopped, ports.ResponsibleNone},
		{"invalidation cleanup before manual", func(f *ports.ExecutionPhaseFacts) {
			f.RawStatus, f.ManualPending = "invalidating", &f.ExecutionProductBinding
		}, ports.PhaseReconciling, ports.ResponsibleExecutionHost},
		{"resetting", func(f *ports.ExecutionPhaseFacts) { f.RawStatus = "resetting" }, ports.PhaseReconciling, ports.ResponsibleExecutionHost},
		{"invalidated awaiting operator", func(f *ports.ExecutionPhaseFacts) {
			f.RawStatus, f.Responsible = "invalidated", ports.ResponsibleOperator
		}, ports.PhaseReconciling, ports.ResponsibleOperator},
		{"manual acceptance before conflict repair", func(f *ports.ExecutionPhaseFacts) {
			f.RawStatus, f.ManualPending = "integration_conflict", &f.ExecutionProductBinding
			f.ConflictRepair = &ports.ExecutionConflictRepair{State: "running"}
		}, ports.PhaseAwaitingAcceptance, ports.ResponsibleHuman},
		{"conflict repair running", func(f *ports.ExecutionPhaseFacts) {
			f.RawStatus, f.ConflictRepair = "integration_conflict", &ports.ExecutionConflictRepair{State: "running"}
		}, ports.PhaseRunning, ports.ResponsibleWorker},
		{"conflict repair ready", func(f *ports.ExecutionPhaseFacts) {
			f.RawStatus, f.ConflictRepair = "integration_conflict", &ports.ExecutionConflictRepair{State: "ready"}
		}, ports.PhaseQueued, ports.ResponsibleParentScheduler},
		{"parent pass before active verification", func(f *ports.ExecutionPhaseFacts) {
			f.RawStatus, f.ParentCheckpoint.Passed, f.Run.Stage = "passed", &f.ExecutionProductBinding, "review"
		}, ports.PhasePassed, ports.ResponsibleNone},
		{"blocked before current question", func(f *ports.ExecutionPhaseFacts) {
			f.RawStatus, f.RawReason = "blocked", ports.ErrInputPending
			f.Questions = []ports.ExecutionQuestion{phaseQuestion(*f)}
		}, ports.PhaseBlocked, ports.ResponsibleController},
		{"failed before active execution", func(f *ports.ExecutionPhaseFacts) {
			f.RawStatus, f.RawReason = "failed", "CHECKS_FAILED"
		}, ports.PhaseBlocked, ports.ResponsibleExecutionHost},
		{"unresolved conflict", func(f *ports.ExecutionPhaseFacts) {
			f.RawStatus, f.ConflictRepair = "integration_conflict", &ports.ExecutionConflictRepair{State: "needs_input"}
		}, ports.PhaseBlocked, ports.ResponsibleOperator},
		{"question before awaited checkpoint", func(f *ports.ExecutionPhaseFacts) {
			f.Questions, f.Technical = []ports.ExecutionQuestion{phaseQuestion(*f)}, phasePassedChecks(*f)
		}, ports.PhaseNeedsInput, ports.ResponsibleHuman},
		{"technical evidence before verify", func(f *ports.ExecutionPhaseFacts) {
			f.Technical, f.Run.Stage = phasePassedChecks(*f), "verify"
		}, ports.PhaseAwaitingParentReceipt, ports.ResponsibleParentScheduler},
		{"verify", func(f *ports.ExecutionPhaseFacts) { f.Run.Stage = "verify" }, ports.PhaseVerifying, ports.ResponsibleExecutionHost},
		{"review", func(f *ports.ExecutionPhaseFacts) { f.Run.Stage = "review" }, ports.PhaseVerifying, ports.ResponsibleExecutionHost},
		{"integration before active worker", func(f *ports.ExecutionPhaseFacts) { f.RawStatus = "integrating" }, ports.PhaseVerifying, ports.ResponsibleExecutionHost},
		{"review rework", func(f *ports.ExecutionPhaseFacts) { f.Run.Stage = "review_rework" }, ports.PhaseRunning, ports.ResponsibleWorker},
		{"verification repair", func(f *ports.ExecutionPhaseFacts) { f.Run.Stage = "verification_repair" }, ports.PhaseRunning, ports.ResponsibleWorker},
		{"worker before queue", func(f *ports.ExecutionPhaseFacts) {
			f.RawStatus, f.DependenciesReady, f.Activity = "queued", true, "quiet"
		}, ports.PhaseRunning, ports.ResponsibleWorker},
		{"queue after frozen deps", func(f *ports.ExecutionPhaseFacts) {
			f.RawStatus, f.DependenciesReady, f.Responsible, f.Run = "reserved", true, ports.ResponsibleNode, nil
		}, ports.PhaseQueued, ports.ResponsibleNode},
		{"pending dependency with material", func(f *ports.ExecutionPhaseFacts) {
			f.RawStatus, f.Run = "pending", nil
			f.WaitingFor = []ports.ExecutionDependency{{UpstreamTaskID: "task-source", Expected: "source-tree"}}
		}, ports.PhaseWaitingDependency, ports.ResponsibleUpstreamMember},
		{"hidden dependency still blocks queue", func(f *ports.ExecutionPhaseFacts) {
			f.RawStatus, f.DependenciesPending, f.Run = "pending", true, nil
		}, ports.PhaseWaitingDependency, ports.ResponsibleUpstreamMember},
		{"unknown dependencies do not imply queued", func(f *ports.ExecutionPhaseFacts) {
			f.RawStatus, f.Run = "pending", nil
		}, ports.PhaseUnknown, ports.ResponsibleOperator},
		{"stale active run", func(f *ports.ExecutionPhaseFacts) { f.Run.Current = false }, ports.PhaseUnknown, ports.ResponsibleOperator},
		{"pure checks do not imply active worker", func(f *ports.ExecutionPhaseFacts) { f.Run.ChecksOnly = true }, ports.PhaseUnknown, ports.ResponsibleOperator},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := phaseFixture()
			tc.set(&f)
			card := execution.ProjectExecutionPhase("task-root", f)
			if card.DisplayPhase != tc.want || card.Responsible != tc.who || card.RawStatus != f.RawStatus || card.RawReason != f.RawReason || card.Activity != f.Activity {
				t.Fatalf("card = %+v, want phase %s and responsible %s", card, tc.want, tc.who)
			}
		})
	}
	for _, state := range []ports.TaskState{"queued", "pending", "reserved", "retry_pending", "preparing", "launching", "resuming"} {
		f := phaseFixture()
		f.RawStatus, f.Run, f.DependenciesReady = state, nil, true
		if got := execution.ProjectExecutionPhase("", f).DisplayPhase; got != ports.PhaseQueued {
			t.Errorf("%s: got phase %s, want queued", state, got)
		}
	}
}

func TestPhaseProjectionEvidenceBinding(t *testing.T) {
	oldRun, oldGeneration := ports.RunID("run-old"), ports.Generation(1)
	cases := []struct {
		name string
		set  func(*ports.ExecutionPhaseFacts)
		want ports.DisplayPhase
	}{
		{"no reviewer", func(*ports.ExecutionPhaseFacts) {}, ports.PhaseAwaitingParentReceipt},
		{"requires every frozen check", func(f *ports.ExecutionPhaseFacts) { f.Technical.Checks.PassedCriteria = []string{"build"} }, ports.PhaseUnknown},
		{"old check run", func(f *ports.ExecutionPhaseFacts) { f.Technical.Checks.Binding.RunID = &oldRun }, ports.PhaseUnknown},
		{"old check generation", func(f *ports.ExecutionPhaseFacts) { f.Technical.Checks.Binding.Generation = &oldGeneration }, ports.PhaseUnknown},
		{"old check product", func(f *ports.ExecutionPhaseFacts) { f.Technical.Checks.Binding.ProductID = "product-old" }, ports.PhaseUnknown},
		{"old check input binding", func(f *ports.ExecutionPhaseFacts) { f.Technical.Checks.Binding.InputSHA = "input-old" }, ports.PhaseUnknown},
		{"missing parent checkpoint", func(f *ports.ExecutionPhaseFacts) { f.ParentCheckpoint = nil }, ports.PhaseUnknown},
		{"review configured with missing evidence", func(f *ports.ExecutionPhaseFacts) { f.Technical.ReviewerConfigured = true }, ports.PhaseUnknown},
		{"review configured with different run", func(f *ports.ExecutionPhaseFacts) {
			f.Technical.ReviewerConfigured = true
			old := f.ExecutionProductBinding
			old.RunID = &oldRun
			f.Technical.ReviewPassed = &old
		}, ports.PhaseUnknown},
		{"review matches current product", func(f *ports.ExecutionPhaseFacts) {
			f.Technical.ReviewerConfigured, f.Technical.ReviewPassed = true, &f.ExecutionProductBinding
		}, ports.PhaseAwaitingParentReceipt},
		{"empty frozen technical contract", func(f *ports.ExecutionPhaseFacts) {
			f.Technical = execution.ExecutionTechnicalContract(ports.FrozenSpec{})
		}, ports.PhaseAwaitingParentReceipt},
		{"pass receipt from previous generation", func(f *ports.ExecutionPhaseFacts) {
			f.RawStatus, f.Technical = "passed", nil
			old := f.ExecutionProductBinding
			old.Generation = &oldGeneration
			f.ParentCheckpoint.Passed = &old
		}, ports.PhaseUnknown},
		{"pass receipt for another product", func(f *ports.ExecutionPhaseFacts) {
			f.RawStatus, f.Technical = "passed", nil
			old := f.ExecutionProductBinding
			old.ProductID = "product-old"
			f.ParentCheckpoint.Passed = &old
		}, ports.PhaseUnknown},
		{"active run belongs to another task", func(f *ports.ExecutionPhaseFacts) {
			f.Technical = nil
			f.Run = &ports.ExecutionRunObservation{ExecutionBinding: f.ExecutionBinding, Current: true, Active: true, Stage: "verify"}
			f.Run.TaskID = "task-other"
		}, ports.PhaseUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := phaseFixture()
			f.Run, f.Technical = nil, phasePassedChecks(f)
			tc.set(&f)
			card := execution.ProjectExecutionPhase("task-root", f)
			if card.DisplayPhase != tc.want {
				t.Fatalf("phase = %s, want %s", card.DisplayPhase, tc.want)
			}
			if f.Technical != nil && !f.Technical.ReviewerConfigured && card.Review != "not_applicable" {
				t.Errorf("review = %s, want not_applicable", card.Review)
			}
		})
	}
}

func TestPhaseProjectionQuestions(t *testing.T) {
	f := phaseFixture()
	f.RawStatus, f.Run, f.AllowedActions = "waiting_input", nil, []string{"inspect", "accept", "answer"}
	q := phaseQuestion(f)
	acceptance := q
	acceptance.Item.Type = ports.ActionAcceptance
	reconcile := q
	reconcile.Item.Type = ports.ActionReconciliation
	f.Questions = []ports.ExecutionQuestion{acceptance, reconcile}
	card := execution.ProjectExecutionPhase("task-root", f)
	if card.DisplayPhase != ports.PhaseUnknown || card.AssignedToMe || len(card.AllowedActions) != 1 {
		t.Fatalf("non-question action was treated as a question: %+v", card)
	}

	q.Item.Occurrence = nil
	f.Questions = append(f.Questions, q)
	card = execution.ProjectExecutionPhase("task-root", f)
	if card.DisplayPhase != ports.PhaseNeedsInput || card.AssignedToMe || len(card.AllowedActions) != 1 ||
		len(card.MissingSources) != 1 || card.MissingSources[0].Code != "question_occurrence_unavailable" {
		t.Fatalf("answerability was inferred for a legacy question: %+v", card)
	}

	f.Questions[2] = phaseQuestion(f)
	card = execution.ProjectExecutionPhase("task-root", f)
	if card.DisplayPhase != ports.PhaseNeedsInput || !execution.MatchesExecutionBoardCard(ports.ExecutionBoardQuery{AssignedToMe: true}, card) ||
		len(card.Questions) != 1 || card.Questions[0].OccurrenceID != f.Questions[2].Item.Occurrence.ID || len(card.AllowedActions) != 2 {
		t.Fatalf("current authorized question is missing: %+v", card)
	}
	f.Questions[2].Item.Freshness = "last_known"
	card = execution.ProjectExecutionPhase("task-root", f)
	if card.DisplayPhase != ports.PhaseUnknown || execution.MatchesExecutionBoardCard(ports.ExecutionBoardQuery{AssignedToMe: true}, card) ||
		card.MissingSources[0].Code != "question_stale" {
		t.Fatalf("stale question still appeared current: %+v", card)
	}
	f.Questions[2] = phaseQuestion(f)
	f.Questions[2].Item.Occurrence.Generation = nil
	card = execution.ProjectExecutionPhase("task-root", f)
	if card.DisplayPhase != ports.PhaseNeedsInput || card.AssignedToMe || card.MissingSources[0].Code != "question_occurrence_unavailable" {
		t.Fatalf("stale occurrence was treated as answerable: %+v", card)
	}
}

func TestPhaseProjectionAuthorityAndBoard(t *testing.T) {
	parent := ports.ParentSnapshot{Task: ports.TaskBinding{ID: "task-root", Kind: ports.ParentTask}, Status: "notifying", Updated: time.Now()}
	f := phaseFixture()
	member := ports.ChildSnapshot{Task: ports.TaskBinding{ID: f.TaskID, Kind: f.Kind, ChildName: f.ChildKey, ParentID: &parent.Task.ID},
		Generation: *f.Generation, State: "awaiting_acceptance", RunID: f.RunID,
		Artifact: &ports.DependencyProduct{TaskID: f.TaskID, RunID: *f.RunID, Generation: *f.Generation, ProductID: f.ProductID},
		Manifest: &ports.IntegrationManifest{Digest: f.InputSHA}}
	member.Approval = &ports.AcceptanceBinding{RunID: *f.RunID, Generation: *f.Generation, ProductID: f.ProductID, InputSHA256: "old-input"}
	manual := execution.ProjectExecutionPhase(parent.Task.ID, execution.MemberExecutionPhaseFacts(parent, member, false))
	if manual.DisplayPhase != ports.PhaseAwaitingAcceptance {
		t.Fatalf("stale approval hid pending manual acceptance: %+v", manual)
	}
	member.Approval.InputSHA256 = f.InputSHA
	approved := execution.ProjectExecutionPhase(parent.Task.ID, execution.MemberExecutionPhaseFacts(parent, member, false))
	if approved.DisplayPhase == ports.PhaseAwaitingAcceptance {
		t.Fatalf("current approval was ignored: %+v", approved)
	}
	member.State = "passed"
	passed := execution.MemberExecutionPhaseFacts(parent, member, false)
	member.Artifact.Generation--
	stale := execution.MemberExecutionPhaseFacts(parent, member, false)
	stale.ChildKey, stale.TaskID = "publish", "task-publish"
	final := passed
	final.Kind, final.ChildKey, final.TaskID = ports.FinalTask, "__final__", "task-final"
	defs := ports.ParentDefinition{Children: []ports.ChildDefinition{{Name: "build"}, {Name: "publish"}, {Name: "hidden"}}}
	done, total := execution.ExecutionChildProgress(defs, []ports.ExecutionPhaseFacts{passed, stale, passed, final, execution.ParentExecutionPhaseFacts(parent)})
	if done != 1 || total != 2 {
		t.Fatalf("child progress = %d/%d, want 1/2", done, total)
	}

	samePhase := time.Date(2026, 12, 2, 4, 15, 0, 0, time.UTC)
	lastSeen := samePhase.Add(2 * time.Minute)
	passed.PhaseSince, passed.LastObservedAt, passed.ChecksPassedAt = &samePhase, &lastSeen, &samePhase
	gap := ports.ActionItemGap{Source: "node-a", TaskID: passed.TaskID, ObservedAt: &lastSeen, Code: "source_unavailable"}
	passed.MissingSources = []ports.ActionItemGap{gap}
	rootCursor, memberCursor := "next-root", "next-member"
	snapshot := ports.ExecutionBoardSnapshot{Sequence: 9, NextCursor: &rootCursor, Groups: []ports.ExecutionBoardGroupSnapshot{{
		Root: execution.ParentExecutionPhaseFacts(parent), NextMemberCursor: &memberCursor, Members: []ports.ExecutionPhaseFacts{passed},
		FinalAcceptance: &final, Summary: ports.ExecutionGroupSummary{Passed: done, ChildCount: total, MaxParallel: 3, TotalCount: 2, MatchedCount: 1},
	}}}
	page := execution.ProjectExecutionBoard(snapshot)
	group := page.Groups[0]
	if page.Sequence != 9 || *page.NextCursor != rootCursor || *group.NextMemberCursor != memberCursor ||
		group.Root.DisplayPhase != ports.PhaseNotifying || group.Root.RawStatus != "notifying" || group.Root.PhaseSince != nil ||
		group.Members[0].RootTaskID != parent.Task.ID || group.Members[0].DisplayPhase != ports.PhasePassed ||
		group.FinalAcceptance == nil || group.Summary.ChildCount != 2 || group.Summary.MatchedCount != 1 {
		t.Fatalf("board lost parent/member boundaries: %+v", group)
	}
	if card := group.Members[0]; card.PhaseSince != &samePhase || card.ChecksPassedAt != &samePhase || card.LastObservedAt != &lastSeen || len(card.MissingSources) != 1 {
		t.Fatalf("card lost recorded times or source gaps: %+v", card)
	}
	data, err := json.Marshal(group.Root)
	if err != nil || !strings.Contains(string(data), `"active_worker":null`) || !strings.Contains(string(data), `"checks_passed_at":null`) {
		t.Fatalf("unknown times and observations must be explicit nulls: %s (%v)", data, err)
	}
	parent.Status = "reconciling"
	if got := execution.ProjectExecutionPhase("", execution.ParentExecutionPhaseFacts(parent)).DisplayPhase; got != ports.PhaseReconciling {
		t.Errorf("parent reconciling phase: %s", got)
	}
	if got := execution.ProjectExecutionPhase(parent.Task.ID, passed).DisplayPhase; got != ports.PhasePassed {
		t.Errorf("parent reconciliation obscured the member phase: %s", got)
	}
	parent.Status = "completed"
	if got := execution.ProjectExecutionPhase("", execution.ParentExecutionPhaseFacts(parent)).DisplayPhase; got != ports.PhasePassed {
		t.Errorf("authoritative parent completion phase: %s", got)
	}
}

func TestPhaseProjectionStandaloneAndConflictRepair(t *testing.T) {
	run := ports.RunID("run-current")
	taskBinding := ports.TaskBinding{ID: "task-alone", Kind: ports.StandaloneTask}
	manualRequired := ports.ErrorCode("MANUAL_REQUIRED")
	taskRecord := ports.TaskRecord{Summary: ports.TaskSummary{Task: taskBinding, State: "blocked", Blocker: &manualRequired},
		Spec:    ports.FrozenSpec{Base: "base", Contract: ports.WorkerContract{Acceptance: []ports.Criterion{{ID: "review", Kind: ports.ManualCriterion}}}},
		Product: &ports.Product{ID: "product-current", Run: ports.RunBinding{Task: taskBinding, RunID: run}, Base: "base"}}
	standalone := func() ports.DisplayPhase {
		return execution.ProjectExecutionPhase("", execution.StandaloneExecutionPhaseFacts(taskRecord, &run)).DisplayPhase
	}
	if got := standalone(); got != ports.PhaseAwaitingAcceptance {
		t.Errorf("blocked manual task = %s, want awaiting_acceptance", got)
	}
	taskRecord.Summary.State, taskRecord.Summary.Blocker = "completed", nil
	if got := standalone(); got != ports.PhaseAwaitingAcceptance {
		t.Errorf("completed task with pending manual acceptance = %s", got)
	}
	taskRecord.Acceptance = &ports.ControlReceipt{Detail: json.RawMessage(`{"disposition":"accepted","product_id":"product-current","run_id":"run-current","base_commit":"base"}`)}
	if got := standalone(); got != ports.PhaseUnknown {
		t.Errorf("completed task with incomplete receipt = %s, want unknown", got)
	}
	taskRecord.Acceptance.Detail = json.RawMessage(`{"disposition":"accepted","product_id":"product-current","run_id":"run-current","base_commit":"base","receipt_id":"fixture","criteria":["review"]}`)
	if got := standalone(); got != ports.PhasePassed {
		t.Errorf("completed task with valid receipt = %s, want passed", got)
	}
	taskRecord.Stop, taskRecord.Summary.State = true, "running"
	if got := standalone(); got != ports.PhaseStopping {
		t.Errorf("confirmed unsettled standalone stop = %s, want stopping", got)
	}
	taskRecord.Summary.State = "stopped"
	if got := standalone(); got != ports.PhaseStopped {
		t.Errorf("settled standalone stop = %s, want stopped", got)
	}
	parent := ports.ParentSnapshot{Task: ports.TaskBinding{ID: "task-root", Owner: "operator"}, Epoch: 3,
		Definition: ports.ParentDefinition{Digest: "spec"}}
	member := ports.ChildSnapshot{Task: ports.TaskBinding{ID: "task-child", Kind: ports.ChildTask, ParentID: &parent.Task.ID},
		Generation: 2, State: "integration_conflict", Manifest: &ports.IntegrationManifest{Digest: "manifest",
			Document: json.RawMessage(`{"conflict":{"previous_head":"head-before","commit":"head-incoming"}}`)}}
	key := record.ConflictKey(parent.Task.ID, member)
	repair := record.ConflictRepair{Key: key, Epoch: parent.Epoch, Owner: parent.Task.Owner, Spec: parent.Definition.Digest,
		Manifest: member.Manifest.Digest, Authorization: "authority", State: "ready"}
	projectRepair := func(authorized bool) ports.ExecutionCard {
		t.Helper()
		doc, err := json.Marshal(map[string]any{"conflict_repairs": map[string]record.ConflictRepair{key: repair}, "error": "INTEGRATION_CONFLICT"})
		if err != nil {
			t.Fatal(err)
		}
		member.Document = doc
		return execution.ProjectExecutionPhase(parent.Task.ID, execution.MemberExecutionPhaseFacts(parent, member, authorized))
	}
	if card := projectRepair(true); card.DisplayPhase != ports.PhaseQueued {
		t.Errorf("current ready conflict repair: %+v", card)
	}
	if card := projectRepair(false); card.DisplayPhase != ports.PhaseBlocked || card.Reason != "REPAIR_NOT_AUTHORIZED" || card.RawReason != "INTEGRATION_CONFLICT" {
		t.Errorf("revoked conflict repair: %+v", card)
	}
	repair.Epoch--
	if card := projectRepair(true); card.DisplayPhase != ports.PhaseBlocked || card.Reason != "INTEGRATION_CONFLICT" {
		t.Errorf("previous epoch conflict repair changed the phase: %+v", card)
	}
}

func TestPhaseProjectionRunAndReconciliation(t *testing.T) {
	f := phaseFixture()
	run := ports.RunRecord{Binding: ports.RunBinding{Task: ports.TaskBinding{ID: f.TaskID, Generation: f.Generation}, RunID: *f.RunID},
		State: ports.RunRunning, Kind: ports.RunRecheck, Stage: json.RawMessage(`{"stage_id":"verify"}`)}
	f.Run = execution.ObserveExecutionRun(run, true)
	if card := execution.ProjectExecutionPhase("task-root", f); card.DisplayPhase != ports.PhaseVerifying {
		t.Fatalf("current check-only run: %+v", card)
	}
	run.Stage = json.RawMessage(`{"stage_id":"host_finalization"}`)
	f.Run = execution.ObserveExecutionRun(run, true)
	if card := execution.ProjectExecutionPhase("task-root", f); card.DisplayPhase != ports.PhaseVerifying || card.Responsible != ports.ResponsibleExecutionHost {
		t.Fatalf("host finalization phase: %+v", card)
	}
	f.Run = execution.ObserveExecutionRun(run, false)
	if card := execution.ProjectExecutionPhase("task-root", f); card.DisplayPhase != ports.PhaseUnknown {
		t.Fatalf("stale run observation: %+v", card)
	}
	f.RawStatus, f.RawReason = "invalidated", "BINDING_CHANGED"
	f.Reconciliation = &ports.ExecutionReconciliation{Reason: "UPSTREAM_PRODUCT_CHANGED", Product: &f.ExecutionProductBinding,
		Affected: []ports.ExecutionDependency{{UpstreamTaskID: "task-upstream", Expected: "build-output"}}}
	card := execution.ProjectExecutionPhase("task-root", f)
	if card.DisplayPhase != ports.PhaseReconciling || card.Responsible != ports.ResponsibleParentScheduler || card.RawReason != f.RawReason ||
		card.Reason != f.Reconciliation.Reason || len(card.Reconciliation.Affected) != 1 || card.Reconciliation.Product.ProductID != f.ProductID {
		t.Fatalf("reconciliation lost authority details: %+v", card)
	}
}

func TestPhaseProjectionSettledHostFinalization(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*ports.ExecutionPhaseFacts)
		want ports.DisplayPhase
	}{
		{name: "current handoff", want: ports.PhaseVerifying},
		{name: "stale run", edit: func(f *ports.ExecutionPhaseFacts) { f.Run.Current = false }, want: ports.PhaseBlocked},
		{name: "another run", edit: func(f *ports.ExecutionPhaseFacts) { f.Run.RunID = new(ports.RunID("run-old")) }, want: ports.PhaseBlocked},
		{name: "another stage", edit: func(f *ports.ExecutionPhaseFacts) { f.Run.Stage = "verify" }, want: ports.PhaseBlocked},
		{name: "stop requested", edit: func(f *ports.ExecutionPhaseFacts) { f.StopRequested = true }, want: ports.PhaseStopping},
		{name: "completed", edit: func(f *ports.ExecutionPhaseFacts) { f.RawStatus, f.RawReason = "completed", "" }, want: ports.PhasePassed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := phaseFixture()
			f.Kind, f.RawStatus, f.RawReason = ports.StandaloneTask, "blocked", ports.ErrHostFinalizationPending
			f.Run.Active, f.Run.Stage = false, "host_finalization"
			if tc.edit != nil {
				tc.edit(&f)
			}
			if card := execution.ProjectExecutionPhase("", f); card.DisplayPhase != tc.want ||
				tc.want == ports.PhaseVerifying && card.Responsible != ports.ResponsibleExecutionHost {
				t.Fatalf("settled host finalization: %+v", card)
			}
		})
	}
}

func TestMemberPhaseDuringAndAfterParentStopDrain(t *testing.T) {
	run := ports.RunID("run-current")
	for _, tc := range []struct {
		name, state string
		parentState ports.TaskState
		run         *ports.RunID
		cleanup     string
		active      bool
		want        ports.DisplayPhase
	}{
		{name: "unlaunched cancelled", state: "cancelled", want: ports.PhaseStopped},
		{name: "unlaunched stopped", state: "stopped", want: ports.PhaseStopped},
		{name: "passed", state: "passed", run: &run, want: ports.PhasePassed},
		{name: "completed without checkpoint pass", state: "completed", run: &run, want: ports.PhaseUnknown},
		{name: "failed", state: "failed", run: &run, want: ports.PhaseBlocked},
		{name: "blocked idle", state: "blocked", run: &run, want: ports.PhaseBlocked},
		{name: "blocked active", state: "blocked", run: &run, active: true, want: ports.PhaseStopping},
		{name: "blocked with cached active run after stop", state: "blocked", parentState: "stopped", run: &run, active: true, want: ports.PhaseBlocked},
		{name: "blocked with cached active run after cancellation", state: "blocked", parentState: "cancelled", run: &run, active: true, want: ports.PhaseBlocked},
		{name: "blocked with pending cleanup", state: "blocked", run: &run, cleanup: "unavailable", want: ports.PhaseStopping},
		{name: "blocked with settled cleanup", state: "blocked", run: &run, cleanup: "binding_mismatch", want: ports.PhaseBlocked},
		{name: "launched stopped with pending cleanup", state: "stopped", run: &run, want: ports.PhaseStopping},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := ports.ParentSnapshot{Stop: true, Status: tc.parentState}
			if parent.Status == "" {
				parent.Status = "stopping"
			}
			member := ports.ChildSnapshot{Task: ports.TaskBinding{ID: "task-child", Kind: ports.ChildTask},
				State: tc.state, RunID: tc.run,
				Artifact: &ports.DependencyProduct{TaskID: "task-child", RunID: run, ProductID: "product-current"}}
			if tc.cleanup != "" {
				doc, err := json.Marshal(map[string]any{"descendant_cleanup": ports.DescendantCleanup{Coverage: tc.cleanup, Run: run}})
				if err != nil {
					t.Fatal(err)
				}
				member.Document = doc
			}
			f := execution.MemberExecutionPhaseFacts(parent, member, false)
			if tc.active {
				f.Run = &ports.ExecutionRunObservation{ExecutionBinding: f.ExecutionBinding, Current: true, Active: true}
				f.HostCheck = &ports.HostCheckGuidance{Phase: "host_check_running", Owner: ports.ProcessCheck}
			}
			if card := execution.ProjectExecutionPhase("", f); card.DisplayPhase != tc.want {
				t.Fatalf("phase = %s, want %s: %+v", card.DisplayPhase, tc.want, f)
			}
		})
	}
}
