package presentation

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestStatusProgressEvidenceBinding(t *testing.T) {
	started := time.Unix(1000, 0).UTC()
	at := started.Add(time.Minute)
	task := ports.TaskBinding{ID: "member", Generation: new(ports.Generation(3))}
	run := &ports.RunRecord{Binding: ports.RunBinding{Task: task, RunID: "resumed", Attempt: 2},
		State: ports.RunRunning, StartedAt: &started}
	view := ports.StatusView{Task: ports.TaskSummary{Task: task, State: "running"}, Run: run,
		Execution: ports.ExecutionView{Current: true, Activity: ports.ObservationWitnessed},
		Document:  json.RawMessage(`{"stage":{"run_id":"prior","progress_made":true,"private":"old"}}`)}
	sample := map[string]any{"observed_at": at, "action": "observing", "worker_checks_passed": 20,
		"worker_checks_failed": 1, "repeated_checks": 19, "last_check_recovery": at}
	fields := map[string]any{"run_id": "resumed", "turn": 2, "stage_id": "implement", "state": "running",
		"no_progress_streak": 0, "progress_made": true, "convergence": sample,
		"review_blockers": map[string]any{"repeated": 1, "evidence_changed": 1, "private": "reviewer text"}}
	edited := false
	project := func() map[string]json.RawMessage {
		t.Helper()
		var err error
		run.Stage, err = json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		doc := New().Status(view)
		progress := doc["progress"].(map[string]any)
		change := progress["work_change"].(map[string]any)["state"]
		if (change == "changed") != edited {
			t.Fatalf("worktree change from unrelated activity: %v", progress)
		}
		if doc["stage"] == nil {
			return nil
		}
		stage, ok := doc["stage"].(map[string]json.RawMessage)
		if !ok || strings.Contains(string(stage["review_blockers"]), "reviewer text") {
			t.Fatalf("unbound or private stage: %v", doc["stage"])
		}
		return stage
	}
	if got := project(); got["convergence"] == nil || string(got["progress_made"]) != "true" {
		t.Fatalf("missing recovery: %s", got)
	}
	sample["observed_at"] = at.Add(time.Minute)
	if got := project(); string(got["progress_made"]) != "false" || !strings.Contains(string(got["convergence"]), "last_check_recovery") {
		t.Fatalf("heartbeat promoted earlier check: %s", got)
	}
	sample["last_candidate_change"] = sample["observed_at"]
	if got := project(); got["convergence"] != nil {
		t.Fatalf("earlier result attached to a later candidate: %s", got)
	}
	delete(sample, "last_check_recovery")
	edited = true
	fields["no_progress_streak"] = 2
	if got := project(); string(got["progress_made"]) != "false" || string(got["no_progress_streak"]) != "2" ||
		!strings.Contains(string(got["review_blockers"]), `"evidence_changed":1`) {
		t.Fatalf("review streak obscured: %s", got)
	}
	fields["run_id"] = "prior"
	edited = false
	if got := project(); got != nil {
		t.Fatalf("old stage survived the legacy fallback: %s", got)
	}
	fields["run_id"], fields["turn"] = "resumed", 1
	if got := project(); got != nil {
		t.Fatalf("earlier attempt became current: %s", got)
	}
	fields["turn"] = 2
	delete(sample, "last_candidate_change")
	sample["last_check_recovery"] = at
	sample["observed_at"] = at.Add(-time.Second)
	if got := project(); got["convergence"] != nil {
		t.Fatalf("future recovery leaked: %s", got)
	}
	sample["observed_at"] = started.Add(-time.Second)
	if got := project(); got["convergence"] != nil || string(got["progress_made"]) != "false" {
		t.Fatalf("pre-resume observation leaked: %s", got)
	}
	run.Binding.Task.Generation = new(ports.Generation(2))
	if got := project(); got != nil {
		t.Fatalf("replaced member projected as current: %s", got)
	}
}

func TestLiveActivityEvidenceBinding(t *testing.T) {
	t.Run("check counts without a live page", testActivityCheckFallback)
	now := time.Now()
	task := ports.TaskBinding{ID: "worker"}
	run := &ports.RunRecord{Binding: ports.RunBinding{Task: task, RunID: "resumed", Attempt: 2}, State: ports.RunRunning,
		Stage: json.RawMessage(`{"run_id":"resumed","stage_id":"implement","turn":2}`)}
	page := &ports.ActivityPage{Summary: ports.LiveActivitySummary{Run: "prior", Attempt: 1,
		Stage: "verify", CurrentAction: "old check", ChecksPassed: 1, LastEventAt: &now}}
	view := ports.StatusView{Run: run, Activity: page, Task: ports.TaskSummary{Task: task, State: "running"},
		Execution: ports.ExecutionView{Current: true}}
	if got := ActivityPage(view, now).Summary; got.Run != "resumed" || got.Attempt != 2 ||
		got.CurrentAction != "" || got.ChecksPassed != 0 || got.LastEventAt != nil {
		t.Fatalf("old events relabeled: %+v", got)
	}
	page.Summary.Run = "resumed"
	if got := ActivityPage(view, now).Summary; got.CurrentAction != "" || got.Attempt != 2 || got.Stage != "implement" {
		t.Fatalf("attempt changed, action reused: %+v", got)
	}
	view.Execution.Current = false
	if got := ActivityPage(view, now).Summary; got.Run != "" || got.CurrentAction != "" {
		t.Fatalf("historical page reported as live: %+v", got)
	}
	view.Execution.Current = true
	tool := ports.WorkerActivitySummary{Run: "resumed", Attempt: 1, Coverage: "open", State: "active",
		Basis: "worker_output", Next: "observe"}
	for _, attempt := range []ports.Attempt{1, 2} {
		tool.Attempt = attempt
		raw, _ := json.Marshal(tool)
		if got := boundWorkerActivity(raw, run, now); (got != nil) != (attempt == 2) {
			t.Fatalf("attempt %d returned %+v", attempt, got)
		}
	}
	view.Activity = nil
	other := ports.RunID("prior")
	binding := ports.ProofBinding{TaskID: task.ID, RunID: &other, Attempt: &run.Binding.Attempt}
	view.Criteria = []ports.CriterionEvidence{{Criterion: ports.Criterion{ID: "build", Kind: ports.CommandCriterion},
		State: "passed", Source: &ports.ProofRef{Source: ports.ProofHostCheck, Binding: binding}}}
	if s := ActivityPage(view, now).Summary; s.ChecksPassed != 0 || s.ChecksTotal != 1 {
		t.Fatalf("earlier receipt satisfied a check in this run: %+v", s)
	}
	view.Criteria[0].Source.Binding.RunID = &run.Binding.RunID
	if s := ActivityPage(view, now).Summary; s.ChecksPassed != 1 {
		t.Fatalf("current host receipt missing: %+v", s)
	}
	// A heartbeat in the new run can arrive before its first activity sample.
	began, earlier := now.Add(-time.Minute), now.Add(-time.Hour)
	run.StartedAt = &began
	row := ports.TaskRecord{Summary: view.Task}
	w := ports.WatchdogSample{Task: task, At: now, Run: &run.Binding, ActivityAt: &earlier}
	last := func() any {
		return Watchdog(row, run, &w, nil, ports.ObserverReport{}, now)["last_progress_at"]
	}
	if last() != nil {
		t.Fatal("activity predating resume shown as current")
	}
	w.ActivityAt = &now
	if last() == nil {
		t.Fatal("bound activity time lost")
	}
	foreign := run.Binding
	foreign.RunID = other
	w.Run = &foreign
	if last() != nil {
		t.Fatal("earlier run supplied the progress timestamp")
	}
}

func testActivityCheckFallback(t *testing.T) {
	now := time.Now()
	page := &ports.ActivityPage{Summary: ports.LiveActivitySummary{ChecksTotal: 4, ChecksPassed: 3,
		CurrentAction: "past", LastEventAt: &now}, Events: []ports.ActivityEvent{{Summary: "past"}}}
	view := ports.StatusView{Activity: page}
	before := ActivityPage(view, now)
	if s := before.Summary; s.ChecksTotal != 4 || s.ChecksPassed != 0 || s.CurrentAction != "" ||
		s.LastEventAt != nil || len(before.Events) != 0 {
		t.Errorf("before first dispatch: %+v", before)
	}
	local := ports.TaskID("node-task")
	task := ports.TaskBinding{ID: "public", LocalTaskID: &local, Generation: new(ports.Generation(3))}
	view.Task.Task = task
	view.Run = &ports.RunRecord{Binding: ports.RunBinding{Task: task, RunID: "current", Attempt: 2}}
	view.Execution = ports.ExecutionView{Current: true, Source: "node_read"}
	page.Summary.Run = "previous"
	proof := ports.ProofRef{Source: ports.ProofHostCheck, Binding: ports.ProofBinding{
		TaskID: task.ID, RunID: &view.Run.Binding.RunID, Attempt: &view.Run.Binding.Attempt, Generation: task.Generation}}
	view.Criteria = []ports.CriterionEvidence{
		{Criterion: ports.Criterion{Kind: ports.CommandCriterion}, State: "passed", Source: &proof},
		{Criterion: ports.Criterion{Kind: ports.CommandCriterion}, State: "pending"},
	}
	current := ActivityPage(view, now)
	if s := current.Summary; s.Run != "current" || s.Attempt != 2 || s.ChecksTotal != 2 || s.ChecksPassed != 1 ||
		s.LastEventAt != nil || s.CurrentAction != "" || len(current.Events) != 0 {
		t.Errorf("old page suppressed current receipts: %+v", current)
	}
	view.Activity = nil
	proof.Binding.TaskID = local
	if s := ActivityPage(view, now).Summary; s.ChecksTotal != 2 || s.ChecksPassed != 1 {
		t.Errorf("matched node receipt missing: %+v", s)
	}
	valid := proof.Binding
	for _, change := range []func(*ports.ProofBinding){
		func(b *ports.ProofBinding) { b.TaskID = "other" },
		func(b *ports.ProofBinding) { b.RunID = new(ports.RunID("previous")) },
		func(b *ports.ProofBinding) { b.Generation = new(ports.Generation(2)) },
		func(b *ports.ProofBinding) { b.Attempt = new(ports.Attempt(1)) },
	} {
		proof.Binding = valid
		change(&proof.Binding)
		if s := ActivityPage(view, now).Summary; s.ChecksPassed != 0 || s.ChecksTotal != 2 {
			t.Fatalf("foreign receipt credited: %+v", proof.Binding)
		}
	}
	proof.Binding = valid
	view.Execution.Source = "cluster_snapshot"
	if s := ActivityPage(view, now).Summary; s.ChecksPassed != 0 {
		t.Fatalf("unconfirmed placement credited: %+v", s)
	}
}

func TestParentProgressEvidenceBinding(t *testing.T) {
	now := time.Unix(10000, 0).UTC()
	root := ports.TaskBinding{ID: "graph", Kind: ports.ParentTask}
	p := ports.ParentSnapshot{Task: root, Status: "running", Updated: now}
	add := func(name, state string) ports.ChildSnapshot {
		gen, run := ports.Generation(2), ports.RunID("run-"+name)
		return ports.ChildSnapshot{Task: ports.TaskBinding{ID: ports.TaskID(name), ChildName: name, Kind: ports.ChildTask,
			ParentID: &root.ID, Generation: &gen}, State: state, RunID: &run, Generation: gen}
	}
	up, down := add("baseline", "passed"), add("repair", "running")
	p.Definition.Children = []ports.ChildDefinition{{Name: "baseline"}, {Name: "repair", DependsOn: []string{"baseline"}}}
	up.Artifact = &ports.DependencyProduct{TaskID: up.Task.ID, RunID: *up.RunID, Generation: up.Generation,
		ProductID: ports.ProductID("product-" + strings.Repeat("1", 64))}
	p.Children = []ports.ChildSnapshot{up, down}
	receipt := func(at int64, run ports.RunID) map[string]any {
		return map[string]any{"parent_id": root.ID, "child_id": up.Task.ID, "type": "passed", "generation": up.Generation,
			"run_id": run, "product_id": up.Artifact.ProductID, "created_at": at}
	}
	p.Document, _ = json.Marshal(map[string]any{"receipt_outbox": map[string]any{"events": []any{
		receipt(9990, *up.RunID), receipt(9998, "old"), receipt(9000, *up.RunID),
	}}})
	check := func(t *testing.T, wantActivity bool) *ParentSummary {
		t.Helper()
		s := OverviewAt(p, nil, now).Summary
		if s.Primary.Member == nil || s.Primary.Member.TaskID != down.Task.ID || s.Primary.Status != "running" ||
			s.Primary.ProductID != "" || (s.Activity != nil) != wantActivity || s.Recent == nil ||
			s.Recent.Kind != "accepted_product" || s.Recent.Member.TaskID != up.Task.ID ||
			s.Recent.RunID == nil || *s.Recent.RunID != *up.RunID || s.Recent.ProductID != up.Artifact.ProductID || s.Recent.At.Unix() != 9990 {
			t.Fatalf("progress attached to the wrong child: %+v", s)
		}
		return s
	}
	check(t, false)
	edit := now.Add(-time.Second)
	sample := ports.WorkerActivity{Task: down.Task.ID, Generation: &down.Generation, Run: *down.RunID, At: now, WorktreeChangeAt: &edit}
	for _, id := range []ports.RunID{"old", *down.RunID} {
		sample.Run = id
		p.Children[1].Document, _ = json.Marshal(map[string]any{"worker_activity": sample})
		s := check(t, id == *down.RunID)
		if id == *down.RunID && (s.Primary.Kind != "activity" || len(s.Activity.Samples) != 1 ||
			s.Activity.Samples[0].RunID != id || s.Activity.Samples[0].WorktreeChangeAt == nil ||
			!s.Activity.Samples[0].WorktreeChangeAt.Equal(edit)) {
			t.Fatalf("worktree evidence misplaced: %+v", s)
		}
	}
	label := ParentSummaryText(OverviewAt(p, nil, now))
	if !strings.Contains(label, "recent accepted product baseline") || !strings.Contains(label, "worktree changed repair") {
		t.Fatalf("summary lost the producer or editor: %s", label)
	}
	history := []any{receipt(9990, *up.RunID)}
	for i := range 256 {
		history = append(history, map[string]any{"parent_id": root.ID, "child_id": down.Task.ID,
			"type": "blocked", "generation": i, "run_id": fmt.Sprintf("retry-%d", i), "created_at": 9991})
	}
	t.Run("product before 256 later settlements", func(t *testing.T) {
		p.Document, _ = json.Marshal(map[string]any{"receipt_outbox": map[string]any{"events": history}})
		s := check(t, true)
		if s.Recent.Generation == nil || *s.Recent.Generation != up.Generation || s.Primary.RunID == nil || *s.Primary.RunID != *down.RunID {
			t.Fatalf("producer or live run lost: %+v", s)
		}
	})
	t.Run("out of order older receipt in tail", func(t *testing.T) {
		events := append(history, receipt(9000, *up.RunID), receipt(9999, "prior"))
		p.Document, _ = json.Marshal(map[string]any{"receipt_outbox": map[string]any{"events": events}})
		s := check(t, true)
		if s.Recent.At.Unix() != 9990 || s.Primary.Kind != "activity" {
			t.Fatalf("later event displaced newer evidence: %+v", s)
		}
		visible := VisibleParent(p, func(h ports.ActionHint) bool { return h.Target.TaskID != up.Task.ID })
		if got := OverviewAt(visible, nil, now).Summary; got.Recent != nil {
			t.Fatalf("hidden producer leaked: %+v", got)
		}
	})
	p.Children[0].Generation++
	if s := OverviewAt(p, nil, now).Summary; s.Recent != nil || s.Primary.Kind != "activity" {
		t.Fatalf("prior generation receipt survived: %+v", s)
	}
}
