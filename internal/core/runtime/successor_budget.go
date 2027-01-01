package runtime

import (
	"context"
	"reflect"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

// ExecutionBudget is restricted to one prepared run. The execution host owns
// the journal and the authority connection. Neither is sent to a provider.
type ExecutionBudget struct {
	Run     ports.BudgetRun
	Ledger  ports.BudgetAuthority
	Journal ports.BudgetExecutionJournal
}

// ConfirmPreparation runs while the executor is waiting on the launch pipe.
// Its identity is now durable. Replaying the original preparation across a
// lost acknowledgement is safe, but writing the launch payload is a one-shot
// effect and requires a fresh owner and STOP check.
func (l *Launcher) ConfirmPreparation(ctx context.Context, id ports.TaskID, run ports.RunID, identity ports.ProcessIdentity, admission *ports.BudgetAdmission) error {
	if admission == nil || l.Rows == nil {
		return invalid(ports.ErrBindingChanged)
	}
	// A stale launcher must not advance the authority on behalf of the
	// current owner. Match the full admission, not just the chain head.
	readLaunch := func() (ports.RunRecord, error) {
		r, err := l.Rows.Run(ctx, run)
		if err != nil {
			return r, err
		}
		if r.State != ports.RunRunning || r.Executor == nil || *r.Executor != identity ||
			r.Binding.Task.ID != id || r.Binding.RunID != run || r.Binding.Owner != ports.OwnerID(identity.Birth) ||
			r.Preparation == nil || !reflect.DeepEqual(r.Preparation.Admission, admission) ||
			r.Launch == nil || r.Launch.Claimed || r.Launch.Receipt.State != "" {
			return r, invalid(ports.ErrBusy)
		}
		return r, nil
	}
	r, err := readLaunch()
	if err != nil {
		return err
	}
	site := admission.Head.Location
	if site.Site.Authority != ports.LocalAuthority || site.Key.Parent != "" {
		host, ok := l.Runs.(interface {
			ports.BudgetExecutionJournal
			PreparedBudgetRun(context.Context, ports.TaskID, ports.RunID) (ports.BudgetRun, error)
		})
		if !ok || l.EffectAuthority == nil {
			return invalid(ports.ErrUnsupportedCapability)
		}
		b, err := host.PreparedBudgetRun(ctx, id, run)
		if err != nil {
			return err
		}
		if b.Owner != r.Binding.Owner || b.Head != admission.Head || b.Run != run ||
			r.Binding.OwnerEpoch != nil && b.OwnerEpoch != *r.Binding.OwnerEpoch {
			return invalid(ports.ErrBindingChanged)
		}
		_, err = (ExecutionBudget{Run: b, Ledger: l.EffectAuthority, Journal: host}).Reconcile(ctx)
		if err != nil {
			return err
		}
		// STOP does not erase a durable preparation. Reconcile that fact,
		// then recheck launch eligibility before releasing the executor.
		r, err = readLaunch()
		if err != nil {
			return err
		}
	}
	if r.Stop || r.Preparation.RetryPending || r.Preparation.RetryAuthority == nil ||
		r.Preparation.RetryAuthority.Run.Owner != r.Binding.Owner {
		return invalid(ports.ErrBusy)
	}
	return nil
}

// Reconcile forwards the host's durable outbox in source order. It never
// reserves a replacement for an uncertain effect. No DB locks span the two
// writes. A crash after either commit can repeat this operation safely.
func (b ExecutionBudget) Reconcile(ctx context.Context) ([]ports.BudgetDecision, error) {
	if b.Journal == nil || b.Ledger == nil || !task.BudgetRunValid(b.Run) {
		return nil, invalid(ports.ErrBindingChanged)
	}
	pending, err := b.Journal.PendingBudgetEvents(ctx, b.Run)
	if err != nil {
		return nil, err
	}
	var last ports.EventID
	var out []ports.BudgetDecision
	for _, msg := range pending {
		e := msg.Event
		if !contract.ValidSHA(msg.Key) || msg.Decision != nil || e.Run != b.Run || !task.BudgetEventValid(e) ||
			e.Step == ports.BudgetAdvance || e.Receipt <= last {
			return nil, invalid(ports.ErrBindingChanged)
		}
		last = e.Receipt
		d, err := b.Ledger.ApplyBudgetEvent(ctx, e)
		if err != nil {
			return nil, err
		}
		if d.Run != b.Run || d.Head != b.Run.Head || !contract.ValidSHA(d.Group) || !contract.ValidSHA(d.Cursor) {
			return nil, invalid(ports.ErrBindingChanged)
		}
		if err = b.Journal.ConfirmBudgetEvent(ctx, msg, d); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, nil
}

// Claim rechecks the admitted head and the execution-side owner immediately
// before the effect, under the caller's ordinary placement/STOP fence. A
// repeated authority receipt is a decision, not another external call.
func (b ExecutionBudget) Claim(ctx context.Context, owner ports.RunBinding, m ports.BudgetDelivery) (bool, error) {
	e := m.Event
	if b.Ledger == nil || b.Journal == nil || !task.BudgetRunValid(b.Run) || e.Run != b.Run || e.Step != ports.BudgetIssue ||
		owner.RunID != b.Run.Run || owner.Owner != b.Run.Owner || !contract.ValidSHA(e.Permit) || !task.BudgetEventValid(e) {
		return false, invalid(ports.ErrBindingChanged)
	}
	issued, err := b.Ledger.IssuedBudgetPermit(ctx, b.Run, e.Permit)
	if err != nil || !issued {
		return false, err
	}
	return b.Journal.ClaimBudgetEffect(ctx, owner, m)
}

// PrepareRetry installs the authority values as absolute limits. Replayed human
// increments never enter the legacy addition path. Legacy runs keep their
// native retry tracker until admission binds an execution to a ledger.
func (b ExecutionBudget) PrepareRetry(d ports.BudgetDecision, prep *ports.RunPreparationMode) (ports.RunPreparationMode, error) {
	var mode ports.RunPreparationMode
	if prep != nil {
		mode = *prep
	}
	if !task.BudgetRunValid(b.Run) || d.Head != b.Run.Head || d.Run != b.Run || !contract.ValidSHA(d.Cursor) || d.Open != 0 ||
		d.Phase != "prepared" || !contract.ValidSHA(d.Group) || d.Version < 1 || d.Execution.Reserved+d.Verification.Reserved+d.Review.Reserved != 0 {
		return mode, invalid(ports.ErrBindingChanged)
	}
	mode.RetryAuthority = &d
	mode.ReviewBudget = 0
	mode.ReviewContinuation = nil
	if d.Review.Used > 0 {
		mode.ReviewContinuation = &ports.ReviewContinuation{Used: d.Review.Used, GrantedLimit: d.Review.Limit}
	}
	return mode, nil
}

// Record the actual branch, including adapter failures which exit the worker
// stage before the status switch. Transport retries consume no execution unit.
func WorkerBudgetOutcome(status ports.WorkerStatus, reason ports.ErrorCode, effect ports.EffectState) ports.BudgetResult {
	out := ports.BudgetResult{Effect: effect}
	if effect == ports.EffectApplied {
		out.Worker, out.WorkerError = status, reason
	}
	return out
}

func VerificationBudgetOutcome(checks ports.CheckSet, issues []ports.VerificationIssue, eligible bool) ports.BudgetResult {
	r := ports.BudgetCheckResult{Passed: checks.Passed, Failure: checks.Failure}
	if !checks.Passed && checks.Failure == nil {
		r.Issues = slices.Clone(issues)
		r.RepairEligible = eligible
	}
	return ports.BudgetResult{Effect: ports.EffectApplied, Checks: &r}
}

// FinalReviewBudgetOutcome is called with the durable single or aggregate
// verdict. A per-member or response receipt settles only its call permit.
func FinalReviewBudgetOutcome(reviewID int64, verdict ports.ReviewVerdict) ports.BudgetResult {
	return ports.BudgetResult{Effect: ports.EffectApplied, ReviewID: reviewID, Verdict: verdict.Verdict}
}

// restoreLedgerRetry is reached after host-side preparation and claim. Never
// restore receipt round numbers, sessions, approval or product references.
func (r *execution) restoreLedgerRetry(d ports.BudgetDecision) error {
	b := d.Run
	loc := b.Head.Location
	if b.Run != r.binding.RunID || loc.Local != r.binding.Task.ID || b.Head.Contract != r.task.Spec.Digest ||
		r.binding.Task.Generation == nil && loc.Key.Parent != "" || r.binding.Task.Generation != nil && *r.binding.Task.Generation != loc.Key.Generation ||
		b.Kind != r.prep.Kind || r.binding.OwnerEpoch != nil && *r.binding.OwnerEpoch != b.OwnerEpoch ||
		b.VerificationOnly != r.verificationOnly() {
		return invalid(ports.ErrBindingChanged)
	}
	mode, err := (ExecutionBudget{Run: b}).PrepareRetry(d, nil)
	if err != nil {
		return err
	}
	policy, err := task.SuccessorBudgetPolicy(r.task.Spec, r.task.Reviewer)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(policy, d.Policy) || d.Execution.Limit != policy.MaxAttempts || d.Verification.Limit != policy.MaxAttempts ||
		d.Execution.Used < 0 || d.Verification.Used < 0 || d.Review.Used < 0 || d.Execution.Used > d.Execution.Limit ||
		d.Verification.Used > d.Verification.Limit || d.Review.Used > d.Review.Limit || d.Review.Limit < policy.ReviewLimit ||
		d.Review.Limit > policy.ReviewLimit+d.Approved {
		return invalid(ports.ErrInvalidEvidence)
	}
	r.retry.ExecutionFailures = d.Execution.Used
	r.retry.VerificationFailures = d.Verification.Used
	r.retry.ReviewReworks = d.Review.Used
	r.reviewBudget, r.reviewContinuation = mode.ReviewBudget, mode.ReviewContinuation
	if policy.Reviewer != "" {
		r.retry.MaxReviewRounds = d.Review.Limit
	}
	return nil
}

// flushEffects is a no-op for co-located journals. On a split placement,
// advance only after the authority has accepted the original terminal row.
func (r *execution) flushEffects(ctx context.Context) error {
	if r.preparedBudget == nil {
		return nil
	}
	b := r.preparedBudget.Run
	if b.Head.Location.Site.Authority == ports.LocalAuthority && b.Head.Location.Key.Parent == "" {
		return nil
	}
	host, ok := r.engine.Runs.(ports.BudgetEffectHost)
	if !ok {
		return invalid(ports.ErrUnsupportedCapability)
	}
	_, err := (ExecutionBudget{Run: b, Journal: host, Ledger: r.engine.ExecutionBudgetAuthority()}).Reconcile(ctx)
	return err
}

// grantDenied is raised only before the one-shot dispatch claim.
// An identical error code from storage can mean that the claim is uncertain.
type grantDenied struct{ error }

func (e grantDenied) Unwrap() error { return e.error }

// The same execution context fences worker, check and each real reviewer
// attempt. A stale decision or a lost effect claim never enters the adapter.
func (r *execution) claimBudgetCall(ctx context.Context, stage ports.BudgetStage, dispatch ports.EventID, member string, config ports.SHA256) error {
	if r.preparedBudget == nil {
		return nil
	}
	host, ok := r.engine.Runs.(ports.BudgetEffectHost)
	if !ok {
		return invalid(ports.ErrUnsupportedCapability)
	}
	run := r.preparedBudget.Run
	authority := r.engine.ExecutionBudgetAuthority()
	if run.Head.Location.Site.Authority == ports.LocalAuthority && run.Head.Location.Key.Parent == "" {
		authority = host.SuccessorBudgets()
	}
	session := ExecutionBudget{Run: run, Ledger: authority, Journal: host}
	if _, err := session.Reconcile(ctx); err != nil {
		return err
	}
	witness, err := host.IssueBudgetEffect(ctx, r.binding, run, stage, dispatch)
	if err != nil {
		return err
	}
	if _, err = session.Reconcile(ctx); err != nil {
		return err
	}
	if err = r.requireRunning(ctx); err != nil {
		return err
	}
	if stage == ports.BudgetWorker || stage == ports.BudgetReviewCall {
		if r.engine.RecheckExecutionGrant == nil {
			return grantDenied{invalid(ports.ErrForbidden)}
		}
		if err = r.engine.RecheckExecutionGrant(ctx, run, stage, member, config); err != nil {
			return grantDenied{err}
		}
	}
	claimed, err := session.Claim(ctx, r.binding, witness)
	if err != nil {
		return err
	}
	if !claimed {
		return invalid(ports.ErrExecutionUnknown)
	}
	return nil
}

// ExecutionBudgetAuthority prefers the private run's authenticated channel.
// In-process executors resolve the host ledger after parent or node binding.
func (e *Executor) ExecutionBudgetAuthority() ports.BudgetAuthority {
	if e.EffectAuthority != nil || e.HostBudget == nil {
		return e.EffectAuthority
	}
	return e.HostBudget()
}

// ExecutionBudgetAuthority supplies a launcher-scoped authority. No connection
// settings or controller credentials are part of a launch payload.
func (l *Launcher) ExecutionBudgetAuthority() ports.BudgetAuthority { return l.EffectAuthority }
