package presentation

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent/activity"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestTaskSurfaceStepProgress(t *testing.T) {
	now := time.Now()
	p := ports.ParentSnapshot{Task: ports.TaskBinding{ID: "parent", Kind: ports.ParentTask}, Status: "running", Epoch: 5}
	first, oldRun, remote := ports.RunID("first-run"), ports.RunID("old-run"), ports.RunID("remote-run")
	p.Children = []ports.ChildSnapshot{
		{Task: ports.TaskBinding{ID: "worker", Kind: ports.ChildTask, ParentID: &p.Task.ID}, Generation: 4, RunID: &first, State: "running"},
		{Task: ports.TaskBinding{ID: "remote", Kind: ports.ChildTask, ParentID: &p.Task.ID}, Generation: 8, RunID: &remote, State: "running"},
		{Task: ports.TaskBinding{ID: "waiting", Kind: ports.ChildTask, ParentID: &p.Task.ID}, State: "queued"},
	}
	binding, _ := parentactivity.Binding(p, p.Children[0])
	offline, _ := parentactivity.Binding(p, p.Children[1])
	old := binding
	old.Run = oldRun
	priorGeneration := binding
	priorGeneration.Generation--
	earlier, latest := now.Add(-2*time.Second), now.Add(-time.Second)
	before, after := 2, 3
	one := ports.MemberActivity{Binding: binding, At: earlier, Stage: "verify", Step: "checks", Attempt: 2, ChildLive: true,
		Scan: "complete", Worktree: contract.SHA256([]byte("private-worktree")),
		Checks: []ports.GoTestActivity{{Kind: ports.GoTestFullRace, LastEventAt: &earlier, PackagesPassed: &before}}}
	two := one
	two.At = latest
	two.Checks = []ports.GoTestActivity{{Kind: ports.GoTestFullRace, LastEventAt: &latest, PackagesPassed: &after}}
	dead := now.Add(-time.Minute)
	samples := []ports.MemberActivity{
		one, two, {Binding: old, At: now, Stage: "review", Step: "reviewer"}, {Binding: priorGeneration, At: now, Stage: "implement", Step: "worker"},
		{Binding: offline, At: dead, Stage: "review", Step: "reviewer"},
	}
	activity := parentactivity.Summary(p, samples, now)
	p.Activity = &activity
	project := func(p ports.ParentSnapshot) TaskSurface {
		return TaskSurfaceProjection(ports.StatusView{Task: ports.TaskSummary{Task: p.Task}, Parent: &p}, nil, false)
	}
	out := project(p)
	if out.AcceptanceProgress == nil || out.AcceptanceProgress.Passed != 0 || out.AcceptanceProgress.Total != 3 {
		t.Fatalf("wrong independent acceptance progress: %+v", out.AcceptanceProgress)
	}
	row := out.Members[0]
	got := row.Progress
	if got == nil || got.Stage != "verify" || got.Step != "checks" || got.Attempt != 2 ||
		row.Run == nil || *row.Run != first || row.Generation == nil || *row.Generation != binding.Generation ||
		len(got.GoTests) != 1 || got.GoTests[0].Commands != 1 || got.GoTests[0].PackagesPassed == nil ||
		*got.GoTests[0].PackagesPassed != after || !got.ObservedAt.Equal(latest) {
		t.Fatalf("latest sample did not update the bound step: %+v", got)
	}
	if got := out.Members[1].Progress; got == nil || got.State != "unknown" || got.Stage != "" || got.ObservedAt != nil ||
		out.Members[2].Progress != nil {
		t.Fatalf("missing observations were misrepresented: %+v", out.Members)
	}
	stageOnly := two
	stageOnly.Checks, stageOnly.Attempt = nil, 0
	summary := parentactivity.Summary(p, []ports.MemberActivity{stageOnly}, now)
	p.Activity = &summary
	if got := project(p).Members[0].Progress; got.Stage != "verify" || got.Step != "" ||
		got.Attempt != stageOnly.Attempt || len(got.GoTests) != 0 {
		t.Fatalf("new attempt reused an earlier step: %+v", got)
	}
	p.Children[1].State = "unknown"
	p.Children[1].Document, _ = json.Marshal(map[string]any{"last_known_state": map[string]any{
		"state": "running", "run_id": remote, "generation": offline.Generation, "at": dead,
	}})
	if got := project(p).Members[1].Progress; got.State != "unknown" || got.Stage != "" ||
		got.LastKnownState != "running" || got.LastKnownAt == nil || !got.LastKnownAt.Equal(dead) {
		t.Fatalf("offline member lost its last verified state: %+v", got)
	}
	// The previous summary can arrive alongside a new checkpoint.
	p.Activity = &activity
	p.Children[0].Generation++
	if got := project(p).Members[0].Progress; got == nil || got.State != "unknown" {
		t.Fatalf("old generation activity appeared current: %+v", got)
	}
	p.Children[0].Generation--
	p.Children[0].RunID = &oldRun
	if got := project(p).Members[0].Progress; got == nil || got.State != "unknown" {
		t.Fatalf("old run activity appeared current: %+v", got)
	}
	filtered := VisibleParent(p, func(a ports.ActionHint) bool { return a.Target.TaskID == "remote" })
	raw, err := json.Marshal(project(filtered))
	if err != nil || strings.Contains(string(raw), "first-run") || strings.Contains(string(raw), "packages_passed") {
		t.Fatalf("inaccessible member activity leaked: %s, %v", raw, err)
	}
}

func TestTaskSurfaceKeepsLaterLedgerStep(t *testing.T) {
	now := time.Now()
	run := ports.RunID("run-fixture")
	p := ports.ParentSnapshot{Task: ports.TaskBinding{ID: "parent", Kind: ports.ParentTask}, Status: "running"}
	member := ports.ChildSnapshot{Task: ports.TaskBinding{ID: "child", Kind: ports.ChildTask, ParentID: &p.Task.ID},
		Generation: 1, RunID: &run, State: "running"}
	member.Task.Generation = &member.Generation
	ledger := &ports.RunRecord{Binding: ports.RunBinding{Task: member.Task, RunID: run}, State: ports.RunRunning}
	member.Observation = &ports.StatusView{Task: ports.TaskSummary{Task: member.Task}, Run: ledger,
		Execution: ports.ExecutionView{Current: true, Activity: ports.ObservationWitnessed}}
	p.Children = []ports.ChildSnapshot{member}
	binding, _ := parentactivity.Binding(p, member)
	passed := 2
	sampledAt := now.Add(-time.Second)
	sample := ports.MemberActivity{Binding: binding, At: sampledAt, Stage: "verify", Step: "checks", Attempt: 1,
		ChildLive: true, Scan: "complete", Worktree: contract.SHA256([]byte("fixture")),
		Checks: []ports.GoTestActivity{{Kind: ports.GoTestFullRace, LastEventAt: &sampledAt, PackagesPassed: &passed}}}
	activity := parentactivity.Summary(p, []ports.MemberActivity{sample}, now)
	p.Activity = &activity
	for _, tc := range []struct {
		name, stage, step string
		attempt           ports.Attempt
		enriched          bool
	}{
		{"next stage", "review", "reviewer", 1, false},
		{"next attempt", "implement", "worker", 2, false},
		{"same stage across attempts", "verify", "checks", 2, false},
		{"step finished", "verify", "", 1, false},
		{"step has no witnessed attempt", "verify", "", 0, false},
		{"current stage unavailable", "", "", 0, false},
		{"same step", "verify", "checks", 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stage := parentactivity.RunStage{Run: run, ID: tc.stage, Attempt: tc.attempt}
			if tc.step != "" {
				stage.Steps = []parentactivity.RunStep{{Stage: tc.stage, ID: tc.step, State: "running", Attempt: tc.attempt}}
			} else if tc.attempt == 0 && tc.stage != "" {
				stage.Steps = []parentactivity.RunStep{{Stage: tc.stage, ID: "checks", State: "running"}}
			}
			ledger.Stage, _ = json.Marshal(stage)
			out := TaskSurfaceProjection(ports.StatusView{Task: ports.TaskSummary{Task: p.Task}, Parent: &p}, nil, false)
			got := out.Members[0].Progress
			if got == nil || got.Stage != tc.stage || got.Step != tc.step || got.Attempt != tc.attempt {
				t.Fatalf("host sample replaced the ledger step: %+v", got)
			}
			if tc.enriched {
				if got.Source != "execution_host" || got.ChildProcess != "running" || len(got.GoTests) != 1 ||
					got.GoTests[0].PackagesPassed == nil || *got.GoTests[0].PackagesPassed != passed {
					t.Fatalf("matching sample lost process and check evidence: %+v", got)
				}
			} else if got.Source != "run_ledger" || got.ChildProcess != "" || len(got.GoTests) != 0 || got.ObservedAt != nil {
				t.Fatalf("earlier sample enriched a different ledger step: %+v", got)
			}
		})
	}
	t.Run("settled after sampling", func(t *testing.T) {
		// The parent has yet to reconcile the settled run. Its earlier sample
		// is still fresh, and the ledger retains the last stage for history.
		ledger.State = ports.RunSettled
		ledger.Stage = json.RawMessage(`{"stage_id":"verify","turn":1,"steps":[{"stage_id":"verify","step_id":"checks","state":"running","attempts":1}]}`)
		ledger.FinishedAt = &now
		member.Observation.Execution = ports.ExecutionView{Current: true, Explanation: ports.Explanation{State: "idle"}}
		out := TaskSurfaceProjection(ports.StatusView{Task: ports.TaskSummary{Task: p.Task}, Parent: &p}, nil, false)
		row := out.Members[0]
		got := row.Progress
		if got == nil || got.State != "settled" || got.Source != "run_ledger" || got.Stage != "" || got.Step != "" ||
			got.ObservedAt == nil || !got.ObservedAt.Equal(now) ||
			got.Attempt != 0 || got.ChildProcess != "" || got.GoTestEvidence != "" || len(got.GoTests) != 0 {
			t.Fatalf("settled run showed current activity: %+v", got)
		}
		if row.Status != "running" || row.Reason == "HOST_CHECKS_RUNNING" || row.Phase == "host_checks" || out.AcceptanceProgress.Passed != 0 {
			t.Fatalf("settled run produced an incorrect task or acceptance state: %+v", row)
		}
	})
	t.Run("ignores an unrelated settlement", func(t *testing.T) {
		ledger.State = ports.RunSettled
		otherGeneration := member.Generation + 1
		otherTask := member.Task
		otherTask.ID = "other-child"
		newGeneration := member.Task
		newGeneration.Generation = &otherGeneration
		for _, b := range []ports.RunBinding{
			{Task: otherTask, RunID: run},
			{Task: member.Task, RunID: "other-run"},
			{Task: newGeneration, RunID: run},
		} {
			ledger.Binding = b
			out := TaskSurfaceProjection(ports.StatusView{Task: ports.TaskSummary{Task: p.Task}, Parent: &p}, nil, false)
			got := out.Members[0].Progress
			if got == nil || got.Source != "execution_host" || got.Stage != "verify" || got.Step != "checks" || got.ChildProcess != "running" {
				t.Fatalf("unrelated ledger binding %+v hid the current sample: %+v", b, got)
			}
		}
	})
}
