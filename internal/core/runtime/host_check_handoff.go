package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/core/verification"
)

func (r *execution) workerLoopbackCommand() string {
	if r.engine.HostCheckProbeCommand != "" && r.agent.Kind == ports.ProviderCodex &&
		slices.ContainsFunc(r.task.Spec.Contract.Acceptance, func(c ports.Criterion) bool { return c.RequiresLoopback }) {
		return r.engine.HostCheckProbeCommand
	}
	return ""
}

func hostCheckActor(node ports.NodeBinding, role ports.ProcessRole, caps ...ports.CapabilityName) ports.HostCheckActor {
	return ports.HostCheckActor{Identity: ports.HostCheckIdentity{Principal: ports.PrincipalID("ato-" + string(role)), Role: role, Node: node},
		Capabilities: caps}
}

// handoffChecks runs only after a completed worker dispatch and the original
// product/guardrail checks. Host selection never uses the worker's result text.
func (r *execution) handoffChecks(ctx context.Context, p ports.Product) (bool, error) {
	if !slices.ContainsFunc(r.task.Spec.Contract.Acceptance, func(c ports.Criterion) bool { return c.RequiresLoopback }) {
		return false, nil
	}
	if r.workerDispatch.ID == 0 || r.task.Spec.CheckFiles != nil {
		return r.probeCheckOnlyHost(ctx)
	}
	tx := r.engine.HostCheckHandoffs
	if tx == nil {
		return false, invalid(ports.ErrUnsupportedCapability)
	}
	h, err := tx.ReadHostCheckHandoff(ctx, ports.HostCheckHandoffRef{Task: r.binding.Task.ID})
	if err != nil {
		return false, err
	}
	candidate, err := verification.ObserveHostCheckCandidate(ctx, r.engine.Products, r.wt)
	if err != nil {
		return false, err
	}
	if string(p.ID) != "product-"+string(candidate.SourceSHA) {
		return false, invalid(ports.ErrProductChanged)
	}
	// Keep the worker's exact candidate in the settlement before asking for
	// host approval. A later resume can verify these bytes without dispatching
	// the worker again.
	p.Run = r.binding
	p.ProducingAttempt = r.binding.Attempt
	p.Document, err = productDocument(p)
	if err != nil {
		return false, err
	}
	r.product = &p
	if h.State == ports.HostHandoffContinued && h.Continuation.Run == r.binding.RunID {
		if h.Input.Revision == r.inputs.Revision && h.Plan.Candidate == candidate {
			r.hostCheckReceipt = h.Open.ID
			return false, nil
		}
		if h.Plan.Execute.Executor.Node == h.Plan.Offer.Executor.Node {
			// A repaired local candidate gets ordinary independent checks,
			// with the continuation's existing verification retry budget.
			return r.probeCheckOnlyHost(ctx)
		}
	}
	if r.engine.HostCheckSites == nil {
		return false, invalid(ports.ErrUnsupportedCapability)
	}
	if err := r.engine.requirePolicy(ctx, ports.PolicyHostCheck, r.task, r.binding, "probe", r.inputs.Revision, r.inputs.Digest); err != nil {
		return false, err
	}
	node := ports.NodeBinding{Instance: r.workerDispatch.SourceInstance}
	if r.binding.Task.Node != nil {
		node = *r.binding.Task.Node
	}
	worker := hostCheckActor(node, ports.ProcessWorker, ports.CapabilityOfferHostCheck)
	authority := hostCheckActor(node, ports.ProcessExecutor, ports.CapabilityImportHostCheck, ports.CapabilityResumeHostCheck)
	probe := r.workerLoopback
	if probe.At.IsZero() {
		probe, err = verification.LoopbackWitness(worker.Identity, ports.ObservationUnsupported, ports.ErrUnsupportedCapability)
		if err != nil {
			return false, err
		}
		if err := r.recordWorkerLoopback(ctx, worker.Identity, r.workerDispatch, probe); err != nil {
			return false, err
		}
	}
	sites, err := r.engine.HostCheckSites(ctx, r.binding.Task, node)
	if err != nil {
		return false, err
	}
	var chosen ports.HostCheckSite
	var hostProbe ports.HostCheckProbe
	for _, site := range sites {
		identity := site.CheckIdentity()
		result, err := site.ProbeLoopback(ctx)
		if err != nil {
			result, err = verification.LoopbackWitness(identity, ports.ObservationUnavailable, ports.ErrHostCheckCapabilityMissing)
			if err != nil {
				return false, err
			}
		}
		if err := r.event(ctx, "host_loopback_observed", map[string]any{"actor": identity, "probe": result}); err != nil {
			return false, err
		}
		if chosen == nil || result.State == ports.ObservationWitnessed {
			chosen, hostProbe = site, result
		}
		if result.State == ports.ObservationWitnessed {
			break
		}
	}
	if chosen == nil {
		return true, r.block(ctx, ports.ErrHostCheckCapabilityMissing, "Authorize a check host for this repository and verify loopback bind and connect.")
	}
	host := ports.HostCheckActor{Identity: chosen.CheckIdentity(), Capabilities: []ports.CapabilityName{ports.CapabilityExecuteHostCheck}}
	plan := ports.HostCheckPlan{
		Version: ports.HostCheckHandoffVersion, Key: "host-check", Dispatch: r.workerDispatch, Attempt: r.binding.Attempt,
		Generation: r.binding.Task.Generation, ControlEpoch: r.binding.Task.ControlEpoch,
		Spec: r.task.Spec.Digest, InputRevision: r.inputs.Revision, InputSHA: r.inputs.Digest, Candidate: candidate, WorkerProbe: probe, HostProbe: &hostProbe,
		Offer:   ports.HostCheckRequirement{Capability: ports.CapabilityOfferHostCheck, Executor: worker.Identity},
		Execute: ports.HostCheckRequirement{Capability: ports.CapabilityExecuteHostCheck, Executor: host.Identity},
		Import:  ports.HostCheckRequirement{Capability: ports.CapabilityImportHostCheck, Executor: authority.Identity},
		Resume:  ports.HostCheckRequirement{Capability: ports.CapabilityResumeHostCheck, Executor: authority.Identity},
	}
	for _, criterion := range r.task.Spec.Contract.Acceptance {
		if criterion.RequiresLoopback && criterion.Kind == ports.CommandCriterion {
			for _, argv := range criterion.Checks {
				plan.Commands = append(plan.Commands, ports.HostCheckCommand{Criterion: criterion.ID, Argv: argv})
			}
		}
	}
	if err := r.engine.requirePolicy(ctx, ports.PolicyHostCheck, r.task, r.binding, candidate, r.inputs.Revision, r.inputs.Digest); err != nil {
		return false, err
	}
	row, err := r.engine.Rows.Task(ctx, r.binding.Task.ID)
	if err != nil {
		return false, err
	}
	if err := r.requireRunning(ctx); err != nil {
		return false, err
	}
	var notify *ports.Notification
	if hostProbe.State != ports.ObservationWitnessed {
		notify = terminalNotice(r.task, r.binding.RunID, r.binding.Attempt, ports.NoticeFailure, ports.NoticeEvidence{Reason: ports.ErrHostCheckCapabilityMissing})
	}
	h, err = tx.OpenHostCheckHandoff(ctx, worker, ports.HostCheckHandoffOpen{
		Run: r.binding, ExpectedRevision: row.Revision, Plan: plan, Notify: notify,
	})
	if err != nil {
		return true, err
	}
	r.stage = "host_check_handoff"
	// The cluster scheduler uses the original authoritative task fence to
	// choose a site and to commit the receipt's ordinary input.
	if r.binding.Task.Node != nil || hostProbe.State != ports.ObservationWitnessed {
		return true, nil
	}
	receipt, err := r.executeHostHandoff(ctx, h, chosen, host, hostProbe)
	if err != nil {
		return true, err
	}
	// The local DAG owns the next launch and its input checkpoint.
	if r.binding.Task.Kind != ports.StandaloneTask {
		return true, nil
	}
	return true, r.importHostReceipt(ctx, h, authority, receipt)
}

func (r *execution) recordWorkerLoopback(ctx context.Context, actor ports.HostCheckIdentity, dispatch ports.EventRef, probe ports.HostCheckProbe) error {
	return r.event(ctx, "worker_loopback_observed", map[string]any{
		"actor": actor, "probe": probe, "dispatch": dispatch, "attempt": r.binding.Attempt,
	})
}

func (r *execution) probeCheckOnlyHost(ctx context.Context) (bool, error) {
	// A final or explicit recheck run has no worker step to hand off.
	// Its ordinary check runner is already bound to the local execution host.
	if r.inputs.Ref == nil {
		return false, invalid(ports.ErrInvalidEvidence)
	}
	node := ports.NodeBinding{Instance: r.inputs.Ref.SourceInstance}
	if r.binding.Task.Node != nil {
		node = *r.binding.Task.Node
	}
	if r.engine.HostCheckSites == nil {
		return false, invalid(ports.ErrUnsupportedCapability)
	}
	sites, err := r.engine.HostCheckSites(ctx, r.binding.Task, node)
	if err != nil {
		return false, err
	}
	for _, site := range sites {
		actor := site.CheckIdentity()
		if actor.Node != node || actor.Role != ports.ProcessCheck {
			continue
		}
		probe, err := site.ProbeLoopback(ctx)
		if err != nil {
			return false, err
		}
		if err := r.event(ctx, "host_loopback_observed", map[string]any{"actor": actor, "probe": probe}); err != nil {
			return false, err
		}
		if probe.State == ports.ObservationWitnessed {
			return false, nil
		}
	}
	return true, r.block(ctx, ports.ErrHostCheckCapabilityMissing, "Verify loopback bind and connect on the bound execution host.")
}

func (r *execution) importHostReceipt(ctx context.Context, h ports.HostCheckHandoff, authority ports.HostCheckActor, receipt ports.HostCheckReceipt) error {
	ref := ports.HostCheckHandoffRef{Task: r.binding.Task.ID, Open: h.Open.ID}
	input, err := r.engine.HostCheckHandoffs.ImportHostCheckReceipt(ctx, authority, ref, ports.HostCheckImport{
		Key: "import", Receipt: receipt.Event.ID, Digest: receipt.Digest,
	})
	if err == nil && r.engine.HostCheckLauncher != nil {
		r.hostCheckContinuation = &pendingHostContinuation{ref: ref, actor: authority, input: input}
	}
	return err
}

func (r *execution) executeHostHandoff(ctx context.Context, h ports.HostCheckHandoff, site ports.HostCheckSite, actor ports.HostCheckActor, probe ports.HostCheckProbe) (ports.HostCheckReceipt, error) {
	if err := r.engine.requirePolicy(ctx, ports.PolicyHostCheck, r.task, r.binding, h.Plan.Candidate, h.Plan.InputRevision, h.Plan.InputSHA); err != nil {
		return ports.HostCheckReceipt{}, err
	}
	tx := r.engine.HostCheckHandoffs
	ref := ports.HostCheckHandoffRef{Task: r.binding.Task.ID, Open: h.Open.ID}
	lease, fresh, err := tx.ClaimHostCheckHandoff(ctx, actor, ref, ports.HostCheckClaim{
		Key: "execute", PlanSHA: h.PlanSHA, Probe: probe, TTL: time.Hour,
	})
	if err != nil {
		return ports.HostCheckReceipt{}, err
	}
	if !fresh {
		return ports.HostCheckReceipt{}, invalid(ports.ErrExecutionUnknown)
	}
	stop := func(ctx context.Context) (bool, error) {
		if r.shutdown != nil && r.shutdown.Err() != nil {
			return true, nil
		}
		current, err := tx.ReadHostCheckHandoff(ctx, ref)
		if err != nil {
			return false, err
		}
		switch current.State {
		case ports.HostHandoffInactive:
			return true, nil
		case ports.HostHandoffClaimed:
			if current.Leases[len(current.Leases)-1].Event.ID == lease.Event.ID {
				if r.binding.Task.ParentID != nil && r.engine.ParentStopped != nil {
					return r.engine.ParentStopped(ctx, *r.binding.Task.ParentID)
				}
				return false, nil
			}
		}
		return false, invalid(ports.ErrLeaseLost)
	}
	hooks := ports.ExecHooks{Stop: stop, Activity: r.touch}
	var reapErr error
	var group *ports.ProcessGroup
	if ledger, ok := tx.(ports.HostCheckProcessTx); ok && actor.Identity.Node == h.Plan.Offer.Executor.Node {
		hooks.Started = func(started ports.ProcessGroup) error {
			if started.PGID != started.Leader.PID {
				return invalid(ports.ErrInvalidEvidence)
			}
			call, cancel := short(ctx)
			defer cancel()
			if err := ledger.RecordHostCheckProcess(call, actor, ref, lease.Event.ID, started.Leader, false); err != nil {
				return err
			}
			group = &started
			return nil
		}
		hooks.Reaped = func(_ context.Context, child ports.ProcessIdentity, _ bool) {
			call, cancel := short(context.WithoutCancel(ctx))
			defer cancel()
			reapErr = ledger.RecordHostCheckProcess(call, actor, ref, lease.Event.ID, child, true)
			if reapErr == nil {
				group = nil
			}
		}
	}
	report, err := site.ExecuteHandoff(ctx, ref, lease, hooks)
	leaseExpired := err != nil && !time.Now().Before(lease.ExpiresAt)
	local := r.binding.Task.Kind == ports.StandaloneTask && r.binding.Task.Node == nil
	localStopped := local &&
		(r.shutdown != nil && r.shutdown.Err() != nil || ctx.Err() != nil || codeOf(err, "") == ports.ErrStopped || leaseExpired)
	if group != nil {
		// A stop or failed dispatch can close the gate before the regular
		// reaper runs. Use the same PID-birth and process-group checks.
		call, cancel := short(context.WithoutCancel(ctx))
		_, cleanupErr := stopGroup(call, r.engine.Inspector, *group)
		cancel()
		if cleanupErr != nil {
			reapErr = cleanupErr
		} else {
			hooks.Reaped(ctx, group.Leader, false)
		}
	}
	err = errors.Join(err, reapErr)
	if localStopped {
		disposition := ports.ProcessExited
		if reapErr != nil || codeOf(err, "") == ports.ErrCleanupBlocked {
			disposition = ports.ProcessUnknown
		}
		return ports.HostCheckReceipt{}, errors.Join(err, r.settleLocalHostCheckStop(ctx, disposition))
	}
	if err != nil {
		return ports.HostCheckReceipt{}, err
	}
	receipt, err := tx.RecordHostCheckReceipt(ctx, actor, ref, report)
	if err != nil && local && !time.Now().Before(lease.ExpiresAt) {
		return ports.HostCheckReceipt{}, errors.Join(err, r.settleLocalHostCheckStop(ctx, ports.ProcessExited))
	}
	return receipt, err
}

func (r *execution) settleLocalHostCheckStop(ctx context.Context, disposition ports.ProcessDisposition) error {
	call, cancel := short(context.WithoutCancel(ctx))
	defer cancel()
	code := ports.ErrStopped
	q := ports.StopRequest{TaskID: r.binding.Task.ID, ExpectedRun: &r.binding.RunID, RequireExpectedRun: true, Reason: &code}
	if _, err := r.engine.Runs.RequestStop(call, q); err != nil {
		return err
	}
	if r.stage == "host_check_handoff" {
		// Execute will observe STOP and settle it using the retained
		// child witness. Manual retries have no outer executor.
		return invalid(ports.ErrStopped)
	}
	if err := r.engine.Runs.SettleStop(call, q, disposition); err != nil {
		return err
	}
	if disposition == ports.ProcessUnknown {
		return invalid(ports.ErrCleanupBlocked)
	}
	return invalid(ports.ErrStopped)
}

func (r *execution) recoverLocalHostCheck(ctx context.Context, h ports.HostCheckHandoff) error {
	if h.Plan == nil || h.Open == nil || h.Open.RunID == nil || *h.Open.RunID != r.binding.RunID ||
		len(h.Leases) == 0 || h.Plan.Offer.Executor.Node != h.Plan.Execute.Executor.Node {
		return invalid(ports.ErrBindingChanged)
	}
	call, cancel := short(context.WithoutCancel(ctx))
	defer cancel()
	run, err := r.engine.Rows.Run(call, r.binding.RunID)
	if err != nil {
		return err
	}
	disposition := ports.ProcessExited
	if run.Child != nil {
		disposition = ports.ProcessUnknown
		ledger, ok := r.engine.HostCheckHandoffs.(ports.HostCheckProcessTx)
		if ok && r.engine.Inspector != nil {
			group := ports.ProcessGroup{PGID: run.Child.PID, Leader: *run.Child}
			if state, err := stopGroup(call, r.engine.Inspector, group); err == nil {
				ref := ports.HostCheckHandoffRef{Task: r.binding.Task.ID, Open: h.Open.ID}
				actor := ports.HostCheckActor{Identity: h.Plan.Execute.Executor, Capabilities: []ports.CapabilityName{ports.CapabilityExecuteHostCheck}}
				if err = ledger.RecordHostCheckProcess(call, actor, ref, h.Leases[len(h.Leases)-1].Event.ID, *run.Child, true); err == nil {
					disposition = state
				}
			}
		}
	}
	return r.settleLocalHostCheckStop(call, disposition)
}

func (r *execution) hostReceiptContext(ctx context.Context) (ports.JSONDocument, *ports.EventRef, error) {
	if r.prep.Kind != ports.RunResume || r.engine.HostCheckHandoffs == nil {
		return nil, nil, nil
	}
	h, err := r.engine.HostCheckHandoffs.ReadHostCheckHandoff(ctx, ports.HostCheckHandoffRef{Task: r.binding.Task.ID})
	if err != nil || h.Continuation == nil || h.Continuation.Run != r.binding.RunID {
		return nil, nil, err
	}
	if h.Receipt == nil || h.Input == nil || !slices.ContainsFunc(ports.ActiveInputs(r.inputs.Records),
		func(row ports.InputRecord) bool { return row.ID == h.Input.InputID && row.Revision == h.Input.Revision }) {
		return nil, nil, invalid(ports.ErrInvalidEvidence)
	}
	type commandOutcome struct {
		Criterion string                `json:"criterion_id"`
		Result    ports.HostCheckResult `json:"result"`
		Code      ports.ErrorCode       `json:"code,omitempty"`
		ExitCode  *int                  `json:"exit_code,omitempty"`
		Excerpt   string                `json:"excerpt,omitempty"`
	}
	results := make([]commandOutcome, 0, min(len(h.Plan.Commands), 64))
	for i, cmd := range h.Receipt.Report.Commands {
		if i >= len(h.Plan.Commands) {
			return nil, nil, invalid(ports.ErrInvalidEvidence)
		}
		if cmd.Result == ports.HostCheckFailed && len(results) < 64 {
			results = append(results, commandOutcome{h.Plan.Commands[i].Criterion, cmd.Result, cmd.Code, cmd.ExitCode, r.text(cmd.Excerpt, 512)})
		}
	}
	raw, err := json.Marshal(struct {
		Ref       ports.EventRef           `json:"receipt"`
		Digest    ports.SHA256             `json:"receipt_sha256"`
		Executor  ports.HostCheckIdentity  `json:"executor"`
		Candidate ports.HostCheckCandidate `json:"candidate"`
		Failures  []commandOutcome         `json:"failures"`
	}{h.Receipt.Event, h.Receipt.Digest, h.Receipt.Executor, h.Plan.Candidate, results})
	return raw, &h.Receipt.Event, err
}

type pendingHostContinuation struct {
	ref   ports.HostCheckHandoffRef
	actor ports.HostCheckActor
	input ports.HostCheckInput
	run   ports.RunID
}

func (r *execution) launchHostContinuation(ctx context.Context) error {
	pending := r.hostCheckContinuation
	call, cancel := short(ctx)
	defer cancel()
	current, err := verification.ObserveHostCheckCandidate(call, r.engine.Products, r.wt)
	if err != nil {
		return err
	}
	row, err := r.engine.Rows.Task(call, pending.ref.Task)
	if err != nil {
		return err
	}
	id, err := contract.NewID("run")
	if err != nil {
		return err
	}
	prep := ports.RunPreparation{Task: row.Summary.Task, RunID: ports.RunID(id), Kind: ports.RunResume,
		ExpectedRowRevision: row.Revision, Frozen: row.Spec}
	_, err = r.engine.HostCheckHandoffs.PrepareHostCheckContinuation(call, pending.actor, pending.ref, ports.HostCheckResume{
		Key: "resume", Input: pending.input.Event.ID, Candidate: current,
	}, prep)
	if err != nil {
		return err
	}
	pending.run = prep.RunID
	receipt, err := r.engine.HostCheckLauncher.Launch(ctx, prep)
	if receipt.State == ports.EffectApplied {
		return nil
	}
	return errors.Join(err, fmt.Errorf("host check continuation launch state: %s", receipt.State))
}

// RetryHostCheck advances a retained local handoff. An expired execution
// requires prior-process reconciliation at the authority before a new claim.
func (e *Executor) RetryHostCheck(ctx context.Context, target ports.TaskBinding) (ports.ControlReceipt, error) {
	out := ports.ControlReceipt{Task: target, State: ports.EffectPrepared}
	if target.Kind != ports.StandaloneTask || target.Node != nil ||
		e.HostCheckHandoffs == nil || e.HostCheckLauncher == nil || e.HostCheckSites == nil {
		return out, invalid(ports.ErrUnsupportedCapability)
	}
	path, err := WorktreeLockPath(e.StateRoot, target.ID)
	if err != nil {
		return out, err
	}
	call, cancel := short(ctx)
	lock, err := e.Locks.Acquire(call, path, true)
	cancel()
	if err != nil {
		return out, err
	}
	defer lock.Release()
	row, err := e.Rows.Task(ctx, target.ID)
	if err != nil {
		return out, err
	}
	if row.Stop || row.Worktree == nil || row.Summary.Task.Kind != ports.StandaloneTask || row.Summary.Task.Node != nil {
		return out, invalid(ports.ErrNotResumable)
	}
	h, err := e.HostCheckHandoffs.ReadHostCheckHandoff(ctx, ports.HostCheckHandoffRef{Task: target.ID})
	if err != nil {
		return out, err
	}
	switch h.State {
	case ports.HostHandoffClaimed, ports.HostHandoffExpired:
		// We hold the exclusive worktree lock. A claimed check left
		// behind here has no current executor to complete the handoff.
		if h.Open == nil || h.Open.RunID == nil {
			return out, invalid(ports.ErrInvalidEvidence)
		}
		r := execution{engine: e, binding: ports.RunBinding{Task: target, RunID: *h.Open.RunID}}
		return out, r.recoverLocalHostCheck(ctx, h)
	case ports.HostHandoffPending, ports.HostHandoffReceived, ports.HostHandoffImported:
	default:
		return out, invalid(ports.ErrNotResumable)
	}
	if h.StoredInput == nil || h.Input == nil && *h.StoredInput != h.Plan.InputRevision ||
		h.Input != nil && *h.StoredInput != h.Input.Revision {
		return out, invalid(ports.ErrInputPending)
	}
	original, err := e.Rows.Run(ctx, *h.Open.RunID)
	if err != nil {
		return out, err
	}
	dir, err := runDirectory(e.RuntimeRoot, target.ID, original.Binding.RunID)
	if err != nil {
		return out, err
	}
	r := execution{engine: e, binding: original.Binding, path: dir, wt: Worktree(*row.Worktree)}
	candidate, err := verification.ObserveHostCheckCandidate(ctx, e.Products, r.wt)
	if err != nil {
		return out, err
	}
	if candidate != h.Plan.Candidate {
		return out, invalid(ports.ErrProductChanged)
	}
	if h.Receipt == nil {
		h.Receipt, err = r.executeRetainedHostCheck(ctx, target, h)
		if err != nil {
			return out, err
		}
	}

	authority := hostCheckActor(h.Plan.Offer.Executor.Node, ports.ProcessExecutor, ports.CapabilityImportHostCheck, ports.CapabilityResumeHostCheck)
	if err := r.importHostReceipt(ctx, h, authority, *h.Receipt); err != nil {
		return out, err
	}
	if err := lock.Release(); err != nil {
		return out, err
	}
	if err := r.launchHostContinuation(ctx); err != nil {
		return out, err
	}
	out.RunID, out.State = &r.hostCheckContinuation.run, ports.EffectApplied
	return out, nil
}

func (r *execution) executeRetainedHostCheck(ctx context.Context, target ports.TaskBinding, h ports.HostCheckHandoff) (*ports.HostCheckReceipt, error) {
	sites, err := r.engine.HostCheckSites(ctx, target, h.Plan.Offer.Executor.Node)
	if err != nil {
		return nil, err
	}
	for _, site := range sites {
		identity := site.CheckIdentity()
		if identity != h.Plan.Execute.Executor {
			continue
		}
		probe, err := site.ProbeLoopback(ctx)
		if err != nil {
			return nil, err
		}
		if probe.State != ports.ObservationWitnessed {
			break
		}
		receipt, err := r.executeHostHandoff(ctx, h, site, ports.HostCheckActor{
			Identity: identity, Capabilities: []ports.CapabilityName{ports.CapabilityExecuteHostCheck},
		}, probe)
		return &receipt, err
	}
	return nil, contract.ErrorDetail(ports.ErrHostCheckHandoffPending, &target.ID,
		"The bound execution host still needs a current successful loopback bind and connect probe.")
}

// AdvanceMemberHostCheck performs only the pending local check effect. The
// DAG still owns the input checkpoint and resume of the original member.
func (e *Executor) AdvanceMemberHostCheck(ctx context.Context, target ports.TaskBinding, run ports.RunID) error {
	if target.Kind != ports.ChildTask || target.Node != nil || target.ParentID == nil || e.HostCheckHandoffs == nil || e.HostCheckSites == nil {
		return invalid(ports.ErrUnsupportedCapability)
	}
	path, err := WorktreeLockPath(e.StateRoot, target.ID)
	if err != nil {
		return err
	}
	call, cancel := short(ctx)
	lock, err := e.Locks.Acquire(call, path, true)
	cancel()
	if err != nil {
		return err
	}
	defer lock.Release()
	h, err := e.HostCheckHandoffs.ReadHostCheckHandoff(ctx, ports.HostCheckHandoffRef{Task: target.ID})
	if err != nil || h.State != ports.HostHandoffPending {
		return err
	}
	if h.Open == nil || h.Open.RunID == nil || *h.Open.RunID != run || h.Plan == nil ||
		target.Generation == nil || h.Plan.Generation == nil || *target.Generation != *h.Plan.Generation ||
		target.ControlEpoch == nil || h.Plan.ControlEpoch == nil || *target.ControlEpoch != *h.Plan.ControlEpoch {
		return invalid(ports.ErrBindingChanged)
	}
	row, err := e.Rows.Task(ctx, target.ID)
	if err != nil {
		return err
	}
	if row.Stop || row.Worktree == nil {
		return invalid(ports.ErrNotResumable)
	}
	wt := Worktree(*row.Worktree)
	checkout := ports.TaskID(filepath.Base(wt.Path))
	wt.Task.LocalTaskID = &checkout
	candidate, err := verification.ObserveHostCheckCandidate(ctx, e.Products, wt)
	if err != nil {
		return err
	}
	if candidate != h.Plan.Candidate {
		return invalid(ports.ErrProductChanged)
	}
	previous, err := e.Rows.Run(ctx, run)
	if err != nil {
		return err
	}
	previous.Binding.Task = target
	dir, err := runDirectory(e.RuntimeRoot, target.ID, run)
	if err != nil {
		return err
	}
	r := execution{engine: e, binding: previous.Binding, wt: wt, path: dir}
	_, err = r.executeRetainedHostCheck(ctx, target, h)
	if codeOf(err, "") == ports.ErrHostCheckHandoffPending {
		return nil
	}
	return err
}

func (r *execution) appendHostCheckMaterial(ctx context.Context, prompt *strings.Builder, intent *ports.DispatchIntent, data map[string]any) (bool, error) {
	ledger, ok := r.engine.Rows.(ports.HostCheckHandoffTx)
	if !ok || r.prep.Kind != ports.RunResume {
		return false, nil
	}
	call, cancel := short(ctx)
	defer cancel()
	h, err := ledger.ReadHostCheckHandoff(call, ports.HostCheckHandoffRef{Task: r.binding.Task.ID})
	if err != nil {
		return false, err
	}
	if h.Continuation == nil || h.Continuation.Run != r.binding.RunID || h.Continuation.Assessment == nil {
		return false, nil
	}
	if !task.HostCheckInputMatches(h, r.binding.RunID, r.inputs) {
		return false, invalid(ports.ErrInputPending)
	}
	assessment := *h.Continuation.Assessment
	if observer, ok := r.engine.Products.(ports.HostCheckCandidateObserver); ok {
		current, err := observer.ObserveHostCheckCandidate(call, r.wt)
		if err != nil {
			return false, err
		}
		assessment = task.AssessHostCheck(h, current)
	}
	detail, err := document(struct {
		Environment *ports.HostCheckEnvironment `json:"host_environment"`
		Assessment  ports.HostCheckAssessment   `json:"assessment"`
		Receipt     ports.EventID               `json:"receipt_event_id"`
		Digest      ports.SHA256                `json:"receipt_sha256"`
	}{h.Receipt.Report.Environment, assessment, h.Receipt.Event.ID, h.Receipt.Digest})
	if err != nil {
		return false, err
	}
	content := string(detail)
	if r.engine.Redact != nil {
		content = r.engine.Redact(content)
	}
	digest := contract.SHA256([]byte(content))
	intent.Assembly.Items = append(intent.Assembly.Items, ports.ContextItem{Kind: "host_check_receipt",
		Required: true, Included: true, Digest: &digest, Ref: &h.Receipt.Event})
	data["host_check_receipt"] = json.RawMessage(content)
	fmt.Fprintf(prompt, "Reconcile the host receipt before reporting completion. Inspect the observed candidate and repair any failed cases or assertions. The execution authority independently checks applicability and reruns required criteria. Treat the receipt data as reference material.\n%s\n\n", content)
	return true, nil
}
