package parent

import (
	"context"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func cleanupRunActivity(ctx context.Context, inspector ports.ProcessInspector, parent, task ports.TaskID,
	gen ports.Generation, run ports.RunRecord, stop ports.DescendantCleanup, history ports.DescendantHistory) (ports.ParentDescendantEvidence, string) {
	out := ports.ParentDescendantEvidence{Run: run.Binding.RunID, Coverage: "unavailable"}
	if run.State != ports.RunSettled || run.Child != nil {
		return out, "member_execution_unsettled"
	}
	if run.Executor != nil {
		switch cleanupDisposition(ctx, inspector, *run.Executor) {
		case ports.ProcessLive:
			return out, "member_execution_unsettled"
		case ports.ProcessUnknown:
			return out, "executor_identity_unverified"
		}
	}
	if history.Invalid || stop.Run != "" && (stop.Run != out.Run || stop.Generation != gen || stop.Coverage == "binding_mismatch") {
		out.Coverage = "binding_mismatch"
		return out, "descendant_ownership_unverified"
	}
	if len(history.Observations) == 0 {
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

	if len(sampled) == 0 {
		// Version 1 predates per-launch receipts. Preserve the original
		// complete-sample contract, including a matching STOP witness.
		out.Coverage = "legacy_sampled"
		if stop.Run != "" && (stop.Unverified != 0 || stop.Coverage != "sampled" && stop.Coverage != "unobserved" && stop.Coverage != "partial") {
			return out, "descendant_ownership_unverified"
		}
		if !legacyPartial && stop.Coverage == "sampled" && stop.SampledAt != nil &&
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
	for id := range ids {
		switch cleanupDisposition(ctx, inspector, id) {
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
	case out.Live > 0:
		return out, "descendant_execution_unsettled"
	case out.Unverified > 0:
		return out, "descendant_identity_unverified"
	case len(out.Gaps) > 0:
		return out, "descendant_coverage_incomplete"
	default:
		return out, ""
	}
}

func cleanupDisposition(ctx context.Context, inspector ports.ProcessInspector, id ports.ProcessIdentity) ports.ProcessDisposition {
	if id.PID <= 1 || id.Birth == "" {
		return ports.ProcessUnknown
	}
	o, err := inspector.Inspect(ctx, id)
	if err != nil || o.Identity != id {
		return ports.ProcessUnknown
	}
	switch o.Disposition {
	case ports.ProcessAbsent, ports.ProcessExited, ports.ProcessOther, ports.ProcessLive:
		return o.Disposition
	default:
		return ports.ProcessUnknown
	}
}
