package parent

import (
	"context"
	"slices"
	"sync"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func cleanupRunActivity(ctx context.Context, inspector ports.ProcessInspector, parent, task ports.TaskID,
	gen ports.Generation, run ports.RunRecord, stop ports.DescendantCleanup, history ports.DescendantHistory, retire bool) (ports.ParentDescendantEvidence, string) {
	out := ports.ParentDescendantEvidence{Run: run.Binding.RunID, Coverage: "unavailable"}
	if run.State != ports.RunSettled || run.Child != nil {
		return out, "member_execution_unsettled"
	}
	var launchProcess *ports.ProcessIdentity
	if retire && run.Launch != nil && run.Launch.Receipt.Process != nil &&
		(run.Executor == nil || *run.Launch.Receipt.Process != *run.Executor) {
		launchProcess = run.Launch.Receipt.Process
	}
	for _, process := range []*ports.ProcessIdentity{run.Executor, launchProcess} {
		if process == nil {
			continue
		}
		disposition, reason := cleanupExecutorActivity(ctx, inspector, *process, retire)
		if retire && disposition == ports.ProcessUnknown {
			out.ExecutorUnverified = true
		}
		if reason != "" {
			return out, reason
		}
		if !retire && disposition == ports.ProcessUnknown {
			return out, "executor_identity_unverified"
		}
	}
	if history.Invalid || stop.Run != "" && (stop.Run != out.Run || stop.Generation != gen || stop.Coverage == "binding_mismatch") {
		out.Coverage = "binding_mismatch"
		return out, "descendant_ownership_unverified"
	}
	if len(history.Observations) == 0 {
		if out.ExecutorUnverified {
			return out, "executor_identity_unverified"
		}
		rejected := run.Executor == nil && run.Launch != nil && !run.Launch.Claimed && run.Launch.Receipt.State == ports.EffectRejected
		if run.Kind == ports.RunHostGit || rejected {
			out.Coverage = "no_child_execution"
			return out, ""
		}
		return out, "descendant_evidence_missing"
	}

	launches := make(map[ports.EventID]ports.SHA256)
	for _, start := range history.Starts {
		launches[start.ID] = start.Fingerprint
	}
	type launchCoverage struct {
		reaped, noForks bool
		gaps            []string
	}
	sampled := make(map[ports.EventID]launchCoverage)
	ids := make(map[ports.ProcessIdentity]struct{})
	var legacyPartial bool
	last := history.Observations[len(history.Observations)-1]
	for _, sample := range history.Observations {
		if sample.Task != task || sample.Run != out.Run || sample.Parent != parent || sample.Generation != gen {
			out.Coverage = "binding_mismatch"
			return out, "descendant_ownership_unverified"
		}
		for _, id := range sample.Processes {
			ids[id] = struct{}{}
		}
		if sample.Version == 1 {
			legacyPartial = legacyPartial || sample.Partial
			continue
		}
		if sample.Leader == nil || sample.Executor == nil || run.Executor == nil || *sample.Executor != *run.Executor ||
			launches[sample.Start] != contract.RunProcessFingerprint(out.Run, *sample.Leader) || sampled[sample.Start].reaped {
			out.Coverage = "binding_mismatch"
			return out, "descendant_ownership_unverified"
		}
		launch := sampled[sample.Start]
		launch.gaps = append(launch.gaps, sample.Gaps...)
		launch.reaped, launch.noForks = sample.Reaped, sample.NoForks
		sampled[sample.Start] = launch
	}

	legacyRetirement := retire && len(sampled) == 0 && legacyPartial
	if out.ExecutorUnverified && !legacyRetirement {
		return out, "executor_identity_unverified"
	}
	if len(sampled) == 0 {
		// Version 1 predates per-launch receipts. Preserve the original
		// complete-sample contract, including a matching STOP witness.
		out.Coverage = "legacy_sampled"
		if stop.Run != "" && (stop.Unverified != 0 && !legacyRetirement ||
			stop.Coverage != "sampled" && stop.Coverage != "unobserved" && stop.Coverage != "partial") {
			return out, "descendant_ownership_unverified"
		}
		if !retire && !legacyPartial && stop.Coverage == "sampled" && stop.SampledAt != nil &&
			stop.SampledAt.Equal(last.At) && stop.Exited+stop.Replaced == len(last.Processes) && len(ids) == len(last.Processes) {
			out.Exited, out.Replaced = stop.Exited, stop.Replaced
			return out, ""
		}
	} else {
		out.Coverage = "terminal"
		for _, start := range history.Starts {
			launch := sampled[start.ID]
			if !launch.reaped {
				out.Gaps = append(out.Gaps, "child_reap_evidence_missing")
			}
			// A pre-dispatch kernel fork witness addresses only this launch.
			if !launch.noForks {
				out.Gaps = append(out.Gaps, launch.gaps...)
			}
		}
	}
	if legacyPartial {
		out.Gaps = append(out.Gaps, "legacy_sample_incomplete")
	}
	if len(out.Gaps) > 0 {
		slices.Sort(out.Gaps)
		out.Gaps = slices.Compact(out.Gaps)
		out.Coverage = "partial"
	}
	var liveGroup, unverifiedGroup bool
	for id := range ids {
		obs := cleanupObservation(ctx, inspector, id)
		if retire && needsCleanupGroupCheck(obs) {
			// Version 1 records identities without their groups. A sampled PID
			// may still name a live process group after its leader was reaped.
			var activity ports.ProcessDisposition
			obs, activity = cleanupGroupActivity(ctx, inspector, obs)
			liveGroup = liveGroup || activity == ports.ProcessLive
			unverifiedGroup = unverifiedGroup || activity == ports.ProcessUnknown
		}
		switch obs.Disposition {
		case ports.ProcessAbsent, ports.ProcessExited:
			out.Exited++
		case ports.ProcessOther:
			out.Replaced++
		case ports.ProcessLive:
			out.Live++
		default:
			out.Unverified++
		}
	}
	switch {
	case out.Live > 0 || liveGroup:
		return out, "descendant_execution_unsettled"
	case unverifiedGroup:
		return out, "descendant_group_unverified"
	case legacyRetirement:
		return out, ""
	case out.Unverified > 0:
		return out, "descendant_identity_unverified"
	case len(out.Gaps) > 0:
		return out, "descendant_coverage_incomplete"
	default:
		return out, ""
	}
}

func cleanupExecutorActivity(ctx context.Context, inspector ports.ProcessInspector, id ports.ProcessIdentity, retire bool) (ports.ProcessDisposition, string) {
	obs := cleanupObservation(ctx, inspector, id)
	if obs.Disposition == ports.ProcessLive {
		return obs.Disposition, "member_execution_unsettled"
	}
	if !retire || !needsCleanupGroupCheck(obs) {
		return obs.Disposition, ""
	}
	obs, activity := cleanupGroupActivity(ctx, inspector, obs)
	switch activity {
	case ports.ProcessLive:
		return obs.Disposition, "member_execution_unsettled"
	case ports.ProcessUnknown:
		return obs.Disposition, "executor_group_unverified"
	default:
		return obs.Disposition, ""
	}
}

func needsCleanupGroupCheck(obs ports.ProcessObservation) bool {
	if obs.Identity.PID <= 1 || obs.Disposition == ports.ProcessLive {
		return false
	}
	if obs.GroupID == nil {
		return true
	}
	return !(obs.Disposition == ports.ProcessOther && *obs.GroupID == obs.Identity.PID ||
		obs.Disposition == ports.ProcessExited && *obs.GroupID != obs.Identity.PID)
}

// cleanupGroupActivity reports whether the group has live members, is empty
// or reused, or cannot be checked or attributed to the recorded identity.
func cleanupGroupActivity(ctx context.Context, inspector ports.ProcessInspector, obs ports.ProcessObservation) (ports.ProcessObservation, ports.ProcessDisposition) {
	// A group can outlive its leader, including after the PID is reaped.
	// Check the leader again before attributing a nonempty listing to it.
	id := obs.Identity
	if inspector == nil {
		return obs, ports.ProcessUnknown
	}
	membersOf := inspector.Members
	if bulk, ok := inspector.(cleanupGroupInspector); ok && obs.Disposition != ports.ProcessExited {
		membersOf = bulk.historicalMembers
	}
	members, err := membersOf(ctx, id.PID)
	if err != nil {
		return obs, ports.ProcessUnknown
	}
	if len(members) == 0 {
		return obs, ports.ProcessAbsent
	}
	after := cleanupObservation(ctx, inspector, id)
	if after.Disposition == ports.ProcessLive {
		return after, ports.ProcessLive
	}
	if after.GroupID != nil && *after.GroupID == id.PID {
		switch after.Disposition {
		case ports.ProcessExited:
			return after, ports.ProcessLive
		case ports.ProcessOther:
			// A new leader has recycled the group ID.
			return after, ports.ProcessAbsent
		}
	}
	return after, ports.ProcessUnknown
}

type cleanupGroupInspector struct {
	ports.ProcessInspector
	snapshot func() (map[int]struct{}, error)
}

func retirementInspector(ctx context.Context, inspector ports.ProcessInspector) ports.ProcessInspector {
	if source, ok := inspector.(ports.ProcessGroupSnapshotter); ok {
		return cleanupGroupInspector{inspector, sync.OnceValues(func() (map[int]struct{}, error) {
			return source.ProcessGroups(ctx)
		})}
	}
	return inspector
}

func (p cleanupGroupInspector) historicalMembers(ctx context.Context, pgid int) ([]ports.ProcessIdentity, error) {
	groups, err := p.snapshot()
	if _, found := groups[pgid]; err == nil && !found {
		return nil, nil
	}
	return p.ProcessInspector.Members(ctx, pgid)
}

func cleanupObservation(ctx context.Context, inspector ports.ProcessInspector, id ports.ProcessIdentity) ports.ProcessObservation {
	unknown := ports.ProcessObservation{Identity: id, Disposition: ports.ProcessUnknown}
	if inspector == nil || id.PID <= 1 || id.Birth == "" {
		return unknown
	}
	o, err := inspector.Inspect(ctx, id)
	if err != nil || o.Identity != id {
		return unknown
	}
	switch o.Disposition {
	case ports.ProcessAbsent, ports.ProcessExited, ports.ProcessOther, ports.ProcessLive:
		return o
	default:
		return unknown
	}
}
