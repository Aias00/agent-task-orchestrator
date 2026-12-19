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

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
)

type Executor struct {
	Rows                ports.TaskRows
	Runs                ports.LocalRunTx
	Control             ports.LocalControlTx
	Material            ports.TaskMaterialTx
	Live                ports.LiveInputTx
	ACP                 ports.ACPJournal
	Verify              ports.VerificationTx
	Proof               ports.ProofReader
	Worktrees           ports.Worktrees
	Products            ports.Products
	Publication         ports.GitFinalizationTx
	Fence               ports.GitPublicationFence
	Inspector           ports.ProcessInspector
	Locks               ports.HostLocks
	Codec               ports.ContractCodec
	Checks              ports.HostChecks
	Packages            ports.ReviewPackages
	Workers             map[ports.ProviderKind]ports.WorkerAdapter
	Reviewers           map[ports.ProviderKind]ports.ReviewAdapter
	RuntimeRoot         string
	Version             string
	GuestTestConfigured bool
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
	reviewBudget         int
	reviewQuestion       string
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
	group                *ports.ProcessGroup
	children             sync.Mutex
	descendants          descendantSampler // guarded by children
	launched             bool
	activity             sync.Mutex
	lastActivity         time.Time
	live                 activityRecorder
	verificationDispatch *ports.EventRef
	verificationUnissued bool
	goTestKey            ed25519.PrivateKey
	recheckCandidate     *ports.ProductID
	shutdown             context.Context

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
	call, cancel := short(ctx)
	lease, err := e.Locks.Acquire(call, lockPath, true)
	cancel()
	if err != nil {
		return err
	}
	defer lease.Release()
	call, cancel = short(ctx)
	t, err := e.Rows.Task(call, p.Task.ID)
	if err != nil {
		cancel()
		return err
	}
	record, err := e.Rows.Run(call, p.RunID)
	if err != nil {
		cancel()
		return err
	}
	identity, err := e.Inspector.Identify(call, os.Getpid())
	if err != nil {
		cancel()
		return err
	}
	if t.Spec.Digest != p.Frozen.Digest || record.Binding.Task.ID != p.Task.ID || record.Kind != p.Kind || t.Worktree == nil ||
		t.Summary.Task.Repository.Key != p.Task.Repository.Key {
		cancel()
		return invalid(ports.ErrBindingChanged)
	}
	if t.Spec.CheckFiles != nil && (p.Task.Node != nil || t.Summary.Task.Node != nil) {
		cancel()
		return contract.ErrorDetail(ports.ErrUnsupportedCapability, &p.Task.ID, "check_files requires local execution without delegated checks.")
	}
	if record.Preparation != nil && (record.Preparation.ChecksOnly != p.ChecksOnly || record.Preparation.VerificationOnly != p.VerificationOnly) {
		cancel()
		return invalid(ports.ErrBindingChanged)
	}
	wt := Worktree(*t.Worktree)
	if p.Task.Kind == ports.ChildTask || p.Task.Kind == ports.FinalTask {
		if p.Worktree != nil {
			preparedTree := Worktree(*p.Worktree)
			if preparedTree.Path != wt.Path || preparedTree.Ref != wt.Ref || preparedTree.Base != wt.Base {
				cancel()
				return invalid(ports.ErrBindingChanged)
			}
			wt.Task, wt.Task.LocalTaskID = p.Task, preparedTree.Task.LocalTaskID
		}
	}
	if p.Kind != ports.RunHostGit {
		record, err = e.Runs.ClaimRun(call, ports.RunClaim{TaskID: p.Task.ID, RunID: p.RunID, Identity: identity, LaunchToken: p.LaunchToken, RuntimeVersion: e.Version,
			EnvironmentScope: contract.RunEnvironmentScope(p.Task, p.RunID)})
	}
	cancel()
	if err != nil {
		return err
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
		x.reviewBudget = record.Preparation.ReviewBudget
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
	err = x.event(ctx, kind, map[string]any{"run_id": p.RunID, "execution_policy": ports.ObserverOnly, "execution_deadline": nil,
		"legacy_timeout_seconds": record.LegacyTimeoutSeconds, "legacy_timeout_source": record.LegacyTimeoutSource})
	if err == nil {
		err = x.drive(ctx)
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
			call, cancel := short(ctx)
			stopped, stopErr := e.ParentStopped(call, *p.Task.ParentID)
			if stopErr == nil && stopped {
				_, stopErr = e.Runs.RequestStop(call, ports.StopRequest{TaskID: p.Task.ID, ExpectedRun: &p.RunID, RequireExpectedRun: true})
			}
			cancel()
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
	if errors.As(err, &api) && (api.Code == ports.ErrLandingRepairBlocked || t.Spec.CheckFiles != nil && api.Code == ports.ErrGuardrailViolation) {
		guidance = api.Message
	}
	return x.block(ctx, codeOf(err, ports.ErrInternal), guidance)
}

func (r *execution) stop(ctx context.Context) (bool, error) {
	call, cancel := short(ctx)
	defer cancel()
	record, err := r.engine.Rows.Run(call, r.binding.RunID)
	if err != nil {
		return false, err
	}
	if record.State != ports.RunRunning || !sameLedgerOwner(r.binding, record.Binding) {
		return false, invalid(ports.ErrBindingChanged)
	}
	if !record.Stop && r.shutdown != nil && r.shutdown.Err() != nil {
		reason := ports.ErrorCode("EXECUTOR_SHUTDOWN")
		_, err := r.engine.Runs.RequestStop(call, ports.StopRequest{TaskID: r.binding.Task.ID, ExpectedRun: &r.binding.RunID,
			RequireExpectedRun: true, Reason: &reason})
		return err == nil, err
	}
	if !record.Stop && r.prep.Task.ParentID != nil && r.engine.ParentStopped != nil {
		return r.engine.ParentStopped(call, *r.prep.Task.ParentID)
	}
	return record.Stop, nil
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
		Exec: ports.ExecHooks{Stop: r.stopAndSample, Activity: r.touch, Started: func(g ports.ProcessGroup) error {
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
		hooks.Exec.Dispatched = r.descendantDispatch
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
		return err
	}
	if ledger, ok := r.engine.Runs.(ports.RunProcessEvidenceTx); ok {
		err = ledger.RecordRunChildCleanup(call, r.binding, r.group.Leader, disposition)
	} else {
		err = r.engine.Runs.RecordChild(call, r.binding, nil)
	}
	if err != nil {
		return err
	}
	r.group = nil
	return nil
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
	return r.engine.Runs.SettleStop(call, ports.StopRequest{TaskID: r.binding.Task.ID, ExpectedRun: &r.binding.RunID}, disposition)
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
	if result := r.executionResult; result != nil && r.product != nil && result.ProductID == r.product.ID {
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
		return err
	}
	_, err = r.engine.Runs.SettleRun(call, outcome)
	return err
}

func (r *execution) block(ctx context.Context, code ports.ErrorCode, next string) error {
	return r.settle(ctx, "blocked", &code, next, terminalNotice(r.task, r.binding.RunID, r.binding.Attempt, ports.NoticeFailure, code))
}

func (r *execution) drive(ctx context.Context) error {
	call, cancel := short(ctx)
	wt, err := r.engine.Worktrees.Verify(call, r.wt)
	if err != nil {
		cancel()
		return err
	}
	r.wt = wt
	r.inputs, err = r.engine.Material.FreezeInputs(call, r.binding)
	cancel()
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
		track.MaxReviewRounds = max(1, r.task.Reviewer.MaxRounds)
	}
	if r.reviewBudget > 0 {
		track.MaxReviewRounds = r.reviewBudget
	}
	track.progress()
	var feedback string
	repairing, err := r.landingRepair(ctx, false)
	if err != nil {
		return err
	}
	if repairing {
		feedback = landingRepairFeedback
	}
	var previous []ports.Finding
	if r.reviewBudget > 0 {
		p := r.task.Product
		if p == nil || r.task.Reviewer == nil || r.engine.Proof == nil {
			return invalid(ports.ErrInvalidEvidence)
		}
		call, cancel := short(ctx)
		previous, err = r.engine.Proof.ReworkFindings(call, r.binding.Task.ID, p.Run.RunID, p.ID, r.task.Reviewer.Digest)
		cancel()
		if err != nil {
			return err
		}
		feedback, err = reviewFeedback(previous)
		if err != nil {
			return err
		}
	}
	var reviewSessions map[string]string
	var reviewRound, failedTransport int
	verificationOnly := r.verificationOnly()
	for attempt := ports.Attempt(1); ; attempt++ {
		r.binding.Attempt = attempt
		var blockedProduct ports.ProductID
		if err = r.requireRunning(ctx); err != nil {
			return err
		}
		if !verificationOnly {
			r.finalSummary = ""
			r.executionResult = nil
			if err = r.progress(ctx, "implement"); err != nil {
				return err
			}
			w, decision, err := r.worker(ctx, feedback)
			if err != nil {
				return err
			}
			if decision.retry && failedTransport+1 < track.MaxAttempts {
				failedTransport++
				if err := r.backoff(ctx, failedTransport, decision.retryAfter); err != nil {
					return err
				}
				continue
			}
			if decision.reason != "" {
				next := "Inspect the worker dispatch and failure evidence."
				if diagnostic := r.preExecutionDiagnostic(decision, w); diagnostic != "" {
					next = diagnostic
				}
				return r.block(ctx, decision.reason, next)
			}
			failedTransport = 0
			switch w.Status {
			case ports.WorkerNeedsInput:
				return r.question(ctx, w)
			case ports.WorkerBlocked:
				if repairing {
					return r.block(ctx, ports.ErrLandingRepairBlocked, r.text(w.NextStep, 2000))
				}
				if !w.Reported || len(w.AcceptanceSuggestions) == 0 || decision.changedProduct == "" || w.ExitCode != nil && *w.ExitCode != 0 {
					return r.block(ctx, "WORKER_BLOCKED", r.text(w.NextStep, 2000))
				}
				blockedProduct = decision.changedProduct
				call, cancel := short(ctx)
				diff, err := productDiff(call, r.engine.Products, r.wt)
				cancel()
				if err != nil {
					return err
				}
				if len(diff.Files) == 0 {
					return r.block(ctx, "WORKER_BLOCKED", r.text(w.NextStep, 2000))
				}
				track.passed("execution_failure")
			case ports.WorkerFailed:
				track.ExecutionFailures++
				track.Category = "execution_failure"
				summary, blocker := r.text(w.Summary, 4000), r.text(w.Blocker, 1000)
				feedback = "Worker failed: " + summary + "\n" + blocker
				track.failure("execution_failure", r.failureKey(ctx, blocker, strings.Join(strings.Fields(summary), " ")),
					[]map[string]string{{"blocker": blocker, "summary": summary}})
				if paused, err := r.repeatedPause(ctx, &feedback); paused {
					return err
				}
				if track.ExecutionFailures >= track.MaxExecutionFailures {
					return r.block(ctx, "WORKER_FAILED", feedback)
				}
				if err := r.progress(ctx, "implement"); err != nil {
					return err
				}
				continue
			case ports.WorkerCompleted:
				track.passed("execution_failure")
				if w.Reported {
					r.executionResult = &ports.ExecutionResult{TaskID: r.binding.Task.ID, RunID: r.binding.RunID, Attempt: r.binding.Attempt, Generation: r.binding.Task.Generation, Summary: task.ResultText(r.text(w.Summary, 4096))}
				}
				if r.executionResult != nil && r.binding.Task.Node != nil {
					r.executionResult.NodeInstance = r.binding.Task.Node.Instance
				}
				if w.Reported && r.task.Origin.Kind == contract.FeishuTaskOrigin {
					r.finalSummary = strings.TrimSpace(r.text(w.Summary, 4096))
				}
			default:
				return invalid(ports.ErrExecutionUnknown)
			}
		}
		track.Category = "verify"
		if err = r.progress(ctx, "verify"); err != nil {
			return err
		}
		p, violations, err := r.checkProduct(ctx)
		if err == nil && blockedProduct != "" && p.ID != blockedProduct {
			return r.block(ctx, ports.ErrProductChanged, "Inspect changes made after the worker attempt ended.")
		}
		if err != nil {
			if len(violations) == 0 {
				return err
			}
			retry, repairErr := r.guardrailFailure(ctx, p, violations, &feedback)
			if !retry {
				return repairErr
			}
			continue
		}
		track.passed("guardrail")
		if repair, err := r.landingRepair(ctx, true); err != nil {
			return err
		} else if repair {
			repairing, feedback = true, landingRepairFeedback
			r.product = nil
			continue
		}
		if err := r.requireLandingResolution(ctx); err != nil {
			return err
		}
		r.hostCheckReceipt = 0
		if handled, err := r.handoffChecks(ctx, p); handled || err != nil {
			return err
		}
		p, checks, err := r.check(ctx, p)
		if err != nil {
			return err
		}
		if checks.Failure == nil && (r.prep.Kind != ports.RunRecheck || checks.Passed) {
			r.product = &p
		}
		if !checks.Passed {
			retry, failureErr := r.checkFailure(ctx, p, checks, &feedback)
			if !retry {
				return failureErr
			}
			continue
		}
		track.VerificationFailures = 0
		track.passed("checks")
		if cfg := r.task.Reviewer; cfg != nil {
			if r.prep.ChecksOnly {
				return r.finishChecksOnly(ctx, p)
			}
			reviewRound++
			track.Category = "review_rework"
			if err = r.progress(ctx, "review"); err != nil {
				return err
			}
			verdict, sessions, err := r.review(ctx, p, checks, reviewRound, previous, reviewSessions)
			if err != nil {
				return err
			}
			reviewSessions = sessions
			if r.executionResult != nil {
				r.executionResult.Risks = nil
				r.executionResult.RisksOmitted = max(0, len(verdict.Risks)-20)
				for _, risk := range verdict.Risks[:min(len(verdict.Risks), 20)] {
					if text := task.ResultText(r.text(risk, 4096)); text != "" {
						r.executionResult.Risks = append(r.executionResult.Risks, text)
					}
				}
			}
			switch verdict.Verdict {
			case "approve":
			case "request_changes":
				track.ReviewReworks++
				previous = verdict.Findings
				feedback, err = reviewFeedback(previous)
				if err != nil {
					return err
				}
				track.reviewFailure(verdict.Findings)
				if !verificationOnly && reviewRound >= track.MaxReviewRounds {
					titles := make([]string, 0, min(len(verdict.Findings), 4))
					for _, finding := range verdict.Findings[:min(len(verdict.Findings), 4)] {
						titles = append(titles, r.text(finding.Title, 160))
					}
					checkSummary := "No automated checks configured"
					if len(checks.Receipts) > 0 {
						checkSummary = fmt.Sprintf("Automated checks passed (%d criteria)", len(checks.Receipts))
					}
					r.reviewQuestion = fmt.Sprintf("Review round %d reached the limit of %d. %s. Latest review: %d findings. %s. Answer +1 to +50 and resume, or stop the task.", reviewRound, track.MaxReviewRounds, checkSummary, len(verdict.Findings), strings.Join(titles, "; "))
					return r.block(ctx, "REVIEW_CHANGES_REQUESTED", r.reviewQuestion)
				}
				if paused, err := r.repeatedPause(ctx, &feedback); paused {
					return err
				}
				if verificationOnly {
					return r.block(ctx, "REVIEW_CHANGES_REQUESTED", "Inspect the retained review findings.")
				}
				if err := r.progress(ctx, "review"); err != nil {
					return err
				}
				continue
			case "blocked":
				return r.block(ctx, "REVIEW_BLOCKED", r.text(verdict.Summary, 2000))
			default:
				return invalid(ports.ErrInvalidEvidence)
			}
		}
		track.progress()
		if err = r.verifyProduct(ctx, p); err != nil {
			return err
		}
		if err = r.requireVerificationCoverage(ctx, p); err != nil {
			return err
		}
		if r.task.Spec.Contract.CommitOnCompletion && (r.prep.Kind != ports.RunRecheck || r.unpublishedVerificationRecovery()) {
			if repair, err := r.landingRepair(ctx, true); err != nil {
				return err
			} else if repair {
				repairing, feedback = true, landingRepairFeedback
				r.product = nil
				continue
			}
			if err := r.requireLandingResolution(ctx); err != nil {
				return err
			}
			reason := ports.ErrHostFinalizationPending
			r.stage = "host_finalization"
			if err = r.settle(ctx, "blocked", &reason, "Resume to reconcile host Git finalization.", nil); err != nil {
				return err
			}
			if r.binding.Task.Kind != ports.StandaloneTask || r.binding.Task.Node != nil {
				return nil
			}
			// The original owner can finalize only the existing sealed
			// product. Product/input drift is checked again inside the fence.
			return r.publish(ctx)
		}
		return r.settle(ctx, "completed", nil, "", terminalNotice(r.task, r.binding.RunID, r.binding.Attempt, ports.NoticeCompletion, ""))
	}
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
	if strings.TrimSpace(question) == "" {
		if r.engine.Redact == nil {
			return invalid(ports.ErrUnsupportedCapability)
		}
		return invalid(ports.ErrInvalidEvidence)
	}
	q, err := r.engine.Control.OpenQuestion(call, ports.Question{TaskID: r.binding.Task.ID, RunID: &r.binding.RunID,
		Kind: "clarification", Text: question, Reason: r.text(w.Blocker, 2048)}, nil)
	if err != nil {
		return err
	}
	reason := ports.ErrorCode("NEEDS_INPUT")
	return r.settle(ctx, "waiting_input", &reason, "Answer "+string(q.ID)+" and explicitly resume the task.", nil)
}

func (r *execution) backoff(ctx context.Context, attempt int, after time.Duration) error {
	delay := max(after, min(30*time.Second, time.Second<<min(attempt, 5)))
	until := time.Now().Add(delay)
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
