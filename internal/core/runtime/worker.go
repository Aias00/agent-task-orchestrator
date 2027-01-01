package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/notice"
	"github.com/Aias00/agent-task-orchestrator/internal/core/verification"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/provider"
)

type workerDecision struct {
	reason         ports.ErrorCode
	effect         ports.EffectState
	retry          bool
	retryAfter     time.Duration
	evidence       *failureEvidence
	diagnostic     *ports.WorkerTerminationDiagnostic
	changedProduct ports.ProductID
	dispatch       ports.EventID
}

type failureEvidence struct {
	Source       string          `json:"source"`
	Code         ports.ErrorCode `json:"code"`
	Category     string          `json:"category"`
	Phase        string          `json:"phase"`
	Execution    string          `json:"execution"`
	SideEffects  string          `json:"side_effects"`
	Origin       string          `json:"origin"`
	RetryAfter   *float64        `json:"retry_after_seconds"`
	QuotaReset   *time.Time      `json:"quota_reset_at,omitempty"`
	QuotaBinding ports.SHA256    `json:"quota_binding,omitempty"`
}

func classifyWorker(w ports.WorkerResult, runErr error, launched bool) workerDecision {
	code := ports.ErrorCode("")
	if w.FailureCode != nil {
		code = *w.FailureCode
	}
	if code == "" && runErr != nil {
		code = codeOf(runErr, ports.ErrExecutionUnknown)
	}
	var metadata struct {
		Failure *failureEvidence `json:"failure"`
	}
	_ = json.Unmarshal(w.Metadata, &metadata)
	f := metadata.Failure
	if w.Termination != nil {
		d := workerDecision{reason: ports.ErrExecutionUnknown, effect: ports.EffectUnknown, diagnostic: w.Termination, evidence: f}
		if w.Termination.NoSideEffect && w.Termination.Execution == "none" && w.Termination.SideEffects == "none" {
			d.reason = w.Termination.Code
			d.effect = ports.EffectNotIssued
		}
		return d
	}
	if f != nil && f.Phase == "pre_execution" && f.Execution == "none" && f.SideEffects == "none" {
		reason := f.Code
		if reason == "" {
			reason = ports.ErrLaunchFailed
		}
		d := workerDecision{reason: reason, effect: ports.EffectNotIssued, evidence: f}
		// Only machine evidence for a pre-execution transient permits
		// retry. Pipe errors, provider prose and absence prove no such fact.
		if !w.Reported && w.Status != ports.WorkerBlocked && w.Status != ports.WorkerNeedsInput &&
			!slices.Contains([]ports.ErrorCode{ports.ErrStopped, ports.ErrForbidden, ports.ErrExecutionUnknown,
				ports.ErrInputDeliveryUnknown, ports.ErrACPXDeliveryUnknown, "AUTH_BLOCKED", "MANUAL_REQUIRED", "NEEDS_INPUT"}, reason) &&
			slices.Contains([]string{"network", "rate_limit", "overload", "provider_error"}, f.Category) {
			if f.RetryAfter == nil || *f.RetryAfter >= 0 && *f.RetryAfter <= 30 {
				d.retry = true
				if f.RetryAfter != nil {
					d.retryAfter = time.Duration(*f.RetryAfter * float64(time.Second))
				}
			}
		}
		return d
	}
	if !launched && slices.Contains([]ports.ErrorCode{
		ports.ErrProviderExecutableMismatch, ports.ErrProviderProbeFailed, ports.ErrProviderProbeTimeout,
		"EXECUTABLE_UNAVAILABLE", "SANDBOX_UNAVAILABLE", ports.ErrCodexAppUnsupported, ports.ErrUnsupportedCapability,
	}, code) {
		return workerDecision{reason: code, effect: ports.EffectNotIssued}
	}
	if runErr == nil && w.Reported && slices.Contains([]ports.WorkerStatus{ports.WorkerCompleted, ports.WorkerBlocked, ports.WorkerNeedsInput, ports.WorkerFailed}, w.Status) {
		return workerDecision{effect: ports.EffectApplied}
	}
	reason := ports.ErrExecutionUnknown
	if code == ports.ErrInputDeliveryUnknown {
		reason = code
	}
	if code == "AUTH_BLOCKED" && w.AuthWitness != nil &&
		slices.Contains([]string{"stderr", "stdout_diagnostic", "terminal_error"}, *w.AuthWitness) {
		reason = code
	}
	return workerDecision{reason: reason, effect: ports.EffectUnknown, evidence: f}
}

func (r *execution) worker(ctx context.Context, feedback string) (ports.WorkerResult, workerDecision, error) {
	var result ports.WorkerResult
	var decision workerDecision
	r.workerDispatch, r.workerLoopback = ports.EventRef{}, ports.HostCheckProbe{}
	adapter := r.engine.Workers[r.agent.Kind]
	if adapter == nil || r.agent.Transport == ports.WorkerAppServer && r.engine.Live == nil {
		return result, decision, invalid(ports.ErrUnsupportedCapability)
	}
	var args []string
	if r.engine.WorkerOptions != nil {
		call, cancel := short(ctx)
		var err error
		args, err = r.engine.WorkerOptions(call, r.task, r.agent)
		cancel()
		if err != nil {
			return result, decision, err
		}
	}
	prompt, intent, err := r.material(ctx, feedback)
	if err == nil && len(args) > 0 {
		hash, hashErr := contract.Digest(args)
		if hashErr != nil {
			return result, decision, hashErr
		}
		intent.Assembly.Items = append(intent.Assembly.Items, ports.ContextItem{Kind: "controller_profile", Required: true, Included: true, Digest: &hash})
	}
	if err != nil {
		return result, decision, err
	}
	path, err := attemptDirectory(r.path, r.binding.Attempt)
	if err != nil {
		return result, decision, err
	}
	call, cancel := short(ctx)
	offer, err := r.engine.Material.OfferInputs(call, r.binding, r.inputs, ports.ProcessWorker, nil, intent.PromptSHA)
	if err == nil {
		if offer.ID != 0 {
			intent.Assembly.Items = append(intent.Assembly.Items, ports.ContextItem{
				Kind: "input_offer", Included: true, Ref: &offer, Digest: &r.inputs.Digest,
			})
		}
		intent, err = r.engine.Runs.OpenDispatch(call, intent)
	}
	cancel()
	if err != nil {
		return result, decision, err
	}
	if err = r.event(ctx, "worker_started", map[string]any{"attempt": r.binding.Attempt, "kind": r.agent.Kind, "dispatch_id": intent.Ref.ID}); err != nil {
		return result, decision, errors.Join(err, r.resolveWorker(ctx, intent, ports.EffectNotIssued, nil))
	}
	if err = r.requireRunning(ctx); err != nil {
		return result, decision, errors.Join(err, r.resolveWorker(ctx, intent, ports.EffectNotIssued, nil))
	}
	r.repairDiff = nil
	artifacts, capture := r.engine.Products.(ports.AttemptArtifacts)
	var before ports.AttemptBoundary
	if capture {
		before = r.attemptBoundary(ctx, artifacts, intent, nil, true)
		if err = r.requireRunning(ctx); err != nil {
			return result, decision, errors.Join(err, r.resolveWorker(ctx, intent, ports.EffectNotIssued, nil))
		}
	}
	r.children.Lock()
	r.launched = false
	r.children.Unlock()
	req := ports.WorkerRequest{Structured: ports.UsesStructuredMessages(adapter), RepairItems: slices.Clone(r.priorReview.items), Dispatch: intent, Worktree: r.wt.Path, RuntimeDir: path, Prompt: prompt,
		Sandbox: r.task.Spec.Contract.Sandbox, Agent: r.agent, ControllerArgs: args, Hooks: r.hooks(ports.WithWorkerPickup(ctx, intent.Ref.ID))}
	if req.Structured {
		req.CriterionIDs = make([]string, 0, len(r.task.Spec.Contract.Acceptance))
		for _, c := range r.task.Spec.Contract.Acceptance {
			req.CriterionIDs = append(req.CriterionIDs, c.ID)
		}
	}
	req.Hooks.Exec.Stdout = r.providerActivity("worker")
	req.Hooks.Event = r.workerActivityHook(intent, req.Hooks.Event)
	req.LoopbackProbeCommand = r.workerLoopbackCommand()
	req.PostgresProbeCommand = r.postgresProbeCommand()
	req.Hooks.WorkerPostgresProbe = func(ctx context.Context, state ports.Observation) error {
		if req.PostgresProbeCommand == "" || state != ports.ObservationWitnessed && state != ports.ObservationUnavailable {
			return invalid(ports.ErrInvalidEvidence)
		}
		return r.event(ctx, "worker_postgres_probe", map[string]any{"dispatch_id": intent.Ref.ID, "attempt": r.binding.Attempt, "capability": "darwin-pg-ipc", "state": state})
	}
	req.Hooks.WorkerLoopbackProbe = func(ctx context.Context, state ports.Observation) error {
		if state != ports.ObservationWitnessed && state != ports.ObservationUnavailable {
			return invalid(ports.ErrInvalidEvidence)
		}
		node := ports.NodeBinding{Instance: intent.Ref.SourceInstance}
		if r.binding.Task.Node != nil {
			node = *r.binding.Task.Node
		}
		actor := hostCheckActor(node, ports.ProcessWorker)
		probe, err := verification.LoopbackWitness(actor.Identity, state, "")
		if err != nil {
			return err
		}
		r.workerLoopback = probe
		return r.recordWorkerLoopback(ctx, actor.Identity, intent.Ref, probe)
	}
	if r.task.Spec.Contract.QuotaRecovery && r.binding.Task.Kind == ports.StandaloneTask && r.binding.Task.Node == nil {
		req.QuotaProbe = true
		if ledger, ok := r.engine.Rows.(interface {
			QuotaWorkerBinding(context.Context, ports.TaskID, ports.RunID) (ports.SHA256, error)
		}); ok {
			call, cancel := short(ctx)
			req.QuotaBinding, err = ledger.QuotaWorkerBinding(call, r.binding.Task.ID, r.binding.RunID)
			cancel()
			if err != nil {
				return result, decision, errors.Join(err, r.resolveWorker(ctx, intent, ports.EffectNotIssued, nil))
			}
		}
	}
	if r.agent.Transport == ports.WorkerAppServer {
		req.LiveInput = nativeDelivery{
			NativeDelivery: provider.NativeDelivery{Tx: r.engine.Live, Tasks: r.engine.Rows, Materials: r.engine.Material, Run: r.binding, Selected: r.inputs},
			localGrant: r.binding.Task.Node == nil && r.binding.Task.Kind == ports.StandaloneTask &&
				r.task.Origin.Kind != "cluster" && r.task.Origin.Kind != "cluster_host_git",
		}
	}
	if err = r.claimBudgetCall(ctx, ports.BudgetWorker, intent.Ref.ID, "", intent.SpecSHA); err != nil {
		if _, denied := err.(grantDenied); denied {
			err = errors.Join(err, r.resolveWorker(ctx, intent, ports.EffectNotIssued, nil))
		} else if codeOf(err, "") == ports.ErrStopped {
			// STOP may race the claim itself. Only the native journal can
			// confirm that this dispatch was never claimed.
			stopped := ports.ErrStopped
			err = errors.Join(err, r.resolveWorker(ctx, intent, ports.EffectNotIssued, &stopped))
		}
		return result, decision, err
	}
	var runErr error
	join := r.supervise(ctx, &req, before)
	result, runErr = adapter.RunWorker(ctx, req)
	previewErr := join()
	err = errors.Join(previewErr, r.cleanup(ctx))
	var after ports.AttemptBoundary
	if capture {
		after = r.attemptBoundary(ctx, artifacts, intent, &before, err == nil)
		// A single attempt describes the repair only when it started at the
		// reviewed product. Host edits or intervening attempts break that link.
		if r.priorReview.product != "" && before.Snapshot != nil && before.Snapshot.Product == r.priorReview.product &&
			after.Snapshot != nil && after.Artifact != "" {
			r.repairDiff = &ports.AttemptDiff{AttemptIdentity: after.AttemptIdentity, Dispatch: intent.Ref.ID,
				Before: before.Snapshot, After: after.Snapshot, Artifact: after.Artifact}
		}
	}
	if err != nil {
		return result, decision, err
	}
	r.children.Lock()
	launched := r.launched
	r.children.Unlock()
	decision = classifyWorker(result, runErr, launched)
	decision.dispatch = intent.Ref.ID
	prior, current := before.Snapshot, after.Snapshot
	if prior != nil && current != nil && prior.Base == r.wt.Base && current.Base == r.wt.Base &&
		contract.ValidProduct(prior.Product) && contract.ValidProduct(current.Product) && prior.Product != current.Product &&
		(r.task.Spec.Contract.CommitOnCompletion ||
			contract.ValidOID(prior.Tree) && contract.ValidOID(current.Tree) && prior.Tree != current.Tree) {
		decision.changedProduct = current.Product
		if decision.retry {
			decision.retry = false
			decision.reason, decision.effect = ports.ErrExecutionUnknown, ports.EffectUnknown
			decision.evidence = nil
		}
	}
	var pendingInput bool
	if req.LiveInput != nil {
		call, cancel = short(ctx)
		pending, readErr := r.engine.Live.UnresolvedLiveInput(call, r.binding.Task.ID)
		cancel()
		if readErr != nil {
			return result, decision, readErr
		}
		pendingInput = len(pending) != 0
		if pendingInput && decision.effect == ports.EffectNotIssued {
			// A durable offer defeats the adapter's claim that no effect was issued.
			decision = workerDecision{reason: ports.ErrInputDeliveryUnknown, effect: ports.EffectUnknown}
		}
	}
	if err = r.resolveWorker(ctx, intent, decision.effect, errorPointer(decision.reason)); err != nil {
		return result, decision, err
	}
	if stopped, stopErr := r.stop(ctx); stopErr != nil || stopped {
		if stopErr != nil {
			return result, decision, stopErr
		}
		return result, decision, invalid(ports.ErrStopped)
	}
	if decision.reason != "" {
		if err = r.workerFailure(ctx, decision, result, intent); err != nil {
			return result, decision, err
		}
	}
	receipt := map[string]any{"attempt": r.binding.Attempt, "status": result.Status, "dispatch_id": intent.Ref.ID,
		"reported": result.Reported, "failure_code": result.FailureCode, "exit_code": result.ExitCode}
	if result.ProtocolVersion == ports.AgentProtocolV2 && decision.effect == ports.EffectApplied && result.Reported {
		receipt["protocol_version"] = result.ProtocolVersion
		if len(result.SelfChecks) > 0 && !pendingInput {
			receipt["worker_self_checks"] = result.SelfChecks
		}
	}
	if result.Termination != nil {
		receipt["diagnostic"] = r.redactedTermination(result.Termination)
	}
	if decision.effect == ports.EffectApplied && result.Reported {
		r.workerDispatch = intent.Ref
		if len(result.AcceptanceSuggestions) == 0 && !pendingInput && decision.changedProduct != "" && len(r.priorReview.items) == 0 {
			result.AcceptanceSuggestions = postgresSuggestions(result, r.task.Spec.Contract.Acceptance)
		}
		var suggestions []string
		for _, criterion := range r.task.Spec.Contract.Acceptance {
			if slices.Contains(result.AcceptanceSuggestions, criterion.ID) {
				suggestions = append(suggestions, criterion.ID)
			}
			if len(suggestions) == 16 {
				break
			}
		}
		result.AcceptanceSuggestions = suggestions
		if len(suggestions) != 0 {
			receipt["acceptance_suggestions"] = suggestions
		}
	}
	if decision.effect == ports.EffectApplied && result.Reported && !pendingInput && result.BlockerDetails != nil &&
		(result.Status == ports.WorkerBlocked || result.Status == ports.WorkerNeedsInput) && r.engine.Redact != nil {
		raw, err := document(result.BlockerDetails)
		if err == nil && bytes.Equal(raw, []byte(r.engine.Redact(string(raw)))) {
			if details, err := contract.DecodeWorkerBlocker(raw); err == nil {
				receipt["blocker_details"] = details
			}
		}
	}
	if cleanup := result.TempCleanupFailure; cleanup != nil {
		receipt["temp_cleanup"] = map[string]string{"state": "failed", "directory": cleanup.Directory, "reason": cleanup.Reason}
	}
	if result.Native != nil && result.Native.ThreadID != "" && result.Native.TurnID != "" {
		digest, err := contract.Digest([]string{result.Native.ThreadID, result.Native.TurnID})
		if err != nil {
			return result, decision, err
		}
		receipt["native_binding_sha256"] = digest
	}
	if decision.reason == "AUTH_BLOCKED" {
		receipt["code"], receipt["auth_witness"] = decision.reason, result.AuthWitness
	}
	if r.preparedBudget != nil && decision.effect == ports.EffectApplied {
		if decision.reason != "" || pendingInput {
			receipt["budget_error"] = decision.reason
			if pendingInput {
				receipt["budget_error"] = ports.ErrInputDeliveryUnknown
			}
		}
	}
	event, err := document(receipt)
	if err != nil {
		return result, decision, err
	}
	if err = r.appendEvent(ctx, "worker_finished", event); err != nil {
		return result, decision, err
	}
	// Project only what survived the host policy and the successful receipt
	// write. Blocker, summary and next step are private worker prose.
	if details, ok := receipt["blocker_details"].(*ports.WorkerBlockerDetails); ok && len(event) <= contract.WorkerBlockerEventMaxBytes {
		r.noticeEvidence.Worker = notice.WorkerReport(details)
	}
	if pendingInput {
		return result, decision, invalid(ports.ErrInputDeliveryUnknown)
	}
	if req.LiveInput != nil {
		call, cancel = short(ctx)
		err = r.engine.Live.RevokeLiveInput(call, r.binding)
		cancel()
		if err != nil {
			return result, decision, err
		}
	}
	return result, decision, nil
}

func (r *execution) workerFailure(ctx context.Context, d workerDecision, result ports.WorkerResult, intent ports.DispatchIntent) error {
	f := failureEvidence{Source: "adapter", Code: d.reason, Category: "unknown", Phase: "submitted", Execution: "unknown", SideEffects: "unknown", Origin: "unknown"}
	if d.evidence != nil {
		f = *d.evidence
	}
	if d.diagnostic != nil {
		f.Source, f.Code, f.Category = d.diagnostic.Source, d.diagnostic.Code, "termination"
		f.Phase, f.Execution, f.SideEffects = "submitted", d.diagnostic.Execution, d.diagnostic.SideEffects
	}
	if d.effect == ports.EffectNotIssued {
		f.Phase, f.Execution, f.SideEffects = "pre_execution", "none", "none"
	}
	if d.reason == "AUTH_BLOCKED" && result.AuthWitness != nil {
		f.Source, f.Category = *result.AuthWitness, "auth"
	}
	// Only typed adapter evidence may supply a reset or a private binding.
	f.QuotaReset, f.QuotaBinding = nil, ""
	if q := result.Quota; q != nil && f.Category == "quota" && f.Source == "account_rate_limits" &&
		f.Code == ports.ErrProviderQuota && contract.ValidSHA(q.Binding) && !q.ResetAt.IsZero() {
		reset := q.ResetAt.UTC()
		f.QuotaReset, f.QuotaBinding = &reset, q.Binding
	}
	fingerprint, err := contract.Digest([]string{string(r.agent.Kind), string(r.agent.Transport), f.Source, string(f.Code), f.Category, f.Phase})
	if err != nil {
		return err
	}
	var cause ports.FailureCause
	var binding ports.SHA256
	if result.FailureCause.Known() {
		cause = result.FailureCause
		if contract.ValidSHA(result.FailureBinding) {
			binding = result.FailureBinding
		}
	}
	detail := r.preExecutionDiagnostic(d, result)
	if d.diagnostic != nil {
		d.diagnostic = r.redactedTermination(d.diagnostic)
	}
	return r.event(ctx, "worker_failure_evidence", struct {
		failureEvidence
		Provider    ports.ProviderKind                 `json:"provider"`
		Runtime     ports.WorkerTransport              `json:"runtime"`
		Fingerprint ports.SHA256                       `json:"fingerprint"`
		Attempt     ports.Attempt                      `json:"attempt"`
		Dispatch    ports.EventID                      `json:"dispatch_id"`
		SafeToRetry bool                               `json:"safe_to_retry"`
		Detail      string                             `json:"detail,omitempty"`
		Cause       ports.FailureCause                 `json:"failure_cause,omitempty"`
		Binding     ports.SHA256                       `json:"failure_binding_sha256,omitempty"`
		Diagnostic  *ports.WorkerTerminationDiagnostic `json:"diagnostic,omitempty"`
	}{f, r.agent.Kind, r.agent.Transport, fingerprint, r.binding.Attempt, intent.Ref.ID, d.retry, detail, cause, binding, d.diagnostic})
}

func (r *execution) redactedTermination(d *ports.WorkerTerminationDiagnostic) *ports.WorkerTerminationDiagnostic {
	if d == nil {
		return nil
	}
	c := *d
	c.Reason = r.text(c.Reason, 2048)
	c.Stdout = r.text(c.Stdout, 2048)
	c.Stderr = r.text(c.Stderr, 2048)
	return &c
}

func (r *execution) preExecutionDiagnostic(d workerDecision, result ports.WorkerResult) string {
	if d.diagnostic != nil {
		return r.text(d.diagnostic.Reason, 2000)
	}
	if d.effect == ports.EffectNotIssued {
		return r.text(result.PreExecutionDiagnostic, 2000)
	}
	return ""
}

func (r *execution) resolveWorker(ctx context.Context, intent ports.DispatchIntent, state ports.EffectState, reason *ports.ErrorCode) error {
	call, cancel := short(context.WithoutCancel(ctx))
	defer cancel()
	return r.engine.Runs.ResolveDispatch(call, intent, state, reason)
}

func errorPointer(code ports.ErrorCode) *ports.ErrorCode {
	if code == "" {
		return nil
	}
	return &code
}

func attemptDirectory(path string, attempt ports.Attempt) (string, error) {
	dir := filepath.Join(path, fmt.Sprintf("attempt-%d", attempt))
	return dir, privateDirectory(dir)
}
