package observer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/notice"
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

type workerConvergence = ports.WorkerConvergence

type stageFacts struct {
	Run         ports.RunID        `json:"run_id"`
	Convergence *workerConvergence `json:"convergence,omitempty"`
	ID          string             `json:"stage_id"`
	Category    string             `json:"category"`
	Attempts    *int               `json:"attempts"`
	Turn        int                `json:"turn"`
	Failures    *int               `json:"execution_failures"`
	NoProgress  int                `json:"no_progress_streak"`
	Remaining   []string           `json:"remaining_stage_ids"`
	Steps       []stepFacts        `json:"steps"`
	Elapsed     *float64           `json:"elapsed_seconds"`
}

type sampleDetail struct {
	notice.ProgressObservation
	Recovery         *ports.NoticeRecovery      `json:"transport_recovery,omitempty"`
	MetricVersion    int                        `json:"metric_version,omitempty"`
	PriorAt          *float64                   `json:"prior_sampled_at,omitempty"`
	ObserverStarted  float64                    `json:"observer_started_at,omitempty"`
	Bridge           ports.ProcessDisposition   `json:"bridge_disposition,omitempty"`
	Peers            []ports.ProcessDisposition `json:"peer_dispositions,omitempty"`
	ExtraAttempts    *int                       `json:"extra_step_attempts"`
	Revision         ports.Revision             `json:"observer_revision"`
	Status           ports.TaskState            `json:"status"`
	DiffError        string                     `json:"diff_error,omitempty"`
	SampleError      bool                       `json:"sample_unavailable,omitempty"`
	Convergence      *workerConvergence         `json:"convergence,omitempty"`
	Progress         string                     `json:"observer_progress"`
	Diff             string                     `json:"diff_signature,omitempty"`
	Interval         float64                    `json:"interval_seconds"`
	Availability     ports.Observation          `json:"observation_state"`
	Child            ports.ProcessDisposition   `json:"child_disposition,omitempty"`
	Phase            ports.RunState             `json:"phase,omitempty"`
	Step             string                     `json:"step,omitempty"`
	Responsible      string                     `json:"responsible,omitempty"`
	StartedAt        *float64                   `json:"started_at,omitempty"`
	OutputAt         *float64                   `json:"output_or_tool_at,omitempty"`
	NativeTurn       string                     `json:"native_turn,omitempty"`
	Failure          string                     `json:"observer_failure_fingerprint,omitempty"`
	FailureReason    string                     `json:"-"`
	FailureCategory  string                     `json:"-"`
	Execution        string                     `json:"execution,omitempty"`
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

	WorkerActivity *ports.WorkerActivitySummary `json:"worker_activity,omitempty"`
	NoticeEvidence json.RawMessage              `json:"notice_evidence,omitempty"`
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
	Signal   ports.SHA256             `json:"notice_signal,omitempty"`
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

type watchdogTargetReader interface {
	WatchdogTarget(context.Context, ports.TaskID) (ports.TaskRecord, *ports.RunRecord, error)
}

func (o *Observer) sampleTask(ctx context.Context, row ports.TaskRecord, started time.Time) error {
	id := row.Summary.Task.ID
	var active *ports.RunRecord
	snapshot, atomic := o.d.Rows.(watchdogTargetReader)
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
	if fresh && comparable && !row.Stop && detail.Convergence != nil && detail.Convergence.Action == "takeover_requested" && !changed {
		detail.Execution = "quiet"
	}
	if detail.Execution == "quiet" && comparable && !row.Stop &&
		(detail.Recovery == nil || detail.Recovery.State != "scheduled") {
		policy, err := o.d.Policy(ctx, &row.Summary.Task.Repository.Key)
		if err != nil {
			return err
		}
		observeStall(&detail, prior, prev.At, now, policy.StallInterval)
		if sample := detail.Convergence; sample != nil {
			if sample.Action == "waiting_test" || sample.Action == "unknown" || sample.Preview == "running" {
				detail.StallReady = false
				detail.QuietSince = nil
				detail.QuietIntervals = 0
			} else if sample.Action == "takeover_requested" && policy.StallInterval > 0 && detail.QuietIntervals >= 2 && time.Duration(sample.Unchanged)*time.Second >= policy.StallInterval {
				detail.StallReady = true
			}
		}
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

func retryInProgress(recovery *ports.NoticeRecovery) bool {
	return recovery != nil && (recovery.State == "scheduled" || recovery.State == "retrying")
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
