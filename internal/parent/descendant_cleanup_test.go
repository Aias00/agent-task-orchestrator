package parent

import (
	"context"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

type cleanupInspector struct {
	ports.ProcessInspector
	states map[ports.ProcessIdentity]ports.ProcessDisposition
}

func (p cleanupInspector) Inspect(_ context.Context, id ports.ProcessIdentity) (ports.ProcessObservation, error) {
	return ports.ProcessObservation{Identity: id, Disposition: p.states[id]}, nil
}

func TestCleanupChecksEveryLaunchAndKnownDescendant(t *testing.T) {
	executor := ports.ProcessIdentity{PID: 20, Birth: "executor"}
	worker := ports.ProcessIdentity{PID: 21, Birth: "worker"}
	check := ports.ProcessIdentity{PID: 22, Birth: "check"}
	live := ports.ProcessIdentity{PID: 23, Birth: "live"}
	unknown := ports.ProcessIdentity{PID: 24, Birth: "unknown"}
	reused := ports.ProcessIdentity{PID: 25, Birth: "reused"}
	gone := ports.ProcessIdentity{PID: 26, Birth: "gone"}
	inspector := cleanupInspector{states: map[ports.ProcessIdentity]ports.ProcessDisposition{
		executor: ports.ProcessExited, live: ports.ProcessLive, unknown: ports.ProcessUnknown,
		reused: ports.ProcessOther, gone: ports.ProcessAbsent,
	}}
	run := ports.RunRecord{State: ports.RunSettled, Executor: &executor, Binding: ports.RunBinding{RunID: "run"}}
	workerSample := ports.DescendantObservation{Version: 2, Task: "task", Parent: "parent", Run: "run", Executor: &executor,
		Start: 11, Leader: &worker, Partial: true, Gaps: []string{"sample_deadline"},
		Processes: []ports.ProcessIdentity{live, unknown, reused, gone}}
	checkExit := ports.DescendantObservation{Version: 2, Task: "task", Parent: "parent", Run: "run", Executor: &executor,
		Start: 12, Leader: &check, Reaped: true, NoForks: true}
	history := ports.DescendantHistory{
		Starts: []ports.DescendantStart{
			{ID: 11, Fingerprint: contract.RunProcessFingerprint("run", worker)},
			{ID: 12, Fingerprint: contract.RunProcessFingerprint("run", check)},
		},
		Observations: []ports.DescendantObservation{workerSample, checkExit},
	}
	cleanup := func() (ports.ParentDescendantEvidence, string) {
		return cleanupRunActivity(t.Context(), inspector, "parent", "task", 0, run, ports.DescendantCleanup{}, history)
	}
	evidence, reason := cleanup()
	if reason != "descendant_execution_unsettled" || evidence.Live != 1 || evidence.Unverified != 1 ||
		evidence.Replaced != 1 || evidence.Exited != 1 {
		t.Fatalf("wrong exact identity dispositions: %+v, %s", evidence, reason)
	}
	inspector.states[live] = ports.ProcessExited
	if _, reason = cleanup(); reason != "descendant_identity_unverified" {
		t.Fatalf("unknown identity did not keep worktree: %s", reason)
	}
	inspector.states[unknown] = ports.ProcessAbsent
	evidence, reason = cleanup()
	if reason != "descendant_coverage_incomplete" || len(evidence.Gaps) != 2 ||
		evidence.Gaps[0] != "child_reap_evidence_missing" || evidence.Gaps[1] != "sample_deadline" {
		t.Fatalf("check witness covered the separate worker launch: %+v, %s", evidence, reason)
	}
	workerExit := workerSample
	workerExit.Reaped = true
	history.Observations = []ports.DescendantObservation{workerSample, workerExit, checkExit}
	evidence, reason = cleanup()
	if reason != "descendant_coverage_incomplete" || len(evidence.Gaps) != 1 || evidence.Gaps[0] != "sample_deadline" {
		t.Fatalf("reaping the original group erased the gap: %+v, %s", evidence, reason)
	}
}
