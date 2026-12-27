package parent

import (
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestTerminalCleanupRecheck(t *testing.T) {
	parent := ports.TaskID("task-00000000000000000000000000000001")
	task := ports.TaskBinding{ID: "task-00000000000000000000000000000002", ParentID: &parent}
	gen := ports.Generation(1)
	task.Generation = &gen
	runID := ports.RunID("run-00000000000000000000000000000003")
	executor := ports.ProcessIdentity{PID: 40, Birth: string(contract.SHA256([]byte("executor")))}
	launcher := ports.ProcessIdentity{PID: 41, Birth: string(contract.SHA256([]byte("launcher")))}
	leader := ports.ProcessIdentity{PID: 42, Birth: string(contract.SHA256([]byte("leader")))}
	sampled := ports.ProcessIdentity{PID: 43, Birth: string(contract.SHA256([]byte("sampled")))}
	spec := contract.SHA256([]byte("spec"))
	scope := contract.RunEnvironmentScope(task, runID)
	start, finish := time.Unix(1, 0), time.Unix(10, 0)
	outcome := "completed"
	run := ports.RunRecord{Binding: ports.RunBinding{RunID: runID, Task: task}, State: ports.RunSettled,
		Outcome: &outcome, StartedAt: &start, FinishedAt: &finish, Executor: &executor,
		Preparation: &ports.RunPreparationMode{Generation: &gen},
		Launch: &ports.LaunchObservation{Claimed: true, Intent: ports.LaunchIntent{Run: ports.RunBinding{RunID: runID},
			Spec: spec, Token: contract.SHA256([]byte("token")), Launcher: launcher}},
	}
	history := func() ports.DescendantHistory {
		return ports.DescendantHistory{
			Prepared: 1, Reserved: 2, Claimed: 3, Settled: 7, Owner: &executor, Outcome: outcome,
			Starts: []ports.DescendantStart{{ID: 4, Scope: scope, Fingerprint: contract.RunProcessFingerprint(runID, leader)}},
			Observations: []ports.DescendantObservation{{Version: 2, Task: task.ID, Parent: parent, Run: runID,
				Generation: gen, At: time.Unix(3, 0), Partial: true, Processes: []ports.ProcessIdentity{sampled},
				Start: 4, Leader: &leader, Executor: &executor, Reaped: true, Gaps: []string{"leader_exited_during_sample"}}},
			ObservationIDs: []ports.EventID{5},
			Closeouts: []ports.DescendantCloseout{{ID: 6, Process: ports.RunProcessEvent{Start: 4, Version: 1, Scope: scope,
				Source: "executor_cleanup", Disposition: ports.ProcessExited}}},
		}
	}
	for _, tc := range []struct {
		name string
		edit func(*ports.RunRecord, *ports.DescendantHistory)
		want string
	}{
		{"complete closeout", func(*ports.RunRecord, *ports.DescendantHistory) {}, ""},
		{"missing owner", func(_ *ports.RunRecord, h *ports.DescendantHistory) { h.Owner = nil }, "terminal_launch_evidence_unverified"},
		{"unclaimed launch", func(r *ports.RunRecord, _ *ports.DescendantHistory) {
			launch := *r.Launch
			launch.Claimed = false
			r.Launch = &launch
		}, "terminal_launch_evidence_unverified"},
		{"missing requester identity", func(r *ports.RunRecord, _ *ports.DescendantHistory) {
			launch := *r.Launch
			launch.Intent.Launcher = ports.ProcessIdentity{}
			r.Launch = &launch
		}, "terminal_launch_evidence_unverified"},
		{"missing settlement", func(_ *ports.RunRecord, h *ports.DescendantHistory) { h.Settled = 0 }, "terminal_launch_evidence_unverified"},
		{"unknown launch", func(r *ports.RunRecord, _ *ports.DescendantHistory) {
			launch := *r.Launch
			launch.Receipt.State = ports.EffectUnknown
			r.Launch = &launch
		}, "terminal_launch_evidence_unverified"},
		{"different launched executor", func(r *ports.RunRecord, _ *ports.DescendantHistory) {
			launch := *r.Launch
			launch.Receipt = ports.LaunchReceipt{State: ports.EffectApplied, Process: &sampled}
			r.Launch = &launch
		}, "terminal_launch_evidence_unverified"},
		{"no child closeout", func(_ *ports.RunRecord, h *ports.DescendantHistory) { h.Closeouts = nil }, "terminal_run_evidence_unverified"},
		{"unknown child closeout", func(_ *ports.RunRecord, h *ports.DescendantHistory) {
			h.Closeouts[0].Process.Disposition = ports.ProcessUnknown
		}, "terminal_child_closeout_unverified"},
		{"unreaped", func(_ *ports.RunRecord, h *ports.DescendantHistory) { h.Observations[0].Reaped = false }, "terminal_child_closeout_unverified"},
		{"foreign start", func(_ *ports.RunRecord, h *ports.DescendantHistory) { h.Starts[0].Scope = "" }, "terminal_child_closeout_unverified"},
		{"foreign generation", func(_ *ports.RunRecord, h *ports.DescendantHistory) { h.Observations[0].Generation++ }, "terminal_sample_binding_unverified"},
		{"sample after closeout", func(_ *ports.RunRecord, h *ports.DescendantHistory) { h.ObservationIDs[0] = 6 }, "terminal_sample_binding_unverified"},
		{"cross-category event reuse", func(_ *ports.RunRecord, h *ports.DescendantHistory) { h.Starts[0].ID = 6 }, "terminal_child_closeout_unverified"},
		{"closeout after settlement", func(_ *ports.RunRecord, h *ports.DescendantHistory) { h.Closeouts[0].ID = 7 }, "terminal_child_closeout_unverified"},
		{"start before claim", func(_ *ports.RunRecord, h *ports.DescendantHistory) { h.Starts[0].ID = 2 }, "terminal_child_closeout_unverified"},
		{"unsupported gap", func(_ *ports.RunRecord, h *ports.DescendantHistory) {
			h.Observations[0].Gaps = []string{"retained_identity_limit"}
		}, "descendant_coverage_incomplete"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, record := history(), run
			tc.edit(&record, &h)
			review := terminalCleanupReview{processes: make(map[ports.ProcessIdentity]struct{})}
			if reason := review.verifyRun(task, gen, spec, record, h); reason != tc.want {
				t.Fatalf("got %q, want %q", reason, tc.want)
			}
		})
	}
	run.Launch.Receipt = ports.LaunchReceipt{State: ports.EffectApplied, Process: &executor}
	review := terminalCleanupReview{processes: make(map[ports.ProcessIdentity]struct{})}
	if reason := review.verifyRun(task, gen, spec, run, history()); reason != "" {
		t.Fatal(reason)
	}
	inspector := &retirementGroupFixture{cleanupInspector: cleanupInspector{states: make(map[ports.ProcessIdentity]ports.ProcessDisposition)},
		pgid: leader.PID, groups: map[int]struct{}{leader.PID: {}}}
	for _, id := range []ports.ProcessIdentity{launcher, executor, leader, sampled} {
		inspector.states[id] = ports.ProcessAbsent
	}
	check := func(want string) {
		t.Helper()
		if reason := review.checkProcesses(t.Context(), retirementInspector(t.Context(), inspector)); reason != want {
			t.Fatalf("got %q, want %q", reason, want)
		}
	}
	check("terminal_process_group_unverified")
	inspector.groups = nil
	check("")
	inspector.states[sampled] = ports.ProcessUnknown
	check("terminal_process_identity_unverified")
	inspector.states[sampled] = ports.ProcessAbsent
	inspector.states[launcher] = ports.ProcessLive
	check("")
	inspector.states[executor] = ports.ProcessLive
	check("terminal_process_still_live")
	inspector.states[executor] = ports.ProcessAbsent
	inspector.states[leader] = ports.ProcessLive
	check("terminal_process_still_live")
}

func TestTerminalCleanupRejectsOutOfOrderStarts(t *testing.T) {
	parent := ports.TaskID("task-00000000000000000000000000000001")
	task := ports.TaskBinding{ID: "task-00000000000000000000000000000002", ParentID: &parent}
	gen := ports.Generation(1)
	task.Generation = &gen
	runID := ports.RunID("run-00000000000000000000000000000003")
	executor := ports.ProcessIdentity{PID: 40, Birth: string(contract.SHA256([]byte("executor")))}
	launcher := ports.ProcessIdentity{PID: 41, Birth: string(contract.SHA256([]byte("launcher")))}
	leader := ports.ProcessIdentity{PID: 42, Birth: string(contract.SHA256([]byte("leader")))}
	sampled := ports.ProcessIdentity{PID: 43, Birth: string(contract.SHA256([]byte("sampled")))}
	spec := contract.SHA256([]byte("spec"))
	scope := contract.RunEnvironmentScope(task, runID)
	start, finish := time.Unix(1, 0), time.Unix(10, 0)
	outcome := "completed"
	run := ports.RunRecord{Binding: ports.RunBinding{RunID: runID, Task: task}, State: ports.RunSettled,
		Outcome: &outcome, StartedAt: &start, FinishedAt: &finish, Executor: &executor,
		Preparation: &ports.RunPreparationMode{Generation: &gen},
		Launch: &ports.LaunchObservation{Claimed: true, Intent: ports.LaunchIntent{Run: ports.RunBinding{RunID: runID},
			Spec: spec, Token: contract.SHA256([]byte("token")), Launcher: launcher}},
	}
	first := ports.DescendantStart{ID: 4, Scope: scope, Fingerprint: contract.RunProcessFingerprint(runID, leader)}
	second := ports.DescendantStart{ID: 8, Scope: scope, Fingerprint: first.Fingerprint}
	firstObservation := ports.DescendantObservation{Version: 2, Task: task.ID, Parent: parent, Run: runID, Generation: gen,
		At: time.Unix(3, 0), Processes: []ports.ProcessIdentity{sampled}, Start: first.ID, Leader: &leader, Executor: &executor, Reaped: true}
	secondObservation := firstObservation
	secondObservation.Start = second.ID
	history := ports.DescendantHistory{Prepared: 1, Reserved: 2, Claimed: 3, Settled: 12, Owner: &executor, Outcome: outcome,
		Starts: []ports.DescendantStart{second, first}, Observations: []ports.DescendantObservation{firstObservation, secondObservation},
		ObservationIDs: []ports.EventID{5, 9}, Closeouts: []ports.DescendantCloseout{
			{ID: 6, Process: ports.RunProcessEvent{Start: first.ID, Version: 1, Scope: scope, Source: "executor_cleanup", Disposition: ports.ProcessExited}},
			{ID: 10, Process: ports.RunProcessEvent{Start: second.ID, Version: 1, Scope: scope, Source: "executor_cleanup", Disposition: ports.ProcessExited}},
		}}
	review := terminalCleanupReview{processes: make(map[ports.ProcessIdentity]struct{})}
	if reason := review.verifyRun(task, gen, spec, run, history); reason != "terminal_child_closeout_unverified" {
		t.Fatalf("got %q, want out-of-order start rejection", reason)
	}
}
