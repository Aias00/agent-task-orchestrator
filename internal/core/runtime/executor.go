package runtime

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/notice"
)

type Executor struct {
	SuccessorMaterial func(context.Context, ports.BudgetRun, ports.BudgetStage, string, ports.SHA256) (ports.JSONDocument, error)
	// The execution host installs these only from a validated execution contract.
	EffectAuthority       ports.BudgetAuthority
	HostBudget            func() ports.BudgetAuthority
	RecheckExecutionGrant func(context.Context, ports.BudgetRun, ports.BudgetStage, string, ports.SHA256) error
	ActionPolicy          contract.ActionPolicy
	Rows                  ports.TaskRows
	Runs                  ports.LocalRunTx
	Control               ports.LocalControlTx
	Material              ports.TaskMaterialTx
	Live                  ports.LiveInputTx
	ACP                   ports.ACPJournal
	Verify                ports.VerificationTx
	Proof                 ports.ProofReader
	Worktrees             ports.Worktrees
	Products              ports.Products
	Publication           ports.GitFinalizationTx
	Inspector             ports.ProcessInspector
	Locks                 ports.HostLocks
	Codec                 ports.ContractCodec
	Checks                ports.HostChecks
	Packages              ports.ReviewPackages
	Workers               map[ports.ProviderKind]ports.WorkerAdapter
	Reviewers             map[ports.ProviderKind]ports.ReviewAdapter
	RuntimeRoot           string
	Version               string
	GuestTestConfigured   bool
	// StateRoot is the local database directory and owns worktree-locks/.
	StateRoot string
	Redact    func(string) string
	// ParentStopped reads the local DAG STOP bit for admitted members.
	ParentStopped func(context.Context, ports.TaskID) (bool, error)
	// WorkerOptions supplies host profile arguments derived from the trusted
	// origin and frozen selection. It cannot change the provider or transport.
	WorkerOptions func(context.Context, ports.TaskRecord, ports.AgentSelection) ([]string, error)

	HostCheckHandoffs     ports.HostCheckHandoffTx
	HostCheckLauncher     ports.RunLauncher
	HostCheckProbeCommand string
	// HostCheckSites returns sites already authorized by task placement and repository grants.
	HostCheckSites func(context.Context, ports.TaskBinding, ports.NodeBinding) ([]ports.HostCheckSite, error)
}

var _ ports.RunExecutor = (*Executor)(nil)

type execution struct {
	reviewRetry          *ports.ReviewRetry
	preparedBudget       *ports.BudgetDecision
	lastReviewDispatch   ports.EventID
	reviewBudget         int
	reviewContinuation   *ports.ReviewContinuation
	reviewQuestion       string
	noticeEvidence       ports.NoticeEvidence
	priorReview          reviewRepair
	repairDiff           *ports.AttemptDiff
	engine               *Executor
	prep                 ports.RunPreparation
	task                 ports.TaskRecord
	binding              ports.RunBinding
	wt                   ports.Worktree
	inputs               ports.InputSnapshot
	dependency           *dependencyReceipt
	agent                ports.AgentSelection
	path                 string
	started              time.Time
	product              *ports.Product
	finalSummary         string
	executionResult      *ports.ExecutionResult
	stage                string
	retry                retryTrack
	recovery             *ports.NoticeRecovery
	group                *ports.ProcessGroup
	children             sync.Mutex
	descendants          descendantSampler // guarded by children
	stopObservation      *stopObservation  // guarded by children, scoped to the recorded child
	launched             bool
	activity             sync.Mutex
	lastActivity         time.Time
	live                 activityRecorder
	verificationDispatch *ports.EventRef
	verificationUnissued bool
	goTestKey            ed25519.PrivateKey
	recheckCandidate     *ports.ProductID
	shutdown             context.Context
	shutdownOnce         sync.Once
	shutdownErr          error

	workerDispatch        ports.EventRef
	workerLoopback        ports.HostCheckProbe
	hostCheckReceipt      ports.EventID
	hostCheckContinuation *pendingHostContinuation
}

type executorShutdownKey struct{}

func (e *Executor) Execute(ctx context.Context, p ports.RunPreparation) error {
	// Control belongs to the persisted STOP and current owner. A caller
	// disconnect or inherited deadline cannot end an admitted execution.
	shutdown, _ := ctx.Value(executorShutdownKey{}).(context.Context)
	ctx = context.WithoutCancel(ctx)
	path, err := runDirectory(e.RuntimeRoot, p.Task.ID, p.RunID)
	if err != nil {
		return err
	}
	if err = privateDirectory(path); err != nil {
		return err
	}
	lockPath, err := WorktreeLockPath(e.StateRoot, p.Task.ID)
	if err != nil {
		return err
	}
	var lease ports.FileLease
	if err := withShort(ctx, func(call context.Context) error {
		lease, err = e.Locks.Acquire(call, lockPath, true)
		return err
	}); err != nil {
		return err
	}
	defer lease.Release()
	var t ports.TaskRecord
	var record ports.RunRecord
	var identity ports.ProcessIdentity
	var wt ports.Worktree
	err = withShort(ctx, func(call context.Context) error {
		t, err = e.Rows.Task(call, p.Task.ID)
		if err != nil {
			return err
		}
		record, err = e.Rows.Run(call, p.RunID)
		if err != nil {
			return err
		}
		identity, err = e.Inspector.Identify(call, os.Getpid())
		if err != nil {
			return err
		}
		if t.Spec.Digest != p.Frozen.Digest || record.Binding.Task.ID != p.Task.ID || record.Kind != p.Kind || t.Worktree == nil ||
			t.Summary.Task.Repository.Key != p.Task.Repository.Key {
			return invalid(ports.ErrBindingChanged)
		}
		if t.Spec.CheckFiles != nil && (p.Task.Node != nil || t.Summary.Task.Node != nil) {
			return contract.ErrorDetail(ports.ErrUnsupportedCapability, &p.Task.ID, "check_files requires local execution without delegated checks.")
		}
		if record.Preparation != nil && (record.Preparation.ChecksOnly != p.ChecksOnly || record.Preparation.VerificationOnly != p.VerificationOnly) {
			return invalid(ports.ErrBindingChanged)
		}
		wt = Worktree(*t.Worktree)
		if p.Task.Kind == ports.ChildTask || p.Task.Kind == ports.FinalTask {
			if p.Worktree != nil {
				preparedTree := Worktree(*p.Worktree)
				if preparedTree.Path != wt.Path || preparedTree.Ref != wt.Ref || preparedTree.Base != wt.Base {
					return invalid(ports.ErrBindingChanged)
				}
				wt.Task, wt.Task.LocalTaskID = p.Task, preparedTree.Task.LocalTaskID
			}
		}
		if p.Kind != ports.RunHostGit {
			record, err = e.Runs.ClaimRun(call, ports.RunClaim{TaskID: p.Task.ID, RunID: p.RunID, Identity: identity, LaunchToken: p.LaunchToken, RuntimeVersion: e.Version,
				EnvironmentScope: contract.RunEnvironmentScope(p.Task, p.RunID)})
		}
		return err
	})
	if err != nil {
		return err
	}
	if record.Preparation != nil && (record.Preparation.RetryPending || record.Preparation.Admission != nil && record.Preparation.RetryAuthority == nil) {
		return invalid(ports.ErrBusy)
	}
	binding := record.Binding
	// DAG and node bindings come from their authorized preparation. Admission
	// alone never permits a local caller to invent a child or a final run.
	if p.Task.Kind == ports.ChildTask || p.Task.Kind == ports.FinalTask {
		binding.Task = p.Task
	} else if p.Task.Node != nil {
		binding.Task.Node = p.Task.Node
	}
	x := execution{engine: e, prep: p, task: t, binding: binding, wt: wt, agent: contract.EffectiveWorker(t.Spec.Contract), path: path,
		started: time.Now(), stage: "implement", shutdown: shutdown}
	if record.Preparation != nil {
		x.reviewRetry = record.Preparation.ReviewRetry
		x.preparedBudget = record.Preparation.RetryAuthority
		x.reviewBudget = record.Preparation.ReviewBudget
		x.reviewContinuation = record.Preparation.ReviewContinuation
	}
	if p.Kind == ports.RunHostGit {
		if record.Executor == nil || *record.Executor != identity {
			return invalid(ports.ErrBindingChanged)
		}
		if err := x.publish(ctx); err != nil {
			return err
		}
		return e.continueLanding(ctx, binding.Task, binding.RunID, lease.Release)
	}
	kind := "task_submitted"
	if p.Kind == ports.RunResume {
		kind = "task_resumed"
	}
	if p.Kind == ports.RunRecheck {
		kind = "recheck_started"
	}
	err = x.event(ctx, kind, map[string]any{"run_id": p.RunID, "execution_policy": ports.ObserverOnly, "execution_deadline": nil})
	if err == nil {
		err = x.drive(ctx)
		if err == nil {
			err = x.flushEffects(ctx)
		}
	}
	if err == nil {
		if x.hostCheckContinuation != nil {
			if err := lease.Release(); err != nil {
				return err
			}
			return x.launchHostContinuation(ctx)
		}
		if x.stage == "host_finalization" {
			return e.continueLanding(ctx, x.binding.Task, x.binding.RunID, lease.Release)
		}
		return nil
	}
	if record, readErr := x.recordState(ctx); readErr == nil {
		if !sameLedgerOwner(x.binding, record.Binding) {
			// Reap this process's children, but leave durable settlement to the current owner.
			if cleanupErr := x.cleanup(ctx); cleanupErr != nil {
				return invalid(ports.ErrCleanupBlocked)
			}
			return invalid(ports.ErrBindingChanged)
		}
		if record.Stop {
			return x.finishStop(ctx)
		}
		if codeOf(err, "") == ports.ErrStopped && p.Task.ParentID != nil && e.ParentStopped != nil {
			var stopped bool
			stopErr := withShort(ctx, func(call context.Context) error {
				var err error
				stopped, err = e.ParentStopped(call, *p.Task.ParentID)
				if err == nil && stopped {
					_, err = e.Runs.RequestStop(call, ports.StopRequest{TaskID: p.Task.ID, ExpectedRun: &p.RunID, RequireExpectedRun: true})
				}
				return err
			})
			if stopErr != nil {
				return stopErr
			}
			if stopped {
				return x.finishStop(ctx)
			}
		}
		if record.State == ports.RunSettled {
			return err
		}
	}
	if x.cleanup(ctx) != nil {
		// The retained child identity is a cleanup fence. No successful or
		// failed product settlement is permitted while it remains unresolved.
		_ = x.event(ctx, "worker_cleanup_blocked", map[string]any{"attempt": x.binding.Attempt})
		return invalid(ports.ErrCleanupBlocked)
	}
	guidance := "Inspect the run evidence before deciding whether to resume."
	var format *reviewFormatError
	if errors.As(err, &format) && format.detail != "" {
		guidance = format.detail
	}
	var api *ports.APIError
	if errors.As(err, &api) && (api.Code == ports.ErrForbidden || api.Code == ports.ErrLandingRepairBlocked ||
		t.Spec.CheckFiles != nil && api.Code == ports.ErrGuardrailViolation) {
		guidance = api.Message
	}
	return x.block(ctx, codeOf(err, ports.ErrInternal), guidance)
}

func (r *execution) stop(ctx context.Context) (bool, error) {
	return r.readStop(ctx, nil, time.Time{})
}

func (r *execution) shuttingDown() bool {
	return r.shutdown != nil && r.shutdown.Err() != nil
}

func (r *execution) readStop(ctx context.Context, expectedChild *ports.ProcessIdentity, confirmBy time.Time) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	call, cancel := short(ctx)
	defer cancel()
	if !confirmBy.IsZero() {
		var end context.CancelFunc
		call, end = context.WithDeadline(call, confirmBy)
		defer end()
	}
	record, err := r.engine.Rows.Run(call, r.binding.RunID)
	if err != nil {
		return false, r.stopReadError(ctx, "run_state", err)
	}
	if record.State != ports.RunRunning || !sameLedgerOwner(r.binding, record.Binding) {
		return false, invalid(ports.ErrBindingChanged)
	}
	if expectedChild != nil && !ports.Equal(record.Child, expectedChild) {
		return false, invalid(ports.ErrBindingChanged)
	}
	if record.Stop {
		return true, nil
	}
	source := "run_state"
	if !r.shuttingDown() && r.prep.Task.ParentID != nil && r.engine.ParentStopped != nil {
		source = "parent_stop"
		stopped, err := r.engine.ParentStopped(call, *r.prep.Task.ParentID)
		if err != nil {
			return stopped, r.stopReadError(ctx, source, err)
		}
		if stopped {
			return true, nil
		}
	}
	// Executor shutdown is independent of ctx and can arrive during either
	// read. A final STOP check after reap must not repeat a failed write.
	if r.shuttingDown() {
		r.shutdownOnce.Do(func() {
			reason := ports.ErrorCode("EXECUTOR_SHUTDOWN")
			_, r.shutdownErr = r.engine.Runs.RequestStop(call, ports.StopRequest{TaskID: r.binding.Task.ID, ExpectedRun: &r.binding.RunID,
				RequireExpectedRun: true, Reason: &reason})
		})
		if r.shutdownErr != nil {
			return false, errors.Join(context.Canceled, r.shutdownErr)
		}
		return true, nil
	}
	// A driver can return a row just as its query context expires.
	if err := call.Err(); err != nil {
		return false, r.stopReadError(ctx, source, err)
	}
	return false, nil
}

func (r *execution) requireRunning(ctx context.Context) error {
	stopped, err := r.stop(ctx)
	if err != nil {
		return err
	}
	if stopped {
		return invalid(ports.ErrStopped)
	}
	return nil
}

func (r *execution) event(ctx context.Context, kind string, value any) error {
	doc, err := document(value)
	if err != nil {
		return err
	}
	return r.appendEvent(ctx, kind, doc)
}

func (r *execution) appendEvent(ctx context.Context, kind string, doc ports.JSONDocument) error {
	call, cancel := short(context.WithoutCancel(ctx))
	defer cancel()
	return r.engine.Runs.SaveProgress(call, ports.RunProgress{Run: r.binding, Event: &ports.Event{Kind: kind, Detail: doc}})
}

func (r *execution) progress(ctx context.Context, stage string) error {
	r.stage = stage
	if stage == "verify" && r.goTestKey == nil && r.binding.Task.ParentID != nil && r.binding.Task.Generation != nil {
		_, r.goTestKey, _ = ed25519.GenerateKey(nil)
	}
	doc, err := r.stageDocument("running")
	if err != nil {
		return err
	}
	call, cancel := short(ctx)
	defer cancel()
	err = r.engine.Runs.SaveProgress(call, ports.RunProgress{Run: r.binding, Stage: doc})
	if err == nil {
		e := r.activityBase("orchestrator")
		e.Step = stageStep(stage)
		e.Kind, e.Summary = "output", "Stage "+stage
		r.recordActivity(e)
	}
	return err
}

func (r *execution) hooks(ctx context.Context) ports.ProviderHooks {
	hooks := ports.ProviderHooks{
		Exec: ports.ExecHooks{Stop: r.stopAndSample, Dispatched: r.descendantDispatch, Activity: r.touch, Started: func(g ports.ProcessGroup) error {
			return r.recordChildStart(ctx, g, nil)
		}},
		WorkerStarted: func(g ports.ProcessGroup, launch ports.WorkerLaunchEnvironment) error {
			return r.recordChildStart(ctx, g, &launch)
		},
		WorkerWitness: r.recordWorkerWitness,
		Event: func(ctx context.Context, e ports.ProviderEvent) error {
			if !sameRun(r.binding, e.Run) {
				return invalid(ports.ErrBindingChanged)
			}
			// Only NativeInput owns the durable offer/ack write path.
			switch e.Kind {
			case "native_input_offered", "native_input_ack", "native_input_rejected":
				return invalid(ports.ErrUnsupportedCapability)
			case "native_turn_started", "native_turn_terminal":
				if e.Native == nil || e.Native.ThreadID == "" || e.Native.TurnID == "" {
					return invalid(ports.ErrInvalidEvidence)
				}
				var detail struct {
					Status string `json:"status"`
				}
				if err := json.Unmarshal(e.Detail, &detail); err != nil {
					return invalid(ports.ErrInvalidEvidence)
				}
				digest, err := contract.Digest([]string{e.Native.ThreadID, e.Native.TurnID})
				if err != nil {
					return err
				}
				r.touch()
				return r.event(ctx, e.Kind, map[string]any{"attempt": r.binding.Attempt, "status": detail.Status,
					"native_binding_sha256": digest, "generation": r.binding.Task.Generation, "control_epoch": r.binding.Task.ControlEpoch})
			default:
				r.touch()
				return nil
			}
		},
		Usage: func(ctx context.Context, sample ports.UsageSample) error {
			if r.engine.Live == nil || !sameRun(r.binding, sample.Run) {
				return invalid(ports.ErrBindingChanged)
			}
			call, cancel := short(ctx)
			defer cancel()
			return r.engine.Live.SaveUsage(call, r.binding, []ports.UsageSample{sample})
		},
	}
	if r.trackDescendants() {
		hooks.Exec.Reaped = r.descendantReaped
	}
	return hooks
}

func (r *execution) touch() {
	r.activity.Lock()
	defer r.activity.Unlock()
	now := time.Now()
	if now.Sub(r.lastActivity) < 5*time.Second {
		return
	}
	path := filepath.Join(r.path, "last-activity")
	file, err := openPrivateLog(path)
	if err != nil {
		return
	}
	file.Close()
	if os.Chtimes(path, now, now) == nil {
		r.lastActivity = now
	}
}

func (r *execution) cleanup(ctx context.Context) error {
	r.children.Lock()
	defer r.children.Unlock()
	if r.group == nil {
		return nil
	}
	call, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupWindow)
	defer cancel()
	_, disposition, err := observeStopGroup(call, r.engine.Inspector, *r.group)
	if err != nil {
		r.recordStopObservation(call, disposition, false)
		return err
	}
	if ledger, ok := r.engine.Runs.(ports.RunProcessEvidenceTx); ok {
		err = ledger.RecordRunChildCleanup(call, r.binding, r.group.Leader, disposition)
	} else {
		err = r.engine.Runs.RecordChild(call, r.binding, nil)
	}
	if err != nil {
		r.recordStopObservation(call, disposition, false)
		return err
	}
	r.recordStopObservation(call, disposition, true)
	r.stopObservation = nil
	r.group = nil
	return nil
}

// Called under children after the cleanup attempt. STOP fences progress
// writes, so retain the same fixed fields in the existing private run log
// when the ledger rejects progress. Diagnostics never change cleanup status.
func (r *execution) recordStopObservation(ctx context.Context, disposition ports.ProcessDisposition, cleared bool) {
	o := r.stopObservation
	if o == nil {
		return
	}
	detail, err := document(map[string]any{
		"first_source": o.firstSource, "first_cause": o.firstCause, "source": o.source, "cause": o.cause,
		"failures": o.failures, "recovered": o.recovered, "cleanup": disposition, "child_cleared": cleared, "attempt": r.binding.Attempt,
	})
	if err != nil {
		return
	}
	event := &ports.Event{Kind: "stop_observation", Detail: detail}
	if cleared && r.engine.Runs.SaveProgress(ctx, ports.RunProgress{Run: r.binding, Event: event}) == nil {
		return
	}
	if r.path == "" {
		return
	}
	log, err := openPrivateLog(filepath.Join(r.path, "runner.log"))
	if err == nil {
		_, _ = fmt.Fprintf(log, "stop_observation %s\n", detail)
		_ = log.Close()
	}
}

func (r *execution) finishStop(ctx context.Context) error {
	disposition := ports.ProcessExited
	if r.cleanup(ctx) != nil {
		disposition = ports.ProcessUnknown
	}
	call, cancel := short(context.WithoutCancel(ctx))
	defer cancel()
	if r.stage == "host_check_handoff" {
		run, err := r.engine.Rows.Run(call, r.binding.RunID)
		if err != nil {
			return err
		}
		if run.State == ports.RunSettled && run.Child != nil {
			disposition = ports.ProcessUnknown
		}
	}
	if disposition == ports.ProcessExited && r.verificationDispatch != nil {
		run, err := r.engine.Rows.Run(call, r.binding.RunID)
		exit, ok := r.engine.Verify.(ports.VerificationExitTx)
		if err == nil && ok && run.Executor != nil {
			err = exit.SettleVerificationExit(call, ports.VerificationExit{Run: r.binding, Dispatch: *r.verificationDispatch,
				Executor: *run.Executor, Reason: ports.ErrStopped, Unissued: r.verificationUnissued})
		}
		// The ordinary STOP settlement preserves any unresolved dispatch as a blocker.
		if err != nil && call.Err() != nil {
			return err
		}
	}
	if err := r.engine.Runs.SettleStop(call, ports.StopRequest{TaskID: r.binding.Task.ID, ExpectedRun: &r.binding.RunID}, disposition); err != nil {
		return err
	}
	return r.flushEffects(call)
}

func (r *execution) settle(ctx context.Context, state ports.TaskState, reason *ports.ErrorCode, next string, notice *ports.Notification) error {
	if r.shutdown != nil && r.shutdown.Err() != nil && r.prep.Kind != ports.RunHostGit {
		if err := r.requireRunning(ctx); err != nil {
			return err
		}
	}
	doc, err := r.stageDocument(string(state))
	if err != nil {
		return err
	}
	if result := r.executionResult; result != nil && result.Attempt == r.binding.Attempt &&
		r.product != nil && result.ProductID != "" && result.ProductID == r.product.ID {
		doc = task.WithExecutionResult(doc, *result)
	}
	call, cancel := short(context.WithoutCancel(ctx))
	defer cancel()
	t, err := r.engine.Rows.Task(call, r.binding.Task.ID)
	if err != nil {
		return err
	}
	if t.Stop {
		return invalid(ports.ErrStopped)
	}
	if r.product == nil && r.task.Product != nil {
		prior := *r.task.Product
		// Retain the original document and its provenance. The outer
		// settlement binding describes this run, not the historical product.
		prior.Run = ports.RunBinding{}
		r.product = &prior
	}
	var guidance *string
	if next != "" {
		guidance = &next
	}
	if err = r.flushEffects(call); err != nil {
		return err
	}
	outcome := ports.RunOutcome{ReviewQuestion: r.reviewQuestion, Run: r.binding, ExpectedRevision: t.Revision, ExpectedInputs: r.inputs,
		State: state, Reason: reason, NextStep: guidance, Stage: doc, Product: r.product, Notify: notice, Incident: r.incident(reason)}
	if state == "completed" || (reason != nil && *reason == ports.ErrHostFinalizationPending) {
		outcome.FinalSummary = r.finalSummary
	}
	if r.prep.Kind == ports.RunRecheck && state == "completed" {
		tx, ok := r.engine.Runs.(ports.VerificationRecheckTx)
		if !ok || outcome.Product == nil {
			return invalid(ports.ErrUnsupportedCapability)
		}
		product := *outcome.Product
		outcome.Product = &product
		_, err = tx.SettleRecheck(call, outcome, func(ctx context.Context) error {
			return r.observeRecheck(ctx, product)
		})
		if err == nil {
			err = r.flushEffects(call)
		}
		return err
	}
	_, err = r.engine.Runs.SettleRun(call, outcome)
	if err == nil {
		err = r.flushEffects(call)
	}
	return err
}

func (r *execution) block(ctx context.Context, code ports.ErrorCode, next string) error {
	r.noticeEvidence.Reason = code
	if code == ports.ErrLandingRepairBlocked && r.noticeEvidence.Landing == "" {
		r.noticeEvidence.Landing = "dispatch"
		if r.stage == "verify" {
			r.noticeEvidence.Landing = "verify"
		}
		if r.stage == "host_finalization" || r.prep.Kind == ports.RunHostGit {
			r.noticeEvidence.Landing = "publication"
		}
	}
	if code == "REPEATED_NO_PROGRESS" && r.retry.RepeatedKind != nil {
		r.noticeEvidence.Repeat = *r.retry.RepeatedKind
	}
	r.noticeEvidence.ReviewBudget = code == "REVIEW_CHANGES_REQUESTED" && r.reviewQuestion != ""
	n := terminalNotice(r.task, r.binding.RunID, r.binding.Attempt, ports.NoticeFailure, r.noticeEvidence)
	r.noticeEvidence = notice.Normalize(r.noticeEvidence)
	return r.settle(ctx, "blocked", &code, next, n)
}

func (r *execution) prepareExecution(ctx context.Context) error {
	err := withShort(ctx, func(call context.Context) error {
		wt, err := r.engine.Worktrees.Verify(call, r.wt)
		if err != nil {
			return err
		}
		r.wt = wt
		r.inputs, err = r.engine.Material.FreezeInputs(call, r.binding)
		return err
	})
	if err != nil {
		return err
	}
	receipt, reason, err := dependencyEvidence(ctx, r.engine.Rows, r.task, r.binding.Task)
	if err != nil {
		return err
	}
	if reason != "" {
		if err := r.event(ctx, "dependency_manifest_unverified", map[string]any{
			"status": "unknown", "reason": reason, "generation": r.binding.Task.Generation,
			"spec_sha256": r.task.Spec.Digest, "base_commit": r.task.Spec.Base,
		}); err != nil {
			return err
		}
		return invalid(ports.ErrInvalidEvidence)
	}
	r.dependency = receipt

	track := &r.retry
	track.MaxAttempts = max(1, r.task.Spec.Contract.MaxAttempts)
	track.MaxExecutionFailures = track.MaxAttempts
	track.MaxNoProgress = 2
	if limit := r.task.Spec.Contract.MaxNoProgress; limit != nil {
		track.MaxNoProgress = *limit
	}
	track.MaxReviewRounds = 10
	if r.task.Reviewer != nil {
		track.MaxReviewRounds = contract.EffectiveAutoReviewRounds(r.task.Reviewer.MaxRounds, r.task.Reviewer.AutoReworkLimit, r.reviewBudget)
	} else if r.reviewBudget > 0 {
		track.MaxReviewRounds = r.reviewBudget
	}
	if c := r.reviewContinuation; c != nil {
		track.ReviewReworks = c.Used
		if r.reviewBudget > 0 {
			track.MaxReviewRounds = c.Used + r.reviewBudget
		} else if c.GrantedLimit > 0 {
			track.MaxReviewRounds = c.GrantedLimit
		}
	}
	if r.preparedBudget != nil {
		if err := r.restoreLedgerRetry(*r.preparedBudget); err != nil {
			return err
		}
	}
	track.progress()
	return nil
}

type executionStages struct {
	feedback                     string
	reviewSessions               map[string]string
	reviewRound, failedTransport int
	repairing, verificationOnly  bool
	blockedProduct               ports.ProductID
}

func (r *execution) reviewLimitReached(ctx context.Context) error {
	r.retry.Category = "review_rework"
	r.stage = "review"
	r.reviewQuestion = fmt.Sprintf("Review round %d reached the limit of %d across runs. No worker dispatched. Inspect the previous findings, answer +1 to +50 and resume, or stop the task.", r.retry.ReviewReworks, r.retry.MaxReviewRounds)
	return r.block(ctx, "REVIEW_CHANGES_REQUESTED", r.reviewQuestion)
}

func (r *execution) drive(ctx context.Context) error {
	if err := r.prepareExecution(ctx); err != nil {
		return err
	}
	s := executionStages{verificationOnly: r.verificationOnly()}
	if r.preparedBudget != nil && !s.verificationOnly {
		if r.retry.ExecutionFailures >= r.retry.MaxExecutionFailures {
			return r.block(ctx, "WORKER_FAILED", "The inherited execution failure allowance is exhausted.")
		}
		if r.retry.VerificationFailures >= r.retry.MaxAttempts {
			return r.block(ctx, "CHECKS_FAILED", "The inherited verification failure allowance is exhausted.")
		}
		if r.task.Reviewer != nil && r.retry.ReviewReworks >= r.retry.MaxReviewRounds {
			return r.reviewLimitReached(ctx)
		}
	}
	repairing, err := r.landingRepair(ctx, false)
	if err != nil {
		return err
	}
	s.repairing = repairing
	if repairing {
		s.feedback = landingRepairFeedback
	}
	if r.preparedBudget == nil && (r.reviewBudget > 0 || r.reviewContinuation != nil) {
		var run ports.RunID
		var product ports.ProductID
		var firstID int64
		if c := r.reviewContinuation; c != nil {
			run, product, firstID = c.RunID, c.ProductID, c.FirstReviewID
		} else if p := r.task.Product; p != nil {
			run, product = p.Run.RunID, p.ID
		}
		if run == "" || product == "" || r.task.Reviewer == nil || r.engine.Proof == nil {
			return invalid(ports.ErrInvalidEvidence)
		}
		var previous ports.ReviewRepair
		err = withShort(ctx, func(call context.Context) error {
			previous, err = r.engine.Proof.ReworkReview(call, r.binding.Task.ID, run, product, r.task.Reviewer.Digest, firstID)
			return err
		})
		if err != nil {
			return err
		}
		r.retry.reviewFailure(previous.Findings)
		if c := r.reviewContinuation; c != nil && c.RepairFailures > 0 {
			r.retry.restoreRepairFailures(*c)
			if r.retry.repeatedLimit() || r.retry.ExecutionFailures >= r.retry.MaxExecutionFailures {
				r.stage = "implement"
				r.retry.Category = "execution_failure"
				r.noticeEvidence.Repeat = "repair_exhausted"
				reason := ports.ErrorCode("WORKER_FAILED")
				if r.retry.repeatedLimit() {
					r.retry.Category = "repeated_no_progress"
					reason = "REPEATED_NO_PROGRESS"
				}
				return r.block(ctx, reason, fmt.Sprintf("Repair stopped after %d/%d execution failures across runs (no-progress streak %d/%d). No worker dispatched. Inspect the previous repair receipts.", r.retry.ExecutionFailures, r.retry.MaxExecutionFailures, r.retry.Streak, r.retry.MaxNoProgress))
			}
		}
		if r.retry.ReviewReworks >= r.retry.MaxReviewRounds {
			return r.reviewLimitReached(ctx)
		}
		if err := r.setReviewRepair(product, previous.Findings, previous.FirstChecks, 1); err != nil {
			return err
		}
	}
	for attempt := ports.Attempt(1); ; attempt++ {
		r.binding.Attempt = attempt
		r.noticeEvidence = ports.NoticeEvidence{}
		s.blockedProduct = ""
		r.priorReview.checks = nil
		if attempt > 1 {
			r.reviewRetry = nil
		}
		if err := r.requireRunning(ctx); err != nil {
			return err
		}
		if err := r.flushEffects(ctx); err != nil {
			return err
		}
		reuse := false
		if attempt == 1 && !s.repairing && !s.verificationOnly {
			reuse, err = r.reuseImplementation(ctx, &s)
			if err != nil {
				return err
			}
		}
		if !s.verificationOnly && !reuse {
			next, err := r.runWorkerStage(ctx, &s)
			if err != nil || next == stageFinished {
				return err
			}
			if next == stageRetry {
				continue
			}
		}
		if err := r.flushEffects(ctx); err != nil {
			return err
		}
		p, checks, next, err := r.runVerifyStage(ctx, &s)
		if err != nil || next == stageFinished {
			return err
		}
		if next == stageRetry {
			continue
		}
		if err := r.flushEffects(ctx); err != nil {
			return err
		}
		next, err = r.runReviewStage(ctx, &s, p, checks)
		if err != nil || next == stageFinished {
			return err
		}
		if next == stageRetry {
			continue
		}
		if err := r.flushEffects(ctx); err != nil {
			return err
		}
		next, err = r.completeExecution(ctx, &s, p)
		if next != stageRetry || err != nil {
			return err
		}
	}
}

type stageOutcome int

const (
	stageFinished stageOutcome = iota
	stageContinue
	stageRetry
)

func (r *execution) runWorkerStage(ctx context.Context, s *executionStages) (stageOutcome, error) {
	track := &r.retry
	r.finalSummary = ""
	r.executionResult = nil
	if r.recovery != nil && r.recovery.State == "scheduled" {
		r.recovery.State, r.recovery.Next = "retrying", nil
	}
	if err := r.progress(ctx, "implement"); err != nil {
		return stageFinished, err
	}
	w, decision, err := r.worker(ctx, s.feedback)
	if err != nil {
		return stageFinished, err
	}
	if decision.retry {
		s.failedTransport++
		r.recovery = &ports.NoticeRecovery{State: "exhausted", Reason: decision.reason,
			Failures: s.failedTransport, Limit: track.MaxAttempts, Event: decision.dispatch}
		if s.failedTransport < track.MaxAttempts {
			delay := max(decision.retryAfter, min(30*time.Second, time.Second<<min(s.failedTransport, 5)))
			until := time.Now().Add(delay)
			r.recovery.State, r.recovery.Next = "scheduled", &until
			if err := r.progress(ctx, "implement"); err != nil {
				return stageFinished, err
			}
			if err := r.backoff(ctx, until); err != nil {
				return stageFinished, err
			}
			return stageRetry, nil
		}
		r.noticeEvidence.RetryExhausted = true
	} else if r.recovery != nil && r.recovery.State == "retrying" {
		r.recovery.State = "interrupted"
		if decision.reason == "" && w.Status == ports.WorkerCompleted {
			r.recovery.State = "resolved"
		}
	}
	if decision.reason != "" {
		next := "Inspect the worker dispatch and failure evidence."
		if diagnostic := r.preExecutionDiagnostic(decision, w); diagnostic != "" {
			next = diagnostic
		}
		return stageFinished, r.block(ctx, decision.reason, next)
	}
	s.failedTransport = 0
	switch w.Status {
	case ports.WorkerNeedsInput:
		return stageFinished, r.question(ctx, w)
	case ports.WorkerBlocked:
		if s.repairing {
			r.noticeEvidence.Landing = "worker"
			return stageFinished, r.block(ctx, ports.ErrLandingRepairBlocked, r.text(w.NextStep, 2000))
		}
		if !w.Reported || len(w.AcceptanceSuggestions) == 0 || decision.changedProduct == "" || w.ExitCode != nil && *w.ExitCode != 0 {
			return stageFinished, r.block(ctx, "WORKER_BLOCKED", r.text(w.NextStep, 2000))
		}
		s.blockedProduct = decision.changedProduct
		var changed bool
		if err := withShort(ctx, func(call context.Context) error {
			diff, err := productDiff(call, r.engine.Products, r.wt)
			changed = len(diff.Files) != 0
			return err
		}); err != nil {
			return stageFinished, err
		}
		if !changed {
			return stageFinished, r.block(ctx, "WORKER_BLOCKED", r.text(w.NextStep, 2000))
		}
	case ports.WorkerFailed:
		return r.retryWorkerFailure(ctx, s, r.text(w.Summary, 4000), r.text(w.Blocker, 1000), nil)
	case ports.WorkerCompleted:
	default:
		return stageFinished, invalid(ports.ErrExecutionUnknown)
	}
	if next, err := r.checkRepair(ctx, s, w); err != nil || next != stageContinue {
		return next, err
	}
	track.passed("execution_failure")
	if w.Status == ports.WorkerCompleted && w.Reported {
		summary := r.text(w.Summary, 4096)
		r.executionResult = &ports.ExecutionResult{
			TaskID: r.binding.Task.ID, RunID: r.binding.RunID, Attempt: r.binding.Attempt,
			Generation: r.binding.Task.Generation, Summary: task.ResultText(summary),
		}
		if node := r.binding.Task.Node; node != nil {
			r.executionResult.NodeInstance = node.Instance
		}
		if r.task.Origin.Kind == contract.FeishuTaskOrigin {
			r.finalSummary = strings.TrimSpace(summary)
		}
	}
	return stageContinue, nil
}

func (r *execution) retryWorkerFailure(ctx context.Context, s *executionStages, summary, blocker string, coverage map[string]any) (stageOutcome, error) {
	track := &r.retry
	track.ExecutionFailures++
	// Only reported worker failures have a matching failed dispatch.
	// Incomplete repair coverage uses its own receipt for a completed dispatch.
	if coverage == nil {
		if err := r.event(ctx, "worker_failure_counted", map[string]any{"dispatch_id": r.workerDispatch.ID,
			"attempt": r.binding.Attempt, "execution_failures": track.ExecutionFailures}); err != nil {
			return stageFinished, err
		}
	}
	track.Category = "execution_failure"
	s.feedback = "Worker failed: " + summary + "\n" + blocker
	track.failure("execution_failure", r.failureKey(ctx, blocker, strings.Join(strings.Fields(summary), " ")),
		[]map[string]string{{"blocker": blocker, "summary": summary}})
	// Persist the failure and its signature together before any retry or STOP.
	if len(r.priorReview.items) > 0 {
		kind := "worker_repair_coverage"
		if coverage == nil {
			kind = "worker_repair_failure"
			coverage = map[string]any{"attempt": r.binding.Attempt, "dispatch_id": r.workerDispatch.ID, "complete": false}
		}
		// An earlier, ordinary worker failure may already have spent
		// part of this run's execution allowance before the first review.
		coverage["execution_failures"] = track.ExecutionFailures
		coverage["failure_signature"] = track.signature
		if err := r.event(ctx, kind, coverage); err != nil {
			return stageFinished, err
		}
	}
	if paused, err := r.repeatedPause(ctx, &s.feedback); paused {
		return stageFinished, err
	}
	if track.ExecutionFailures >= track.MaxExecutionFailures {
		return stageFinished, r.block(ctx, "WORKER_FAILED", s.feedback)
	}
	if err := r.progress(ctx, "implement"); err != nil {
		return stageFinished, err
	}
	return stageRetry, nil
}

func (r *execution) runVerifyStage(ctx context.Context, s *executionStages) (ports.Product, ports.CheckSet, stageOutcome, error) {
	track := &r.retry
	var emptyProduct ports.Product
	var emptyChecks ports.CheckSet
	track.Category = "verify"
	if err := r.progress(ctx, "verify"); err != nil {
		return emptyProduct, emptyChecks, stageFinished, err
	}
	p, violations, err := r.checkProduct(ctx)
	if err == nil && s.blockedProduct != "" && p.ID != s.blockedProduct {
		return emptyProduct, emptyChecks, stageFinished, r.block(ctx, ports.ErrProductChanged, "Inspect changes made after the worker attempt ended.")
	}
	if err != nil {
		if len(violations) == 0 {
			return emptyProduct, emptyChecks, stageFinished, err
		}
		retry, repairErr := r.guardrailFailure(ctx, p, violations, &s.feedback)
		if !retry {
			return emptyProduct, emptyChecks, stageFinished, repairErr
		}
		return emptyProduct, emptyChecks, stageRetry, nil
	}
	track.passed("guardrail")
	if repair, err := r.landingRepair(ctx, true); err != nil {
		return emptyProduct, emptyChecks, stageFinished, err
	} else if repair {
		s.repairing, s.feedback = true, landingRepairFeedback
		r.product = nil
		return emptyProduct, emptyChecks, stageRetry, nil
	}
	if err := r.requireLandingResolution(ctx); err != nil {
		return emptyProduct, emptyChecks, stageFinished, err
	}
	r.hostCheckReceipt = 0
	if handled, err := r.handoffChecks(ctx, p); handled || err != nil {
		return emptyProduct, emptyChecks, stageFinished, err
	}
	p, checks, err := r.check(ctx, p)
	if err != nil {
		return emptyProduct, emptyChecks, stageFinished, err
	}
	if checks.Failure == nil && (r.prep.Kind != ports.RunRecheck || checks.Passed) {
		r.product = &p
	}
	if !checks.Passed {
		retry, failureErr := r.checkFailure(ctx, p, checks, &s.feedback)
		if !retry {
			return emptyProduct, emptyChecks, stageFinished, failureErr
		}
		return emptyProduct, emptyChecks, stageRetry, nil
	}
	track.VerificationFailures = 0
	track.passed("checks")
	return p, checks, stageContinue, nil
}

func (r *execution) runReviewStage(ctx context.Context, s *executionStages, p ports.Product, checks ports.CheckSet) (stageOutcome, error) {
	if r.task.Reviewer == nil {
		return stageContinue, nil
	}
	track := &r.retry
	if r.prep.ChecksOnly {
		return stageFinished, r.finishChecksOnly(ctx, p)
	}
	s.reviewRound++
	track.Category = "review_rework"
	if err := r.progress(ctx, "review"); err != nil {
		return stageFinished, err
	}
	verdict, sessions, err := r.review(ctx, p, checks, s.reviewRound, r.priorReview.findings, s.reviewSessions)
	if err != nil {
		return stageFinished, err
	}
	s.reviewSessions = sessions
	if result := r.executionResult; result != nil {
		_, advisory := contract.PartitionFindings(verdict.Findings)
		allRisks := make([]string, 0, len(verdict.Risks)+len(advisory))
		allRisks = append(allRisks, verdict.Risks...)
		for _, finding := range advisory {
			allRisks = append(allRisks, contract.AdvisoryFindingRisk(finding))
		}
		result.Risks = nil
		result.RisksOmitted = max(0, len(allRisks)-20)
		for _, risk := range allRisks[:min(len(allRisks), 20)] {
			if text := task.ResultText(r.text(risk, 4096)); text != "" {
				result.Risks = append(result.Risks, text)
			} else {
				result.RisksOmitted++
			}
		}
	}
	switch verdict.Verdict {
	case "approve":
		if track.blockers != nil {
			track.ReviewDelta = &ports.ReviewBlockerDelta{NoLongerReported: len(track.blockers)}
			track.blockers = nil
		}
		r.priorReview = reviewRepair{}
	case "request_changes":
		track.ReviewReworks++
		s.feedback = ""
		if err := r.setReviewRepair(p.ID, verdict.Findings, verdict.CheckedItems, s.reviewRound+1); err != nil {
			return stageFinished, err
		}
		track.reviewFailure(verdict.Findings)
		if !s.verificationOnly && track.ReviewReworks >= track.MaxReviewRounds {
			blocking, advisory := contract.PartitionFindings(verdict.Findings)
			summarySource := blocking
			if len(summarySource) == 0 {
				summarySource = verdict.Findings
			}
			titles := make([]string, 0, min(len(summarySource), 4))
			for _, finding := range summarySource[:min(len(summarySource), 4)] {
				titles = append(titles, r.text(finding.Title, 160))
			}
			checkSummary := "No automated checks configured"
			if len(checks.Receipts) > 0 {
				checkSummary = fmt.Sprintf("Automated checks passed (%d criteria)", len(checks.Receipts))
			}
			r.reviewQuestion = fmt.Sprintf("Review round %d reached the limit of %d. %s. Latest review: %d blocking, %d advisory findings. %s. Answer +1 to +50 and resume, or stop the task.", track.ReviewReworks, track.MaxReviewRounds, checkSummary, len(blocking), len(advisory), strings.Join(titles, "; "))
			return stageFinished, r.block(ctx, "REVIEW_CHANGES_REQUESTED", r.reviewQuestion)
		}
		if paused, err := r.repeatedPause(ctx, &r.priorReview.feedback); paused {
			return stageFinished, err
		}
		if s.verificationOnly {
			return stageFinished, r.block(ctx, "REVIEW_CHANGES_REQUESTED", "Inspect the retained review findings.")
		}
		if err := r.progress(ctx, "review"); err != nil {
			return stageFinished, err
		}
		return stageRetry, nil
	case "blocked":
		return stageFinished, r.block(ctx, "REVIEW_BLOCKED", r.text(verdict.Summary, 2000))
	default:
		return stageFinished, invalid(ports.ErrInvalidEvidence)
	}
	return stageContinue, nil
}

func (r *execution) completeExecution(ctx context.Context, s *executionStages, p ports.Product) (stageOutcome, error) {
	r.retry.progress()
	if err := r.verifyProduct(ctx, p); err != nil {
		return stageFinished, err
	}
	if err := r.requireVerificationCoverage(ctx, p); err != nil {
		return stageFinished, err
	}
	if r.task.Spec.Contract.CommitOnCompletion && (r.prep.Kind != ports.RunRecheck || r.unpublishedVerificationRecovery()) {
		if r.engine.ActionPolicy.Decide(ports.PolicyGitPublication) == ports.PolicyDeny {
			r.noticeEvidence.Policy = ports.PolicyGitPublication
			return stageFinished, r.block(ctx, ports.ErrForbidden, "Action policy denies git_publication.")
		}
		// Only this call follows verification of the current product. A prior
		// attempt can also leave a product on the execution during verification.
		r.noticeEvidence.Landing = "publication"
		if repair, err := r.landingRepair(ctx, true); err != nil {
			return stageFinished, err
		} else if repair {
			s.repairing, s.feedback = true, landingRepairFeedback
			r.product = nil
			return stageRetry, nil
		}
		if err := r.requireLandingResolution(ctx); err != nil {
			return stageFinished, err
		}
		reason := ports.ErrHostFinalizationPending
		r.stage = "host_finalization"
		if err := r.settle(ctx, "blocked", &reason, "Resume to reconcile host Git finalization.", nil); err != nil {
			return stageFinished, err
		}
		if r.binding.Task.Kind != ports.StandaloneTask || r.binding.Task.Node != nil {
			return stageFinished, nil
		}
		// The original owner can finalize only the existing sealed
		// product. Product/input drift is checked again inside the fence.
		return stageFinished, r.publish(ctx)
	}
	return stageFinished, r.settle(ctx, "completed", nil, "", terminalNotice(r.task, r.binding.RunID, r.binding.Attempt, ports.NoticeCompletion, r.noticeEvidence))
}

func (r *execution) text(s string, limit int) string {
	if r.engine.Redact == nil {
		return ""
	}
	return bounded(r.engine.Redact(s), limit)
}

func (r *execution) failureKey(ctx context.Context, details ...string) string {
	call, cancel := short(ctx)
	defer cancel()
	p, err := r.engine.Products.Snapshot(call, r.wt)
	if err != nil || p.ID == "" {
		return ""
	}
	key, err := contract.Digest(append([]string{string(p.ID)}, details...))
	if err != nil {
		return ""
	}
	return string(key)
}

func (r *execution) question(ctx context.Context, w ports.WorkerResult) error {
	call, cancel := short(ctx)
	defer cancel()
	question := r.text(w.Summary, 8192)
	var clarification *ports.ClarificationPrompt
	if w.ProtocolVersion == ports.AgentProtocolV2 {
		if w.Question == nil || task.ValidateClarificationPrompt(w.Question.Prompt) != nil {
			return invalid(ports.ErrInvalidEvidence)
		}
		question = r.text(w.Question.Text, 8192)
		clarification = &w.Question.Prompt
		raw, err := document(clarification)
		if err != nil || r.engine.Redact == nil || r.engine.Redact(string(raw)) != string(raw) {
			return invalid(ports.ErrInvalidEvidence)
		}
	}
	if strings.TrimSpace(question) == "" {
		if r.engine.Redact == nil {
			return invalid(ports.ErrUnsupportedCapability)
		}
		return invalid(ports.ErrInvalidEvidence)
	}
	q, err := r.engine.Control.OpenQuestion(call, ports.Question{TaskID: r.binding.Task.ID, RunID: &r.binding.RunID,
		Kind: "clarification", Text: question, Clarification: clarification, Reason: r.text(w.Blocker, 2048)}, nil)
	if err != nil {
		return err
	}
	reason := ports.ErrorCode("NEEDS_INPUT")
	return r.settle(ctx, "waiting_input", &reason, "Answer "+string(q.ID)+" and explicitly resume the task.", nil)
}

func (r *execution) backoff(ctx context.Context, until time.Time) error {
	for time.Now().Before(until) {
		if err := r.requireRunning(ctx); err != nil {
			return err
		}
		if err := wait(ctx, min(poll, time.Until(until))); err != nil {
			return err
		}
	}
	return nil
}

// Verify whether a failed settlement was superseded by a terminal outcome.
func (r *execution) recordState(ctx context.Context) (ports.RunRecord, error) {
	call, cancel := short(ctx)
	defer cancel()
	return r.engine.Rows.Run(call, r.binding.RunID)
}

func (r *execution) incident(reason *ports.ErrorCode) *ports.Incident {
	if reason == nil {
		return nil
	}
	switch *reason {
	case ports.ErrExecutionUnknown, ports.ErrInputDeliveryUnknown, ports.ErrACPXDeliveryUnknown, ports.ErrInternal:
		return &ports.Incident{Run: r.binding, Reason: *reason, State: ports.EffectUnknown,
			Detail: []byte(`{"runtime_policy":"observer_only","next_action":"inspect_evidence"}`)}
	default:
		return nil
	}
}
