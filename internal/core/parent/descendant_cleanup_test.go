package parent

import (
	"context"
	"slices"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type cleanupInspector struct {
	ports.ProcessInspector
	states map[ports.ProcessIdentity]ports.ProcessDisposition
}

type retirementGroupFixture struct {
	cleanupInspector
	pgid           int
	groups         map[int]struct{}
	snapshots      int
	lookups        []int
	recycledLeader ports.ProcessIdentity
	recycleOnProbe ports.ProcessIdentity
}

func (p *retirementGroupFixture) ProcessGroups(context.Context) (map[int]struct{}, error) {
	p.snapshots++
	return p.groups, nil
}

func (p *retirementGroupFixture) Members(_ context.Context, pgid int) ([]ports.ProcessIdentity, error) {
	p.lookups = append(p.lookups, pgid)
	if pgid == p.pgid {
		if p.recycleOnProbe.PID != 0 {
			p.recycledLeader = p.recycleOnProbe
		}
		return []ports.ProcessIdentity{{PID: pgid + 1, Birth: "survivor"}}, nil
	}
	return nil, nil
}

func (p *retirementGroupFixture) Inspect(ctx context.Context, id ports.ProcessIdentity) (ports.ProcessObservation, error) {
	if id == p.recycledLeader {
		return ports.ProcessObservation{Identity: id, Disposition: ports.ProcessOther, GroupID: &p.pgid}, nil
	}
	return p.cleanupInspector.Inspect(ctx, id)
}

func TestLegacyRetirementRefreshesHistoricalGroupCandidates(t *testing.T) {
	const firstPID, lastPID = 10000, 13000
	leader := ports.ProcessIdentity{PID: firstPID, Birth: "original"}
	p := &retirementGroupFixture{cleanupInspector: cleanupInspector{states: make(map[ports.ProcessIdentity]ports.ProcessDisposition)},
		pgid: leader.PID}
	sample := ports.DescendantObservation{Version: 1, Task: "task", Parent: "parent", Run: "run", Generation: 2, Partial: true}
	for pid := firstPID; pid < lastPID; pid++ {
		id := ports.ProcessIdentity{PID: pid, Birth: leader.Birth}
		p.states[id] = ports.ProcessAbsent
		sample.Processes = append(sample.Processes, id)
	}
	history := ports.DescendantHistory{Observations: []ports.DescendantObservation{sample}}
	run := ports.RunRecord{State: ports.RunSettled, Binding: ports.RunBinding{RunID: sample.Run}}
	check := func(want string) {
		t.Helper()
		inspector := retirementInspector(t.Context(), p)
		_, reason := cleanupRunActivity(t.Context(), inspector, sample.Parent, sample.Task, sample.Generation, run, ports.DescendantCleanup{}, history, true)
		if reason != want {
			t.Fatalf("cleanup returned %q, want %q", reason, want)
		}
	}
	check("")
	p.groups = map[int]struct{}{leader.PID: {}}
	check("descendant_group_unverified")
	p.recycleOnProbe = leader
	check("") // The PID was recycled between membership and identity checks.
	check("")
	if p.snapshots != 4 || !slices.Equal(p.lookups, []int{leader.PID, leader.PID}) {
		t.Fatalf("unexpected snapshot count or direct group lookups: %d, %v", p.snapshots, p.lookups)
	}
}

func (p cleanupInspector) Inspect(_ context.Context, id ports.ProcessIdentity) (ports.ProcessObservation, error) {
	return ports.ProcessObservation{Identity: id, Disposition: p.states[id]}, nil
}

func (p cleanupInspector) Members(context.Context, int) ([]ports.ProcessIdentity, error) {
	return nil, nil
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
		return cleanupRunActivity(t.Context(), inspector, "parent", "task", 0, run, ports.DescendantCleanup{}, history, false)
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

func TestLegacyRetirementRequiresBoundPartialHistory(t *testing.T) {
	unknownExecutor := ports.ProcessIdentity{PID: 20, Birth: "executor"}
	unknownDescendant := ports.ProcessIdentity{PID: 21, Birth: "descendant"}
	inspector := cleanupInspector{states: map[ports.ProcessIdentity]ports.ProcessDisposition{
		unknownExecutor: ports.ProcessUnknown, unknownDescendant: ports.ProcessUnknown,
	}}
	run := ports.RunRecord{State: ports.RunSettled, Executor: &unknownExecutor, Binding: ports.RunBinding{RunID: "run"}}
	sample := ports.DescendantObservation{Version: 1, Task: "task", Parent: "parent", Run: "run", Generation: 2,
		Partial: true, Processes: []ports.ProcessIdentity{unknownDescendant}}
	history := ports.DescendantHistory{Observations: []ports.DescendantObservation{sample}}
	check := func(retire bool) (ports.ParentDescendantEvidence, string) {
		t.Helper()
		return cleanupRunActivity(t.Context(), inspector, "parent", "task", 2, run, ports.DescendantCleanup{}, history, retire)
	}
	if _, reason := check(false); reason != "executor_identity_unverified" {
		t.Fatalf("normal cleanup accepted an unknown executor: %s", reason)
	}
	got, reason := check(true)
	if reason != "" || got.Coverage != "partial" || !got.ExecutorUnverified || got.Unverified != 1 {
		t.Fatalf("retirement failed to preserve unresolved identities: %+v, %s", got, reason)
	}
	inspector.states[unknownDescendant] = ports.ProcessLive
	if _, reason := check(true); reason != "descendant_execution_unsettled" {
		t.Fatalf("unknown executor hid a known live descendant: %s", reason)
	}
	inspector.states[unknownDescendant] = ports.ProcessAbsent
	inspector.states[unknownExecutor] = ports.ProcessExited
	history.Observations[0].Generation = 1
	if _, reason := check(true); reason != "descendant_ownership_unverified" {
		t.Fatalf("retirement accepted a sample from a different generation: %s", reason)
	}
	history.Observations = nil
	if _, reason := check(true); reason != "descendant_evidence_missing" {
		t.Fatalf("retirement accepted missing history: %s", reason)
	}
	history.Observations = []ports.DescendantObservation{sample}
	leader := ports.ProcessIdentity{PID: 22, Birth: "leader"}
	history.Starts = []ports.DescendantStart{{ID: 11, Fingerprint: contract.RunProcessFingerprint("run", leader)}}
	history.Observations = append(history.Observations, ports.DescendantObservation{Version: 2, Task: "task", Parent: "parent",
		Run: "run", Generation: 2, Executor: &unknownExecutor, Leader: &leader, Start: 11, Partial: true})
	if _, reason := check(true); reason != "descendant_coverage_incomplete" {
		t.Fatalf("retirement accepted incomplete per-launch evidence: %s", reason)
	}
}

func TestLegacyRetirementChecksUnknownLaunchIdentity(t *testing.T) {
	launch := ports.ProcessIdentity{PID: 20, Birth: "launch"}
	executor := ports.ProcessIdentity{PID: 21, Birth: "executor"}
	inspector := cleanupInspector{states: map[ports.ProcessIdentity]ports.ProcessDisposition{
		launch: ports.ProcessUnknown, executor: ports.ProcessAbsent,
	}}
	run := ports.RunRecord{State: ports.RunSettled, Kind: ports.RunHostGit, Binding: ports.RunBinding{RunID: "run"},
		Launch: &ports.LaunchObservation{Receipt: ports.LaunchReceipt{State: ports.EffectApplied, Process: &launch}}}
	sample := ports.DescendantObservation{Version: 1, Task: "task", Parent: "parent", Run: "run", Generation: 2, Partial: true}
	check := func(history ports.DescendantHistory, wantReason string) {
		t.Helper()
		got, reason := cleanupRunActivity(t.Context(), inspector, "parent", "task", 2, run, ports.DescendantCleanup{}, history, true)
		if reason != wantReason || !got.ExecutorUnverified || (reason == "" && got.Coverage != "partial") {
			t.Fatalf("unexpected launch identity evidence: %+v, %q (want %q)", got, reason, wantReason)
		}
	}
	check(ports.DescendantHistory{Observations: []ports.DescendantObservation{sample}}, "")
	check(ports.DescendantHistory{}, "executor_identity_unverified")
	sample.Partial = false
	check(ports.DescendantHistory{Observations: []ports.DescendantObservation{sample}}, "executor_identity_unverified")
	run.Executor = &executor
	sample.Partial = true
	check(ports.DescendantHistory{Observations: []ports.DescendantObservation{sample}}, "")
}
