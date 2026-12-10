package observer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
)

const (
	executionUnverified = "EXECUTION_UNVERIFIED"
	scopeChanged        = "DECLARED_SCOPE_CHANGED"
	unhandledFailure    = ports.WatchdogUnhandledFailure
)

type stepFacts struct {
	Stage    string `json:"stage_id"`
	ID       string `json:"step_id"`
	State    string `json:"state"`
	Attempts int    `json:"attempts"`
}

type stageFacts struct {
	ID         string      `json:"stage_id"`
	Category   string      `json:"category"`
	Attempts   *int        `json:"attempts"`
	Turn       int         `json:"turn"`
	Failures   *int        `json:"execution_failures"`
	NoProgress int         `json:"no_progress_streak"`
	Remaining  []string    `json:"remaining_stage_ids"`
	Steps      []stepFacts `json:"steps"`
	Elapsed    *float64    `json:"elapsed_seconds"`
}

type sampleDetail struct {
	MetricVersion    int                        `json:"metric_version,omitempty"`
	Generation       *ports.Generation          `json:"generation,omitempty"`
	PriorAt          *float64                   `json:"prior_sampled_at,omitempty"`
	ObserverStarted  float64                    `json:"observer_started_at,omitempty"`
	Bridge           ports.ProcessDisposition   `json:"bridge_disposition,omitempty"`
	Peers            []ports.ProcessDisposition `json:"peer_dispositions,omitempty"`
	ExtraAttempts    *int                       `json:"extra_step_attempts"`
	Revision         ports.Revision             `json:"observer_revision"`
	Status           ports.TaskState            `json:"status"`
	DiffError        string                     `json:"diff_error,omitempty"`
	SampleError      bool                       `json:"sample_unavailable,omitempty"`
	Progress         string                     `json:"observer_progress"`
	Diff             string                     `json:"diff_signature,omitempty"`
	Interval         float64                    `json:"interval_seconds"`
	Availability     ports.Observation          `json:"observation_state"`
	Owner            ports.ProcessDisposition   `json:"owner_disposition,omitempty"`
	Child            ports.ProcessDisposition   `json:"child_disposition,omitempty"`
	Attempt          int                        `json:"attempt,omitempty"`
	Checks           *ports.CheckProgress       `json:"check_progress,omitempty"`
	Phase            ports.RunState             `json:"phase,omitempty"`
	Stage            string                     `json:"stage,omitempty"`
	Step             string                     `json:"step,omitempty"`
	Responsible      string                     `json:"responsible,omitempty"`
	StartedAt        *float64                   `json:"started_at,omitempty"`
	OutputAt         *float64                   `json:"output_or_tool_at,omitempty"`
	NativeTurn       string                     `json:"native_turn,omitempty"`
	Failure          string                     `json:"observer_failure_fingerprint,omitempty"`
	FailureReason    string                     `json:"-"`
	FailureCategory  string                     `json:"-"`
	Execution        string                     `json:"execution,omitempty"`
	WallTime         *float64                   `json:"wall_seconds,omitempty"`
	ActiveTime       *float64                   `json:"observed_active_seconds"`
	WaitTime         *float64                   `json:"observed_wait_seconds"`
	RunCount         *int                       `json:"run_count"`
	ResumeCount      *int                       `json:"resume_count"`
	RecheckCount     *int                       `json:"recheck_count"`
	Elapsed          *float64                   `json:"kernel_execution_seconds,omitempty"`
	WorktreeChangeAt *time.Time                 `json:"worktree_change_at,omitempty"`
	FullRace         *int                       `json:"full_race_commands,omitempty"`
	Unverified       bool                       `json:"execution_unverified,omitempty"`
	OwnerWitness     string                     `json:"owner_witness,omitempty"`
	QuietSince       *time.Time                 `json:"quiet_since,omitempty"`
	QuietIntervals   int                        `json:"quiet_intervals,omitempty"`
	StallReady       bool                       `json:"stall_ready,omitempty"`
	StallRecovered   bool                       `json:"-"`
	StallComparable  bool                       `json:"stall_comparable,omitempty"`
}

type alertDetail struct {
	Version  int                      `json:"observer_version"`
	Baseline bool                     `json:"baseline_only,omitempty"`
	Status   ports.TaskState          `json:"status,omitempty"`
	Phase    ports.RunState           `json:"phase,omitempty"`
	Stage    string                   `json:"stage,omitempty"`
	Owner    ports.ProcessDisposition `json:"owner_disposition,omitempty"`
	Reason   string                   `json:"reason,omitempty"`
	Category string                   `json:"category,omitempty"`
	Action   string                   `json:"next_action,omitempty"`
}

func (o *Observer) sample(ctx context.Context, started time.Time) {
	read, cancel := context.WithTimeout(ctx, o.s.ReadTimeout)
	tasks, err := o.d.Rows.Tasks(read, nil)
	cancel()
	if err != nil {
		o.fault(ctx, "WATCHDOG_INVENTORY_FAILED")
		return
	}
	for _, t := range tasks {
		if ctx.Err() != nil {
			break
		}
		if t.Origin.Kind == "workflow" || t.Origin.Kind == "cluster_workflow" && o.d.Role == LocalAuthority {
			continue
		}
		read, cancel := context.WithTimeout(ctx, o.s.ReadTimeout)
		err := o.sampleTask(read, t, started)
		if o.d.Role == LocalAuthority && t.Origin.Kind == "child_task" {
			if source, ok := o.d.Outbox.(interface {
				SampleParentException(context.Context, ports.TaskID) error
			}); ok && source.SampleParentException(read, t.Summary.Task.ID) != nil {
				o.fault(ctx, "PARENT_EXCEPTION_UNAVAILABLE")
			}
		}
		cancel()
		if err != nil {
			o.fault(ctx, "SAMPLE_UNAVAILABLE")
		}
	}
}

func (o *Observer) sampleTask(ctx context.Context, row ports.TaskRecord, started time.Time) error {
	id := row.Summary.Task.ID
	var active *ports.RunRecord
	snapshot, atomic := o.d.Rows.(interface {
		WatchdogTarget(context.Context, ports.TaskID) (ports.TaskRecord, *ports.RunRecord, error)
	})
	if atomic {
		current, run, err := snapshot.WatchdogTarget(ctx, id)
		if err != nil {
			return err
		}
		row, active = current, run
	}
	now := time.Now()
	prev, history, err := o.d.Watchdog.ReadWatchdog(ctx, id)
	if err != nil || prev != nil && !prev.At.Before(now) {
		return err
	}
	prior := readSampleDetail(prev)
	if terminal(row.Summary.State) && (row.Summary.Task.Kind == ports.StandaloneTask ||
		row.Summary.Task.Generation != nil && sameID(row.Summary.Task.Generation, prior.Generation)) && prior.Status == row.Summary.State && prior.Revision == row.Revision &&
		!prior.SampleError && prior.MetricVersion == 1 && prior.Progress != "" && !slices.ContainsFunc(history, func(a ports.WatchdogAlert) bool {
		return a.State == "active"
	}) {
		return nil
	}
	runs, err := o.d.Rows.Runs(ctx, id)
	if err != nil {
		return err
	}
	run := active
	if !atomic && len(runs) > 0 {
		run = &runs[0]
		// A known generation reset leaves history but removes the active pointer.
		if row.Summary.State == "queued" && run.State == ports.RunSettled {
			run = nil
		}
	}
	v, detail, findings, err := o.collect(ctx, row, run, now)
	if err != nil {
		o.recordUnavailable(ctx, row, v, prev)
		return err
	}
	detail.MetricVersion = 1
	detail.ObserverStarted = unixSeconds(started)
	detail.PriorAt = priorSampleTime(prev)
	sameRun := prev != nil && sameID(runID(prev.Run), runID(v.Run)) && sameID(detail.Generation, prior.Generation)
	sameHistory := sameRun && v.Run != nil || (v.Task.Kind == ports.StandaloneTask || v.Task.Kind == "") ||
		detail.Generation != nil && sameID(detail.Generation, prior.Generation)
	fresh := sameRun && sameHistory && !prior.SampleError && !prev.At.IsZero() && now.Sub(prev.At) <= o.freshFor()
	if detail.Unverified && (!fresh || !prior.Unverified) {
		delete(findings, executionUnverified)
	}
	changed := !sameRun || prior.Progress != detail.Progress ||
		prior.Diff != "" && detail.Diff != "" && prior.Diff != detail.Diff
	if sameRun && v.Run != nil && !prior.SampleError && prior.Diff != "" && detail.Diff != "" {
		detail.WorktreeChangeAt = prior.WorktreeChangeAt
		if prior.Diff != detail.Diff {
			detail.WorktreeChangeAt = &now
		}
	}
	if changed {
		v.ActivityAt = &now
	} else {
		v.ActivityAt = prev.ActivityAt
	}
	if sameHistory {
		detail.ActiveTime, detail.WaitTime = prior.ActiveTime, prior.WaitTime
	}
	if prev == nil || !sameHistory || prior.SampleError && prior.Progress == "" && prev.At.After(started) && prior.ActiveTime == nil && prior.WaitTime == nil {
		var active, waiting float64
		detail.ActiveTime, detail.WaitTime = &active, &waiting
	}
	if fresh {
		accumulateObserved(&detail, prior, now.Sub(prev.At), o.s.Sample, changed)
	}
	comparable := sameRun && detail.StallComparable && prior.StallComparable &&
		detail.OwnerWitness == prior.OwnerWitness && (detail.Diff == "") == (prior.Diff == "")
	if detail.Execution == "quiet" && comparable && !row.Stop {
		policy, err := o.d.Policy(ctx, &row.Summary.Task.Repository.Key)
		if err != nil {
			return err
		}
		observeStall(&detail, prior, prev.At, now, policy.StallInterval)
	}
	detail.StallRecovered = comparable && changed || v.Run == nil || detail.Phase == ports.RunSettled || row.Stop ||
		sameRun && (prior.Status == "running" && detail.Status != "running" ||
			prior.Stage != "" && detail.Stage != "" && prior.Stage != detail.Stage)
	findings[ports.WatchdogStalled] = detail.StallReady
	runCount, resumes, rechecks := len(runs), 0, 0
	for _, r := range runs {
		switch r.Kind {
		case ports.RunResume:
			resumes++
		case ports.RunRecheck:
			rechecks++
		}
	}
	detail.RunCount, detail.ResumeCount, detail.RecheckCount = &runCount, &resumes, &rechecks
	if sameRun {
		if detail.Diff == "" {
			detail.Diff = prior.Diff
		}
		if detail.Stage == prior.Stage && detail.Stage != "" {
			if detail.Elapsed == nil {
				detail.Elapsed = prior.Elapsed
			}
			if detail.ExtraAttempts == nil || detail.Phase == ports.RunSettled && prior.ExtraAttempts != nil && *detail.ExtraAttempts == 0 {
				detail.ExtraAttempts = prior.ExtraAttempts
			}
		}
	}
	v.Detail, err = json.Marshal(detail)
	if err != nil {
		return errUnavailable
	}
	baseline := (prev == nil || prev.At.IsZero() || prior.Progress == "") && row.Summary.Updated.Before(started) &&
		(terminal(row.Summary.State) || row.Summary.State == "blocked")
	alerts := reduceAlerts(v, detail, history, findings, baseline)

	latest, err := o.d.Rows.Task(ctx, id)
	if err != nil {
		return err
	}
	if latest.Revision != row.Revision || latest.Stop != row.Stop || latest.Summary.State != row.Summary.State {
		return errChanged
	}
	if run != nil {
		latestRuns, err := o.d.Rows.Runs(ctx, id)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(latestRuns, func(r ports.RunRecord) bool { return sameRunFacts(*run, r) }) {
			return errChanged
		}
	}
	if err := o.d.Watchdog.SaveWatchdog(ctx, v, alerts); err != nil {
		return err
	}
	return o.syncAlerts(ctx, row, v.At)
}

func observeStall(d *sampleDetail, prior sampleDetail, previous, now time.Time, threshold time.Duration) {
	d.QuietSince, d.QuietIntervals = &previous, 1
	if prior.QuietSince != nil && prior.QuietIntervals > 0 && !prior.QuietSince.After(previous) {
		d.QuietSince, d.QuietIntervals = prior.QuietSince, prior.QuietIntervals+1
	}
	d.StallReady = threshold > 0 && d.QuietIntervals >= 2 && now.Sub(*d.QuietSince) >= threshold
}

// A partial collection can invalidate freshness using the original run fence.
// Older alerts stay intact and process evidence never advances a task.
func (o *Observer) recordUnavailable(ctx context.Context, row ports.TaskRecord, v ports.WatchdogSample, prev *ports.WatchdogSample) {
	if ctx.Err() != nil {
		return
	}
	latest, err := o.d.Rows.Task(ctx, row.Summary.Task.ID)
	if err != nil || latest.Revision != row.Revision || latest.Stop != row.Stop || latest.Summary.State != row.Summary.State {
		return
	}
	var d sampleDetail
	if prev != nil {
		prior := readSampleDetail(prev)
		if sameID(runID(prev.Run), runID(v.Run)) && sameID(v.Task.Generation, prior.Generation) {
			d = prior
			v.ActivityAt = prev.ActivityAt
		} else if (v.Task.Kind == ports.StandaloneTask || v.Task.Kind == "") || v.Task.Generation != nil && sameID(v.Task.Generation, prior.Generation) {
			d.ActiveTime, d.WaitTime = prior.ActiveTime, prior.WaitTime
		}
	}
	v.State = ports.ObservationUnavailable
	d.Generation, d.PriorAt = v.Task.Generation, priorSampleTime(prev)
	d.Revision, d.Status, d.SampleError = row.Revision, row.Summary.State, true
	d.Unverified, d.Execution, d.Availability = false, "unknown", v.State
	data, err := json.Marshal(d)
	if err == nil {
		v.Detail = data
		_ = o.d.Watchdog.SaveWatchdog(ctx, v, nil)
	}
}

func (o *Observer) collect(ctx context.Context, row ports.TaskRecord, run *ports.RunRecord, now time.Time) (
	ports.WatchdogSample, sampleDetail, map[string]bool, error,
) {
	v := ports.WatchdogSample{Revision: row.Revision, Task: row.Summary.Task, At: now, Interval: o.s.Sample, State: ports.ObservationUnknown}
	d := sampleDetail{Revision: row.Revision, Status: row.Summary.State, Interval: o.s.Sample.Seconds(), Generation: v.Task.Generation}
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
	findings[unhandledFailure] = d.Status == "blocked" && !active && code != "RECOVERY_RECORDED" && !row.LegacyAdvisoryCompletion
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

func reduceAlerts(v ports.WatchdogSample, d sampleDetail, history []ports.WatchdogAlert, findings map[string]bool, baseline bool) []ports.WatchdogAlert {
	id, run := v.Task.ID, runID(v.Run)
	var updates []ports.WatchdogAlert
	retained := make(map[string]bool)
	for _, a := range history {
		if a.State != "active" {
			continue
		}
		if sameID(a.RunID, run) {
			var previous alertDetail
			_ = json.Unmarshal(a.Detail, &previous)
			newBlock := a.Kind == unhandledFailure && previous.Reason != "" && previous.Reason != d.FailureReason
			if findings[a.Kind] && !newBlock {
				retained[a.Kind] = true
				a.LastSeenAt = v.At
				updates = append(updates, a)
				continue
			}
			if a.Kind == scopeChanged && v.State != ports.ObservationWitnessed ||
				a.Kind == executionUnverified && d.Unverified || a.Kind == ports.WatchdogStalled && !d.StallRecovered {
				continue
			}
			switch a.Kind {
			case executionUnverified, scopeChanged, unhandledFailure, ports.WatchdogStalled, "EXECUTION_FAILURE_RETRY", "REPEATED_NO_PROGRESS", "STAGES_INCOMPLETE":
			default:
				continue
			}
		}
		a.State = "resolved"
		a.LastSeenAt = v.At
		updates = append(updates, a)
	}
	var codes []string
	for code, present := range findings {
		if present && !retained[code] {
			codes = append(codes, code)
		}
	}
	slices.Sort(codes)
	for _, code := range codes {
		metadata := alertDetail{Version: 1, Baseline: baseline, Status: d.Status, Phase: d.Phase, Stage: d.Stage, Owner: d.Owner}
		if code == unhandledFailure {
			metadata.Reason, metadata.Category, metadata.Action = d.FailureReason, d.FailureCategory, "inspect_status"
		}
		if code == ports.WatchdogStalled {
			metadata.Action = "inspect_status"
		}
		detail, _ := json.Marshal(metadata)
		updates = append(updates, ports.WatchdogAlert{ID: "alert-" + digest(id, run, code, v.At.UnixNano())[:32],
			TaskID: id, RunID: run, Kind: code, State: "active", LastSeenAt: v.At, Detail: detail})
	}
	return updates
}

func (o *Observer) syncAlerts(ctx context.Context, row ports.TaskRecord, at time.Time) error {
	id := row.Summary.Task.ID
	sample, alerts, err := o.d.Watchdog.ReadWatchdog(ctx, id)
	if err != nil || sample == nil || !sameSampleTime(sample.At, at) {
		return err
	}
	d := readSampleDetail(sample)
	if row.Stop || d.SampleError || d.Revision != row.Revision {
		return nil
	}
	history, err := o.d.History.NoticeHistory(ctx, id)
	if err != nil {
		return err
	}
	keys := make(map[string]bool, len(history))
	prefix := "failure:" + string(id) + ":"
	legacyFailure := false
	for _, n := range history {
		if n.Kind == ports.NoticeFailure && (!coversFailure(n) || row.Origin.Kind != "codex" || !sameID(n.Target, row.Origin.SessionID)) {
			continue
		}
		keys[n.DedupeKey] = true
		legacyFailure = legacyFailure || n.Kind == ports.NoticeFailure && strings.HasPrefix(n.DedupeKey, prefix) &&
			len(strings.TrimPrefix(n.DedupeKey, prefix)) == 64
	}
	run := runID(sample.Run)
	var currentBlock *ports.InterventionNotice
	var boundBlock bool
	if reader, ok := o.d.Watchdog.(interface {
		Intervention(context.Context, ports.TaskRecord, *ports.RunID) (*ports.InterventionNotice, error)
	}); ok && row.Summary.State == "blocked" {
		currentBlock, err = reader.Intervention(ctx, row, run)
		if err != nil {
			return err
		}
		boundBlock = true
	}
	failure := d.Failure
	checkedFailure := false
	var failureErr error
	for _, a := range alerts {
		key := "watchdog:" + a.ID
		var metadata alertDetail
		if a.State != "active" || !sameID(a.RunID, run) || !sameSampleTime(a.LastSeenAt, sample.At) || a.NoticeID != nil || keys[key] ||
			(a.NotificationState != "" && a.NotificationState != "pending") ||
			json.Unmarshal(a.Detail, &metadata) != nil || metadata.Version != 1 || metadata.Baseline {
			continue
		}
		if row.Summary.State == "blocked" && separateBlockDiagnostic(a.Kind) {
			continue
		}
		if a.Kind == ports.WatchdogStalled && (run == nil || !d.StallReady) {
			continue
		}
		if a.Kind == unhandledFailure && boundBlock {
			if currentBlock == nil || currentBlock.Occurrence != a.ID {
				continue
			}
			if d := currentBlock.Deliveries[0]; d.Destination == "origin_codex" {
				if d.State == ports.NoticeCancelled && d.Reason == ports.NoticeFailureCoalesced {
					continue
				}
				switch d.State {
				case ports.NoticePending, ports.NoticeClaimed, ports.NoticeSent, ports.NoticeUnknown, ports.NoticeMuted:
					continue
				case ports.NoticeUnsupported:
					if d.Reason != "AWAITING_OBSERVER" {
						continue
					}
				}
			}
		} else if a.Kind == unhandledFailure && run != nil {
			if keys[prefix+string(*run)] {
				continue
			}
			if legacyFailure && failure == "" && !checkedFailure {
				failure, failureErr = o.failureFingerprint(ctx, id, *run)
				checkedFailure = true
			}
			if failureErr != nil || failure != "" && keys[prefix+failure] {
				continue
			}
		}
		n := ports.Notification{TaskID: id, Kind: ports.NoticeWatchdog, DedupeKey: key, Repository: row.Summary.Task.Repository,
			Origin: row.Origin, Target: row.Origin.SessionID, State: ports.NoticePending,
			Body: fmt.Sprintf("ATO 任务 %s 监控提示 %s。请用 ato status %s 核对证据与最新状态。", id, a.Kind, id)}
		if a.Kind == ports.WatchdogStalled {
			n.Body = fmt.Sprintf("ATO 任务 %s 的运行 %s 仍存活，长时间无可见进展。请用 ato status %s 核对。", id, *run, id)
		}
		if row.Origin.Kind != "codex" || n.Target == nil || !uuid.MatchString(*n.Target) {
			n.Target, n.State = nil, ports.NoticeUnsupported
			n.Reason = new(ports.ErrorCode("NO_ORIGIN_DESTINATION"))
		}
		if e := o.d.Outbox.Enqueue(ctx, n); e != nil {
			err = errUnavailable
		}
	}
	if err == nil && failureErr == nil && o.d.Policy != nil && row.Summary.State == "running" && row.Origin.Kind == "codex" &&
		row.Summary.Task.ParentID == nil && row.Origin.SessionID != nil && uuid.MatchString(*row.Origin.SessionID) &&
		run != nil && d.Phase == ports.RunRunning && d.StartedAt != nil {
		policy, e := o.d.Policy(ctx, &row.Summary.Task.Repository.Key)
		if e != nil {
			return e
		}
		start := time.Unix(0, int64(*d.StartedAt*1e9))
		key := ports.ProgressKey(string(*run), start, at, policy.ProgressInterval)
		if key != "" && !keys[key] && policy.Enabled && !slices.Contains(policy.Muted, row.Summary.Task.Repository.Key) {
			body := progressBody(id, *run, start, at, d)
			if reader, ok := o.d.Rows.(ports.HostCheckHandoffTx); ok {
				if h, err := reader.ReadHostCheckHandoff(ctx, ports.HostCheckHandoffRef{Task: id}); err == nil {
					if g := task.HostCheckTaskGuidance(h, row, run); g != nil && g.Phase != "" {
						task.SetHostContinuationStage(g, d.Stage)
						body += " " + g.Description()
					}
				}
			}
			err = o.d.Outbox.Enqueue(ctx, ports.Notification{TaskID: id, Kind: ports.NoticeProgress, DedupeKey: key,
				Target: row.Origin.SessionID, Origin: row.Origin, Repository: row.Summary.Task.Repository, Body: body})
		}
	}
	if failureErr != nil {
		return failureErr
	}
	return err
}

func progressBody(id ports.TaskID, run ports.RunID, start, at time.Time, d sampleDetail) string {
	stage := d.Stage
	if stage == "" {
		stage = "未知"
	}
	attempt := "未知"
	if d.Attempt > 0 {
		attempt = fmt.Sprint(d.Attempt)
	}
	liveness := "未知"
	switch d.Owner {
	case ports.ProcessLive:
		liveness = "存活"
	case ports.ProcessExited, ports.ProcessAbsent, ports.ProcessOther:
		liveness = "已退出"
	}
	body := fmt.Sprintf("ATO 任务 %s 已运行 %d 分钟。运行 %s，第 %s 轮，阶段 %s。活动 %s，执行进程 %s。",
		id, int(at.Sub(start).Minutes()), run, attempt, stage, d.Execution, liveness)
	if d.Stage == "verify" {
		state := "未知"
		if d.Checks != nil && d.Checks.Current != nil && d.Checks.Current.Attempt == ports.Attempt(d.Attempt) {
			state = d.Checks.Current.State
		} else if d.Checks != nil && d.Checks.LastSettled != nil && d.Checks.LastSettled.Attempt == ports.Attempt(d.Attempt) {
			state = "已结算"
		}
		body += "本轮宿主检查 " + state + "。责任方为执行宿主，等待本轮验收回执。"
	}
	if d.Stage == "implement" || d.Stage == "verification_repair" {
		body += "当前由 worker 处理，等待 worker 提交候选产物。"
	}
	if d.Checks != nil && d.Checks.LastSettled != nil && d.Checks.LastSettled.Result != nil {
		c := d.Checks.LastSettled
		result := "failed"
		if c.Result.Passed {
			result = "passed"
		}
		body += fmt.Sprintf("最近宿主回执为第 %d 轮 %s，事件 %d。", c.Attempt, result, c.Result.Event)
	}
	if d.Owner == ports.ProcessLive {
		body += "当前无需人工操作。"
	} else {
		body += "是否需要人工操作待核实。"
	}
	if d.OutputAt != nil {
		body += fmt.Sprintf("最近一次输出或工具活动在 %s。", time.Unix(0, int64(*d.OutputAt*1e9)).UTC().Format(time.RFC3339))
	}
	return body
}

// Only a routable outbox item or an attempt that may have reached the target
// can suppress another failure delivery path.
func coversFailure(n ports.Notification) bool {
	switch n.State {
	case ports.NoticePending, ports.NoticeClaimed, ports.NoticeSent, ports.NoticeUnknown, ports.NoticeMuted:
		return n.Target != nil && uuid.MatchString(*n.Target)
	default:
		return false
	}
}

// R2 exposes bounded event pages. Search older history only when the legacy
// fingerprint is needed for an otherwise new UNHANDLED_FAILURE notice.
func (o *Observer) failureFingerprint(ctx context.Context, task ports.TaskID, run ports.RunID) (string, error) {
	var cursor ports.EventID
	fingerprint := ""
	for {
		page, err := o.d.Rows.Events(ctx, task, &cursor, 200)
		if err != nil {
			return "", errUnavailable
		}
		for _, e := range page {
			if e.Ref.ID <= cursor {
				return "", errChanged
			}
			cursor = e.Ref.ID
			if e.Ref.RunID != nil && *e.Ref.RunID == run && (e.Kind == "worker_failure_evidence" || e.Kind == "runtime_incident") {
				_, fingerprint = eventFacts([]ports.Event{e}, run, 0)
			}
		}
		if len(page) < 200 {
			return fingerprint, nil
		}
	}
}

func (o *Observer) watchdogNoticeState(ctx context.Context, n ports.Notification) (ports.NoticeState, error) {
	if !strings.HasPrefix(n.DedupeKey, "watchdog:") || n.DedupeKey == "watchdog:" {
		return ports.NoticeCancelled, nil
	}
	t, err := o.d.Rows.Task(ctx, n.TaskID)
	if err != nil {
		return ports.NoticePending, err
	}
	if t.Stop {
		return ports.NoticeCancelled, nil
	}
	sample, alerts, err := o.d.Watchdog.ReadWatchdog(ctx, n.TaskID)
	if err != nil || sample == nil {
		return ports.NoticePending, err
	}
	for _, a := range alerts {
		if n.DedupeKey == "watchdog:"+a.ID &&
			(a.State == "resolved" || t.Summary.State == "blocked" && separateBlockDiagnostic(a.Kind)) {
			return ports.NoticeCancelled, nil
		}
	}
	d := readSampleDetail(sample)
	age := time.Since(sample.At)
	if d.SampleError || d.Progress == "" || d.Revision != t.Revision || age < 0 || age > o.freshFor() {
		return ports.NoticePending, nil
	}
	for _, a := range alerts {
		if n.DedupeKey == "watchdog:"+a.ID && a.State == "active" && sameID(a.RunID, runID(sample.Run)) {
			if !sameSampleTime(a.LastSeenAt, sample.At) {
				return ports.NoticePending, nil
			}
			if a.Kind == ports.WatchdogStalled {
				started := o.Status().StartedAt
				if !d.StallReady || started == nil || d.ObserverStarted != unixSeconds(*started) || age > 2*o.s.Sample {
					return ports.NoticePending, nil
				}
			}
			return ports.NoticeClaimed, nil
		}
	}
	return ports.NoticeCancelled, nil
}

func separateBlockDiagnostic(kind string) bool {
	switch kind {
	case "REPEATED_NO_PROGRESS", "EXECUTION_FAILURE_RETRY", "STAGES_INCOMPLETE":
		return true
	}
	return false
}

func (o *Observer) freshFor() time.Duration { return max(180*time.Second, 3*o.s.Sample) }

func priorSampleTime(sample *ports.WatchdogSample) *float64 {
	var seconds float64
	if sample != nil && !sample.At.IsZero() {
		seconds = unixSeconds(sample.At)
	}
	return &seconds
}

func unixSeconds(at time.Time) float64 {
	return float64(at.Unix()) + float64(at.Nanosecond())/1e9
}

// The accumulated values are observed intervals, with gaps excluded.
func accumulateObserved(detail *sampleDetail, prior sampleDetail, delta, interval time.Duration, changed bool) {
	if delta <= 0 || delta > 2*interval || prior.ObserverStarted != detail.ObserverStarted || prior.Interval != detail.Interval {
		return
	}
	if detail.Status == "waiting_input" && prior.Status == "waiting_input" {
		detail.WaitTime = addObserved(detail.WaitTime, delta.Seconds())
	}
	if detail.Execution == "active" && (prior.Execution == "active" || prior.Execution == "quiet" || prior.Execution == "progressing") {
		detail.ActiveTime = addObserved(detail.ActiveTime, delta.Seconds())
		detail.Execution = "quiet"
		if changed {
			detail.Execution = "progressing"
		}
	}
}

func addObserved(prior *float64, delta float64) *float64 {
	if prior == nil {
		// A missing baseline cannot establish a cumulative total.
		return nil
	}
	total := *prior + delta
	return &total
}

func readSampleDetail(v *ports.WatchdogSample) sampleDetail {
	var d sampleDetail
	if v != nil {
		if json.Unmarshal(v.Detail, &d) != nil {
			return sampleDetail{}
		}
		var errors struct {
			Sample *string `json:"sample_error"`
		}
		_ = json.Unmarshal(v.Detail, &errors)
		d.SampleError = d.SampleError || errors.Sample != nil
	}
	return d
}

// SQLite stores fractional Unix time at double precision.
func sameSampleTime(a, b time.Time) bool { return a.Sub(b).Abs() < time.Microsecond }

func sameRunFacts(a, b ports.RunRecord) bool {
	return a.Binding.RunID == b.Binding.RunID && a.State == b.State &&
		sameID(a.Executor, b.Executor) && sameID(a.Child, b.Child) && string(a.Stage) == string(b.Stage)
}

func sameID[T comparable](a, b *T) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

func runID(b *ports.RunBinding) *ports.RunID {
	if b == nil {
		return nil
	}
	return &b.RunID
}

func terminal(state ports.TaskState) bool { return state == "completed" || state == "stopped" }

func digest(values ...any) string {
	b, _ := json.Marshal(values)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
