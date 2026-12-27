package presentation

import (
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/parent/activity"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type TaskAcceptanceProgress struct {
	Passed      int  `json:"passed"`
	Total       int  `json:"total"`
	VisibleOnly bool `json:"visible_only,omitempty"`
}

type TaskProgress struct {
	State          string              `json:"state"`
	Stage          string              `json:"stage,omitempty"`
	Step           string              `json:"step,omitempty"`
	Attempt        ports.Attempt       `json:"attempt,omitempty"`
	ObservedAt     *time.Time          `json:"observed_at,omitempty"`
	Source         string              `json:"source,omitempty"`
	LastKnownState string              `json:"last_known_state,omitempty"`
	LastKnownAt    *time.Time          `json:"last_known_at,omitempty"`
	ChildProcess   string              `json:"child_process,omitempty"`
	GoTestEvidence string              `json:"go_test_evidence,omitempty"`
	GoTests        []TaskProgressCheck `json:"go_tests,omitempty"`
}

type TaskProgressCheck struct {
	ports.GoTestActivity
	Commands int `json:"commands"`
}

func matchesProgressRun(run *ports.RunRecord, task ports.TaskID, id *ports.RunID, generation *ports.Generation) bool {
	return run != nil && id != nil && run.Binding.Task.ID == task && run.Binding.RunID == *id &&
		record.Equal(run.Binding.Task.Generation, generation)
}

func currentRunProgress(row TaskSurfaceRow, view ports.StatusView) *TaskProgress {
	if row.Kind == ports.ParentTask || row.Stopped || row.Status != "running" && row.Status != "unknown" {
		return nil
	}
	if matchesProgressRun(view.Run, row.ID, row.Run, row.Generation) {
		if view.Run.State == ports.RunSettled {
			return &TaskProgress{State: string(ports.RunSettled), Source: "run_ledger", ObservedAt: view.Run.FinishedAt}
		}
		if view.Run.State == ports.RunRunning && view.Execution.Current && view.Execution.Activity == ports.ObservationWitnessed {
			stage := parentactivity.ReadStage(view.Run.Stage, view.Run.Binding.RunID)
			if stage.ID != "" {
				return &TaskProgress{State: "observed", Stage: stage.ID, Step: stage.CurrentStep(), Attempt: stage.Attempt,
					Source: "run_ledger"}
			}
			return &TaskProgress{State: "unknown", Source: "run_ledger"}
		}
	}
	return &TaskProgress{State: "unknown"}
}

func applyMemberProgress(row *TaskSurfaceRow, member ports.ChildSnapshot, sample ports.MemberActivitySummary, now time.Time) {
	if row.Progress == nil || row.Progress.State == string(ports.RunSettled) {
		return
	}
	if !record.Equal(row.Run, member.RunID) || !record.Equal(row.Generation, &member.Generation) {
		return
	}
	if member.State == "unknown" {
		row.Progress.LastKnownState, row.Progress.LastKnownAt = lastKnownMemberState(member)
		return
	}
	if member.State != "running" || member.RunID == nil {
		return
	}
	if sample.TaskID == row.ID && sample.Run == *member.RunID && sample.Generation == member.Generation &&
		!sample.ObservedAt.IsZero() && now.Sub(sample.ObservedAt) >= -2*time.Second && now.Sub(sample.ObservedAt) <= ports.ActivityFreshness {
		// The ledger is read after sampling. An earlier step in the same run may
		// still have a fresh sample with live process and check evidence.
		if progress := row.Progress; progress.Source == "run_ledger" &&
			(progress.Stage != sample.Stage || progress.Attempt != sample.Attempt || progress.Step != sample.Step) {
			return
		}
		state := "unknown"
		if sample.Stage != "" {
			state = "observed"
		}
		row.Progress = &TaskProgress{State: state, Stage: sample.Stage, Step: sample.Step,
			Attempt: sample.Attempt, ObservedAt: &sample.ObservedAt, Source: "execution_host",
			ChildProcess: sample.ChildProcess, GoTestEvidence: sample.GoTestEvidence}
		for _, kind := range []ports.GoTestKind{ports.GoTestFullRace, ports.GoTestFocused} {
			check := TaskProgressCheck{GoTestActivity: ports.GoTestActivity{Kind: kind}}
			reports := 0
			for _, test := range sample.GoTests {
				if test.Kind == kind {
					check.Commands++
					if test.LastEventAt != nil {
						reports++
						check.GoTestActivity = test
					}
				}
			}
			if reports > 1 {
				check.LastEventAt, check.PackagesPassed = nil, nil
			}
			if check.Commands > 0 {
				row.Progress.GoTests = append(row.Progress.GoTests, check)
			}
		}
		return
	}
	if sample, ok := currentWorkerActivity(member, now); ok && row.Progress.State == "unknown" {
		row.Progress = &TaskProgress{State: "unknown", Source: "checkpoint_sample", ObservedAt: &sample.At}
	}
}
