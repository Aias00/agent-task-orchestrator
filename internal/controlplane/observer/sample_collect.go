package observer

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/notice"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func (o *Observer) collect(ctx context.Context, row ports.TaskRecord, run *ports.RunRecord, now time.Time) (
	ports.WatchdogSample, sampleDetail, map[string]bool, error,
) {
	v := ports.WatchdogSample{Revision: row.Revision, Task: row.Summary.Task, At: now, Interval: o.s.Sample, State: ports.ObservationUnknown}
	d := sampleDetail{Revision: row.Revision, Status: row.Summary.State, Interval: o.s.Sample.Seconds()}
	d.Generation = v.Task.Generation
	findings := make(map[string]bool)
	checksAvailable := true
	var stage stageFacts
	var activity *time.Time
	if row.Product != nil {
		v.Product = &row.Product.ID
	}
	active := false
	d.Responsible = "execution_host"
	if run != nil {
		v.Run, d.Phase = &run.Binding, run.State
		if len(run.Stage) != 0 && json.Unmarshal(run.Stage, &stage) != nil {
			return v, d, nil, errUnavailable
		}
		d.Stage, d.Elapsed, d.Attempt = stage.ID, stage.Elapsed, stage.Turn
		d.Recovery = notice.TransportRecovery(run)
		if reader, ok := o.d.Rows.(interface {
			ReadCheckProgress(context.Context, ports.TaskID, ports.RunID) (ports.CheckProgress, error)
		}); ok {
			if checks, err := reader.ReadCheckProgress(ctx, row.Summary.Task.ID, run.Binding.RunID); err == nil {
				d.Checks = &checks
			} else {
				checksAvailable = false
			}
		}
		if len(stage.Steps) > 0 {
			d.Step = stage.Steps[0].ID
		}
		switch {
		case d.Step == "reviewer" || d.Stage == "review":
			d.Responsible = "reviewer"
		case d.Step == "worker":
			d.Responsible = "worker"
		}
		if stage.Steps != nil {
			extra := 0
			for _, step := range stage.Steps {
				extra += max(0, step.Attempts-1)
			}
			d.ExtraAttempts = &extra
		} else if stage.Attempts != nil && *stage.Attempts > 0 && stage.Turn == *stage.Attempts {
			// Go progress records the current step attempt as a scalar.
			extra := *stage.Attempts - 1
			d.ExtraAttempts = &extra
		}
		if run.StartedAt != nil && !run.StartedAt.After(now) {
			at := unixSeconds(*run.StartedAt)
			d.StartedAt = &at
		}
		if acp, ok := o.d.Rows.(interface {
			WatchdogACPProcesses(context.Context, ports.TaskID, ports.RunID) (*ports.ProcessIdentity, []ports.ProcessIdentity, error)
		}); ok {
			bridge, peers, err := acp.WatchdogACPProcesses(ctx, row.Summary.Task.ID, run.Binding.RunID)
			if err != nil {
				return v, d, nil, err
			}
			if w := o.inspect(ctx, bridge); w != nil {
				d.Bridge = w.Disposition
			}
			for _, peer := range peers {
				if w := o.inspect(ctx, &peer); w != nil {
					d.Peers = append(d.Peers, w.Disposition)
				}
			}
		}
		v.Process = o.inspect(ctx, run.Executor)
		if v.Process != nil {
			d.Owner = v.Process.Disposition
			active = d.Owner == ports.ProcessLive && run.State == ports.RunRunning
			if active {
				d.OwnerWitness = digest(v.Process.Identity)
			}
		}
		if child := o.inspect(ctx, run.Child); child != nil {
			d.Child = child.Disposition
			if active && child.Disposition == ports.ProcessLive && row.Summary.Task.Kind != ports.StandaloneTask {
				if sampler, ok := o.d.Inspect.(interface {
					FullRaceCommands(context.Context, ports.ProcessIdentity) *int
				}); ok {
					d.FullRace = sampler.FullRaceCommands(ctx, child.Identity)
				}
			}
		}
		d.Unverified = run.State == ports.RunRunning && !active
		findings[executionUnverified] = d.Unverified
		activity = o.d.Activity(row.Summary.Task.ID, run.Binding.RunID)
		if activity != nil && (run.StartedAt == nil || activity.Before(*run.StartedAt) || activity.After(now)) {
			activity = nil
		}
		events, err := o.d.Rows.Events(ctx, row.Summary.Task.ID, nil, 200)
		if err != nil {
			return v, d, nil, err
		}
		d.NativeTurn, d.Failure = eventFacts(events, run.Binding.RunID, stage.Turn)
		var workerProcess ports.ProcessDisposition
		if d.Stage == "implement" || d.Step == "worker" && (d.Stage == "review_rework" || d.Stage == "verification_repair") {
			workerProcess = d.Child
		}
		d.WorkerActivity = task.WorkerProtocolSummary(row, *run, ports.Attempt(stage.Turn), events, d.Owner, workerProcess, activity, now, o.s.Sample)
		if facts := notice.RunFacts(run, row.Summary.Blocker); facts.Reason != "" {
			d.NoticeEvidence, _ = json.Marshal(facts)
		}
		if activity != nil {
			at := unixSeconds(*activity)
			d.OutputAt = &at
		}
	}

	code := ""
	if row.Summary.Blocker != nil {
		code = string(*row.Summary.Blocker)
	}
	legacyRetry := stage.Failures == nil && stage.Category == "" && stage.ID != "review_rework" &&
		slices.ContainsFunc(stage.Steps, func(s stepFacts) bool {
			return s.Attempts >= 3 && s.Stage != "review_rework" && s.ID != "review_rework" &&
				s.State != "completed" && s.State != "passed" && s.State != "succeeded"
		})
	healthyRework := stage.Category == "review_rework" && stage.NoProgress == 0
	findings["EXECUTION_FAILURE_RETRY"] = !terminal(d.Status) && !healthyRework && (legacyRetry || stage.Failures != nil && *stage.Failures >= 2)
	findings["REPEATED_NO_PROGRESS"] = code == "REPEATED_NO_PROGRESS" || !terminal(d.Status) && stage.NoProgress > 0
	findings["STAGES_INCOMPLETE"] = code == "STAGES_INCOMPLETE" || d.Status == "completed" && len(stage.Remaining) > 0
	findings[unhandledFailure] = d.Status == "blocked" && !active && code != "RECOVERY_RECORDED"
	if findings[unhandledFailure] && !d.Unverified && (run == nil || run.State == ports.RunSettled) && o.terminalParent(ctx, row.Summary.Task) {
		// The parent has settled. Keep the failure receipt, but it no longer
		// represents actionable work on this member.
		findings[unhandledFailure] = false
	}
	if findings[unhandledFailure] {
		d.FailureReason, d.FailureCategory = code, stage.Category
		switch code {
		case "WORKER_FAILED":
			d.FailureCategory = "execution_failure"
		case "REPEATED_NO_PROGRESS":
			d.FailureCategory = "repeated_no_progress"
		case "REVIEW_CHANGES_REQUESTED", "REVIEW_REQUIRED", "REVIEW_BLOCKED":
			d.FailureCategory = "review_rework"
		case "CHECKS_FAILED", "GUARDRAIL_VIOLATION":
			d.FailureCategory = "verification_repair"
		case string(ports.ErrVerificationEnvironment):
			d.FailureCategory = "verification_environment"
		}
		switch d.FailureCategory {
		case "execution_failure", "repeated_no_progress", "review_rework", "verification_repair", "verification_environment":
		default:
			d.FailureCategory = "blocked"
		}
	}

	if row.Worktree != nil {
		diff, err := o.d.Diff.Diff(ctx, record.BoundWorktree(row.Summary.Task, *row.Worktree), false)
		if err == nil {
			findings[scopeChanged] = len(task.GuardrailViolations(row.Spec.Guardrails, diff.Files)) != 0
			if !diff.Truncated {
				v.State = ports.ObservationWitnessed
				d.Diff = digest(diff.Summary, diff.Files)
			}
		} else {
			v.State = ports.ObservationUnavailable
			d.DiffError = "DIFF_UNAVAILABLE"
			o.fault(ctx, "DIFF_UNAVAILABLE")
		}
	}
	d.Availability = v.State
	d.Execution = "unknown"
	switch {
	case active:
		d.Execution = "active"
	case d.Phase == ports.RunSettled:
		d.Execution = "exited"
	case d.Owner == ports.ProcessAbsent || d.Owner == ports.ProcessOther || d.Owner == ports.ProcessExited:
		d.Execution = "exited"
	}
	stage.Elapsed = nil // Duration alone cannot establish progress.
	d.Progress = digest(runID(v.Run), d.Status, code, d.Phase, stage, d.Owner, d.Child, d.Bridge, d.Peers, d.NativeTurn, activity, v.Product, d.Checks)
	if c := stage.Convergence; c != nil && active && d.Stage == "implement" && d.Child == ports.ProcessLive && !c.Observed.After(now) && now.Sub(c.Observed) <= 2*time.Minute && (run.StartedAt == nil || !c.Observed.Before(*run.StartedAt)) {
		// Heartbeats and tool calls are liveness evidence only. Do not hash the
		// observation clock, unchanged duration or number of repeated invocations.
		d.Convergence = c
		stage.Convergence = nil
		d.Progress = digest(runID(v.Run), d.Status, code, d.Phase, stage, d.Owner, d.Child, v.Product, d.Checks, c.Changed, c.Preview, c.Tests > 0)
	} else if d.WorkerActivity != nil && d.WorkerActivity.Recent != nil {
		d.Progress = digest(d.Progress, d.WorkerActivity.Recent.Event)
	}
	d.StallComparable = active && d.Status == "running" && checksAvailable && (row.Worktree == nil || d.Diff != "") &&
		d.Child != ports.ProcessUnknown && d.Bridge != ports.ProcessUnknown && !slices.Contains(d.Peers, ports.ProcessUnknown)
	return v, d, findings, nil
}

func (o *Observer) inspect(ctx context.Context, p *ports.ProcessIdentity) *ports.ProcessObservation {
	if p == nil || p.PID <= 0 || p.Birth == "" {
		return nil
	}
	w, err := o.d.Inspect.Inspect(ctx, *p)
	if err != nil || w.Identity != *p {
		return &ports.ProcessObservation{Identity: *p, Disposition: ports.ProcessUnknown}
	}
	return &w
}

func eventFacts(events []ports.Event, run ports.RunID, turn int) (native, failure string) {
	for _, e := range events {
		if e.Ref.RunID == nil || *e.Ref.RunID != run {
			continue
		}
		switch e.Kind {
		case "native_turn_started", "native_turn_terminal":
			var d struct{ Attempt int }
			if turn > 0 && json.Unmarshal(e.Detail, &d) == nil && d.Attempt == turn {
				native = e.Kind
			}
		case "worker_failure_evidence", "runtime_incident":
			var d struct{ Fingerprint string }
			failure = ""
			if json.Unmarshal(e.Detail, &d) == nil && len(d.Fingerprint) == 64 {
				if _, err := hex.DecodeString(d.Fingerprint); err == nil {
					failure = d.Fingerprint
				}
			}
		}
	}
	return native, failure
}

// A missing, stale or mirrored parent is not evidence to suppress an alert.
func (o *Observer) terminalParent(ctx context.Context, b ports.TaskBinding) bool {
	if o.d.Role != LocalAuthority || o.d.Parents == nil || b.ParentID == nil || b.Kind != ports.ChildTask && b.Kind != ports.FinalTask {
		return false
	}
	parent, err := o.d.Parents.Parent(ctx, *b.ParentID)
	if err != nil || parent.Mirror || parent.Task.ID != *b.ParentID || !terminal(parent.Status) {
		return false
	}
	matches := func(child ports.ChildSnapshot) bool {
		return child.Task.ID == b.ID && child.Task.ParentID != nil && *child.Task.ParentID == *b.ParentID && (b.Generation == nil || *b.Generation == child.Generation)
	}
	if b.Kind == ports.FinalTask {
		return matches(parent.Final)
	}
	return slices.ContainsFunc(parent.Children, matches)
}
