// Package parentactivity summarizes read-only proof of ongoing parent work.
package parentactivity

import (
	"context"
	"sync"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func Binding(p ports.ParentSnapshot, member ports.ChildSnapshot) (ports.ActivityBinding, bool) {
	if p.Stop || p.Status == "completed" || p.Status == "stopped" || member.State != "running" ||
		member.Task.ID == "" || member.Task.ParentID == nil || *member.Task.ParentID != p.Task.ID || member.RunID == nil || *member.RunID == "" {
		return ports.ActivityBinding{}, false
	}
	return ports.ActivityBinding{Parent: p.Task.ID, Task: member.Task.ID, Run: *member.RunID, Generation: member.Generation, Epoch: p.Epoch}, true
}

// Collect bounds both fanout and wall time. A failed read contributes no sample.
func Collect(ctx context.Context, p ports.ParentSnapshot, read func(context.Context, ports.ChildSnapshot, ports.ActivityBinding) *ports.MemberActivity) []ports.MemberActivity {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	type target struct {
		member  ports.ChildSnapshot
		binding ports.ActivityBinding
	}
	targets := make([]target, 0, ports.ActivityMaxMembers)
	if b, ok := Binding(p, p.Final); ok {
		targets = append(targets, target{p.Final, b})
	}
	for _, m := range p.Children {
		if len(targets) == cap(targets) {
			break
		}
		if b, ok := Binding(p, m); ok {
			targets = append(targets, target{m, b})
		}
	}
	samples := make(chan ports.MemberActivity, len(targets))
	jobs := make(chan target, len(targets))
	for _, t := range targets {
		jobs <- t
	}
	close(jobs)
	var workers sync.WaitGroup
	for range min(8, len(targets)) {
		workers.Go(func() {
			for t := range jobs {
				if ctx.Err() != nil {
					return
				}
				call, stop := context.WithTimeout(ctx, time.Second)
				sample := read(call, t.member, t.binding)
				stop()
				if sample != nil && sample.Binding == t.binding {
					samples <- *sample
				}
			}
		})
	}
	workers.Wait()
	close(samples)
	out := make([]ports.MemberActivity, 0, len(samples))
	for sample := range samples {
		out = append(out, sample)
	}
	return out
}

func Stage(value string) string {
	switch value {
	case "implement", "verify", "review", "host_finalization":
		return value
	default:
		return ""
	}
}

// Summary filters observations at the time of presentation or delivery. Counts
// of work in progress are independent of the receipt-based checkpoint counts.
func Summary(p ports.ParentSnapshot, samples []ports.MemberActivity, now time.Time) ports.ParentActivitySummary {
	out := ports.ParentActivitySummary{ChildCount: len(p.Children), FinalRunning: p.Final.State == "running"}
	for _, member := range p.Children {
		switch member.State {
		case "passed":
			out.Passed++
		case "running":
			out.Running++
		case "pending", "queued", "retry_pending", "reserved":
			out.Queued++
		case "blocked", "unknown", "integration_conflict", "waiting_input", "awaiting_acceptance":
			out.Blocked++
		}
	}
	current := make(map[ports.ActivityBinding]ports.MemberActivity)
	for _, sample := range samples[:min(len(samples), ports.ActivityMaxMembers)] {
		// The execution node and parent authority may stamp the two
		// sides of a live read with different clocks.
		age := now.Sub(sample.At)
		if age < -2*time.Second || age > ports.ActivityFreshness {
			continue
		}
		if existing, ok := current[sample.Binding]; !ok || sample.At.After(existing.At) {
			current[sample.Binding] = sample
		}
	}
	worktrees := make(map[ports.SHA256]int)
	memberTree := make(map[ports.TaskID]ports.SHA256)
	add := func(m ports.ChildSnapshot) {
		b, bound := Binding(p, m)
		sample, ok := current[b]
		if !bound || !ok {
			return
		}
		delete(current, b)
		stage := Stage(sample.Stage)
		row := ports.MemberActivitySummary{TaskID: m.Task.ID, Run: b.Run, Generation: b.Generation,
			ObservedAt: sample.At, Stage: stage, Attempt: max(0, sample.Attempt),
			ChildProcess: "unknown", GoTestEvidence: "unknown"}
		if row.Attempt > 0 {
			row.Step = Step(stage, sample.Step)
		}
		if sample.ChildLive {
			row.ChildProcess = "running"
		}
		if sample.ChildLive && contract.ValidSHA(sample.Worktree) && (sample.Scan == "complete" || sample.Scan == "partial") {
			row.GoTestEvidence = sample.Scan
			for _, check := range sample.Checks[:min(len(sample.Checks), ports.ActivityMaxChecks)] {
				switch check.Kind {
				case ports.GoTestFullRace:
					out.FullRace++
					worktrees[sample.Worktree]++
					memberTree[m.Task.ID] = sample.Worktree
				case ports.GoTestFocused:
					out.Focused++
				default:
					continue
				}
				entry := ports.GoTestActivity{Kind: check.Kind}
				if check.LastEventAt != nil && !check.LastEventAt.IsZero() && !check.LastEventAt.After(sample.At) {
					entry.LastEventAt = check.LastEventAt
					if check.PackagesPassed != nil && *check.PackagesPassed >= 0 && *check.PackagesPassed <= ports.ActivityMaxPackages {
						entry.PackagesPassed = check.PackagesPassed
					}
				}
				row.GoTests = append(row.GoTests, entry)
			}
		}
		out.Members = append(out.Members, row)
	}
	for _, m := range p.Children {
		add(m)
	}
	add(p.Final)
	for _, m := range out.Members {
		if worktrees[memberTree[m.TaskID]] > 1 {
			out.Duplicate = append(out.Duplicate, m.TaskID)
		}
	}
	out.Observed = len(out.Members)
	return out
}

func LatestTest(summary ports.ParentActivitySummary) *ports.GoTestActivity {
	var latest *ports.GoTestActivity
	for _, m := range summary.Members {
		for _, test := range m.GoTests {
			if test.LastEventAt != nil && test.PackagesPassed != nil && (latest == nil || test.LastEventAt.After(*latest.LastEventAt)) {
				event := test
				latest = &event
			}
		}
	}
	return latest
}
