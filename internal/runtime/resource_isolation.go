package runtime

import (
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

// ExtractResourceSpans projects worker, reviewer, and host-check intervals from
// stored ledger events for read-only resource observation. Missing queue events
// remain nil (never guessed as zero or inferred as CPU/memory exhaustion).
func ExtractResourceSpans(
	events []ports.Event,
	nodeID ports.NodeID,
	projectID ports.ProjectID,
	repo ports.RepoAlias,
	executionUnknown bool,
) []ports.ResourceTraceSpan {
	type openSpan struct {
		taskID ports.TaskID
		stage  ports.ResourceStage
		start  time.Time
	}
	open := map[ports.EventID]openSpan{}
	var spans []ports.ResourceTraceSpan
	seenEvents := map[ports.EventID]bool{}

	for _, e := range events {
		if e.Ref.ID != 0 {
			if seenEvents[e.Ref.ID] {
				continue
			}
			seenEvents[e.Ref.ID] = true
		}
		switch e.Kind {
		case "worker_dispatch_open":
			open[e.Ref.ID] = openSpan{taskID: e.Ref.TaskID, stage: ports.ResourceStageWorker, start: e.OccurredAt}
		case "worker_dispatch_resolved":
			var d struct {
				DispatchID ports.EventID `json:"dispatch_id"`
				State      string        `json:"state"`
			}
			if json.Unmarshal(e.Detail, &d) == nil {
				if os, ok := open[d.DispatchID]; ok {
					s, end := os.start, e.OccurredAt
					spans = append(spans, ports.ResourceTraceSpan{
						TaskID:        os.taskID,
						ProjectID:     projectID,
						Repo:          repo,
						NodeID:        nodeID,
						Stage:         os.stage,
						StartedAt:     &s,
						EndedAt:       &end,
						UnknownPinned: d.State == "unknown",
					})
					delete(open, d.DispatchID)
				}
			}
		case "verification_dispatch_open":
			var d struct {
				Source string `json:"source"`
			}
			stage := ports.ResourceStageHostCheck
			if json.Unmarshal(e.Detail, &d) == nil && d.Source == "reviewer" {
				stage = ports.ResourceStageReviewer
			}
			open[e.Ref.ID] = openSpan{taskID: e.Ref.TaskID, stage: stage, start: e.OccurredAt}
		case "verification_dispatch_resolved", "checks_finished":
			var d struct {
				DispatchID ports.EventID `json:"dispatch_id"`
			}
			if json.Unmarshal(e.Detail, &d) == nil {
				if os, ok := open[d.DispatchID]; ok {
					s, end := os.start, e.OccurredAt
					spans = append(spans, ports.ResourceTraceSpan{
						TaskID:    os.taskID,
						ProjectID: projectID,
						Repo:      repo,
						NodeID:    nodeID,
						Stage:     os.stage,
						StartedAt: &s,
						EndedAt:   &end,
					})
					delete(open, d.DispatchID)
				}
			}
		}
	}

	// Unresolved open spans keep StartedAt with EndedAt == nil; if execution is
	// unknown, preserve the capacity reservation explicitly.
	for _, os := range open {
		s := os.start
		spans = append(spans, ports.ResourceTraceSpan{
			TaskID:        os.taskID,
			ProjectID:     projectID,
			Repo:          repo,
			NodeID:        nodeID,
			Stage:         os.stage,
			StartedAt:     &s,
			UnknownPinned: executionUnknown,
		})
	}
	return spans
}

// ObserveResourceUsage aggregates observed spans by (node, stage) and (project, stage).
// Standalone tasks without a ProjectID remain countable independently, and missing
// queue timestamps are reported explicitly rather than treated as 0s.
func ObserveResourceUsage(spans []ports.ResourceTraceSpan) ports.ResourceObservationReport {
	var report ports.ResourceObservationReport
	standaloneTasks := map[ports.TaskID]bool{}

	type groupKey struct {
		node    ports.NodeID
		project ports.ProjectID
		stage   ports.ResourceStage
	}
	byNode := map[groupKey][]ports.ResourceTraceSpan{}
	byProj := map[groupKey][]ports.ResourceTraceSpan{}

	for _, s := range spans {
		if s.EnqueuedAt == nil {
			report.MissingQueueEvents++
		}
		if s.UnknownPinned {
			report.UnknownCapacityReservations++
		}
		if s.ProjectID == "" {
			standaloneTasks[s.TaskID] = true
		} else {
			pk := groupKey{project: s.ProjectID, stage: s.Stage}
			byProj[pk] = append(byProj[pk], s)
		}
		nk := groupKey{node: s.NodeID, stage: s.Stage}
		byNode[nk] = append(byNode[nk], s)
	}
	report.StandaloneTasks = len(standaloneTasks)

	summarize := func(node ports.NodeID, project ports.ProjectID, stage ports.ResourceStage, list []ports.ResourceTraceSpan) ports.ResourceStageObservation {
		obs := ports.ResourceStageObservation{
			NodeID:      node,
			ProjectID:   project,
			Stage:       stage,
			SampleCount: len(list),
		}
		var queueSum float64
		var queueKnown int
		type edge struct {
			at    time.Time
			delta int
		}
		var edges []edge
		for _, s := range list {
			if s.UnknownPinned {
				obs.UnknownReservedSlots++
			}
			if s.EnqueuedAt != nil && s.StartedAt != nil && !s.StartedAt.Before(*s.EnqueuedAt) {
				queueSum += s.StartedAt.Sub(*s.EnqueuedAt).Seconds()
				queueKnown++
			} else {
				obs.QueueWaitUnknown++
			}
			if s.StartedAt != nil && s.EndedAt != nil && !s.EndedAt.Before(*s.StartedAt) {
				obs.RunSeconds += s.EndedAt.Sub(*s.StartedAt).Seconds()
				edges = append(edges, edge{at: *s.StartedAt, delta: 1}, edge{at: *s.EndedAt, delta: -1})
			} else {
				obs.MissingRunBounds++
			}
		}
		if queueKnown > 0 {
			obs.QueueWaitSeconds = &queueSum
		}
		slices.SortFunc(edges, func(a, b edge) int {
			if c := a.at.Compare(b.at); c != 0 {
				return c
			}
			return cmp.Compare(a.delta, b.delta) // endings (-1) before simultaneous starts (+1)
		})
		cur := 0
		for _, e := range edges {
			cur += e.delta
			if cur > obs.PeakConcurrency {
				obs.PeakConcurrency = cur
			}
		}
		return obs
	}

	for k, list := range byNode {
		report.ByNodeStage = append(report.ByNodeStage, summarize(k.node, "", k.stage, list))
	}
	slices.SortFunc(report.ByNodeStage, func(a, b ports.ResourceStageObservation) int {
		if c := cmp.Compare(a.NodeID, b.NodeID); c != 0 {
			return c
		}
		return cmp.Compare(a.Stage, b.Stage)
	})

	for k, list := range byProj {
		report.ByProjectStage = append(report.ByProjectStage, summarize("", k.project, k.stage, list))
	}
	slices.SortFunc(report.ByProjectStage, func(a, b ports.ResourceStageObservation) int {
		if c := cmp.Compare(a.ProjectID, b.ProjectID); c != 0 {
			return c
		}
		return cmp.Compare(a.Stage, b.Stage)
	})
	return report
}

// SimulateResourcePolicy runs a deterministic, zero-side-effect discrete-event
// simulation of a workload under one candidate policy.
//
// Invariants preserved:
//   - UnknownPinned items permanently hold their capacity reservation (never reallocated).
//   - Concurrency slots, provider token quota, and cost budget are evaluated independently.
//   - STOP, evidence reads, and reconciliation channels are never throttled.
func SimulateResourcePolicy(workload []ports.ResourceWorkloadItem, policy ports.ResourceSimPolicy) ports.ResourceSimSummary {
	summary := ports.ResourceSimSummary{
		PolicyName:                policy.Name,
		ControlChannelsUnaffected: true,
	}
	capacity := max(1, policy.NodeCapacity)

	type pendingItem struct {
		item ports.ResourceWorkloadItem
		idx  int
	}
	type runningItem struct {
		item  ports.ResourceWorkloadItem
		endAt float64
	}

	var queue []pendingItem
	pinned := 0
	for i, w := range workload {
		if w.UnknownPinned {
			pinned++
			continue
		}
		queue = append(queue, pendingItem{item: w, idx: i})
	}
	summary.UnknownPinnedReserved = pinned
	slices.SortFunc(queue, func(a, b pendingItem) int {
		if c := cmp.Compare(a.item.SubmitAtSec, b.item.SubmitAtSec); c != 0 {
			return c
		}
		return cmp.Compare(a.idx, b.idx)
	})

	effectiveCap := max(0, capacity-pinned)
	var running []runningItem
	usedTokens := int64(0)
	usedCost := 0.0

	type projAcc struct {
		completed     int
		quotaDeferred int
		budgetBlocked int
		waitSum       float64
		maxWait       float64
	}
	projStats := map[ports.ProjectID]*projAcc{}
	ensureProj := func(p ports.ProjectID) *projAcc {
		if a, ok := projStats[p]; ok {
			return a
		}
		a := &projAcc{}
		projStats[p] = a
		return a
	}

	now := 0.0
	if len(queue) > 0 {
		now = queue[0].item.SubmitAtSec
	}
	startOfSim := now
	busySlotSeconds := 0.0

	canDispatch := func(w ports.ResourceWorkloadItem) (ok bool, reason string) {
		// Independent check 1: provider token quota (never mixed with host slots).
		if policy.MaxProviderTokens != nil && w.ProviderTokens != nil && usedTokens+*w.ProviderTokens > *policy.MaxProviderTokens {
			return false, "quota"
		}
		// Independent check 2: cost budget (never mixed with host slots).
		if policy.MaxEstimatedCost != nil && w.EstimatedCost != nil && usedCost+*w.EstimatedCost > *policy.MaxEstimatedCost {
			return false, "budget"
		}
		// Independent check 3: host concurrency capacity (minus EXECUTION_UNKNOWN pinned slots).
		if len(running) >= effectiveCap {
			return false, "capacity"
		}
		// Acceptance reserve protects host_check / reviewer lanes from worker starvation.
		isAcceptance := w.Stage == ports.ResourceStageHostCheck || w.Stage == ports.ResourceStageReviewer
		if !isAcceptance && policy.AcceptanceReserve > 0 {
			if effectiveCap-len(running) <= policy.AcceptanceReserve {
				return false, "reserve"
			}
		}
		// Heavy check concurrency cap.
		if w.HeavyCheck && policy.HeavyCheckLimit > 0 {
			heavyRunning := 0
			for _, r := range running {
				if r.item.HeavyCheck {
					heavyRunning++
				}
			}
			if heavyRunning >= policy.HeavyCheckLimit {
				return false, "heavy_cap"
			}
		}
		// Per-project fair share cap.
		if capShare, has := policy.ProjectShares[w.ProjectID]; has && capShare > 0 {
			projRunning := 0
			for _, r := range running {
				if r.item.ProjectID == w.ProjectID {
					projRunning++
				}
			}
			if projRunning >= capShare {
				return false, "project_share"
			}
		}
		return true, ""
	}

	remaining := queue
	for len(remaining) > 0 || len(running) > 0 {
		// Reap finished items at or before now.
		nextRunning := running[:0]
		for _, r := range running {
			if r.endAt <= now+1e-9 {
				continue
			}
			nextRunning = append(nextRunning, r)
		}
		running = nextRunning

		// Try dispatching eligible arrived items (preserving queue order).
		dispatchedAny := false
		var stillPending []pendingItem
		for _, p := range remaining {
			if p.item.SubmitAtSec > now+1e-9 {
				stillPending = append(stillPending, p)
				continue
			}
			ok, reason := canDispatch(p.item)
			if !ok {
				if reason == "quota" {
					summary.QuotaDeferred++
					ensureProj(p.item.ProjectID).quotaDeferred++
					continue
				}
				if reason == "budget" {
					summary.BudgetBlocked++
					ensureProj(p.item.ProjectID).budgetBlocked++
					continue
				}
				stillPending = append(stillPending, p)
				continue
			}
			wait := max(0.0, now-p.item.SubmitAtSec)
			dur := max(0.0, p.item.DurationSec)
			if p.item.ProviderTokens != nil {
				usedTokens += *p.item.ProviderTokens
			}
			if p.item.EstimatedCost != nil {
				usedCost += *p.item.EstimatedCost
			}
			running = append(running, runningItem{item: p.item, endAt: now + dur})
			busySlotSeconds += dur
			summary.Completed++
			pa := ensureProj(p.item.ProjectID)
			pa.completed++
			pa.waitSum += wait
			if wait > pa.maxWait {
				pa.maxWait = wait
			}
			dispatchedAny = true
		}
		remaining = stillPending

		if dispatchedAny {
			continue
		}
		if len(running) == 0 && len(remaining) == 0 {
			break
		}
		// Advance clock to earliest running completion or next arrival.
		nextTime := math.Inf(1)
		for _, r := range running {
			if r.endAt < nextTime {
				nextTime = r.endAt
			}
		}
		for _, p := range remaining {
			if p.item.SubmitAtSec > now+1e-9 && p.item.SubmitAtSec < nextTime {
				nextTime = p.item.SubmitAtSec
			}
		}
		if math.IsInf(nextTime, 1) {
			// Cannot make further progress (e.g., effectiveCap == 0 due to unknown pins).
			break
		}
		now = nextTime
	}

	makespan := max(0.0, now-startOfSim)
	summary.TotalMakespanSeconds = makespan
	summary.IdleSlotSeconds = max(0.0, float64(effectiveCap)*makespan-busySlotSeconds)

	for pid, acc := range projStats {
		avg := 0.0
		if acc.completed > 0 {
			avg = acc.waitSum / float64(acc.completed)
		}
		summary.ByProject = append(summary.ByProject, ports.ResourceSimProjectStats{
			ProjectID:      pid,
			Completed:      acc.completed,
			QuotaDeferred:  acc.quotaDeferred,
			BudgetBlocked:  acc.budgetBlocked,
			AvgWaitSeconds: avg,
			MaxWaitSeconds: acc.maxWait,
		})
	}
	slices.SortFunc(summary.ByProject, func(a, b ports.ResourceSimProjectStats) int {
		return cmp.Compare(a.ProjectID, b.ProjectID)
	})
	return summary
}

// CompareResourcePolicies replays the exact same workload against baseline and
// candidate policies and flags any project whose max wait increased sharply
// (starvation risk).
func CompareResourcePolicies(workload []ports.ResourceWorkloadItem, baseline, candidate ports.ResourceSimPolicy) ports.ResourceSimComparison {
	baseRes := SimulateResourcePolicy(workload, baseline)
	candRes := SimulateResourcePolicy(workload, candidate)
	out := ports.ResourceSimComparison{
		Baseline:  baseRes,
		Candidate: candRes,
	}
	baseByProj := map[ports.ProjectID]ports.ResourceSimProjectStats{}
	for _, p := range baseRes.ByProject {
		baseByProj[p.ProjectID] = p
	}
	for _, cp := range candRes.ByProject {
		if bp, ok := baseByProj[cp.ProjectID]; ok {
			if cp.MaxWaitSeconds > bp.MaxWaitSeconds+30 && cp.MaxWaitSeconds > bp.MaxWaitSeconds*1.5 {
				out.StarvationRisks = append(out.StarvationRisks,
					fmt.Sprintf("project %s max wait grew from %.1fs to %.1fs", cp.ProjectID, bp.MaxWaitSeconds, cp.MaxWaitSeconds))
			}
		}
	}
	slices.Sort(out.StarvationRisks)
	return out
}
