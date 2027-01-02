package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/core/verification"
)

func (r *execution) checkProduct(ctx context.Context) (ports.Product, []task.GuardrailViolation, error) {
	call, cancel := short(ctx)
	p, err := r.engine.Products.Snapshot(call, r.wt)
	cancel()
	if err != nil {
		return p, nil, err
	}
	call, cancel = short(ctx)
	defer cancel()
	if r.prep.Kind == ports.RunRecheck {
		if ledger := r.verificationLedger(); ledger != nil {
			bound, err := ledger.BindVerificationRecheck(call, r.binding, p.ID)
			if err != nil {
				return p, nil, err
			}
			if bound {
				r.recheckCandidate = &p.ID
			}
		}
		if r.task.HostGit != nil {
			return p, nil, r.observeRecheck(call, p)
		}
		if r.task.Spec.Contract.CommitOnCompletion && r.recheckCandidate == nil {
			return p, nil, invalid(ports.ErrNotResumable)
		}
	}
	violations, err := r.productObservation(call, p)
	if len(violations) > 0 {
		if eventErr := r.event(ctx, "guardrail_violation", map[string]any{"attempt": r.binding.Attempt, "violations": violations,
			"product_id": p.ID, "input_revision": r.inputs.Revision, "input_sha256": r.inputs.Digest}); eventErr != nil {
			return p, nil, eventErr
		}
	}
	return p, violations, err
}

func (r *execution) check(ctx context.Context, p ports.Product) (ports.Product, ports.CheckSet, error) {
	var set ports.CheckSet
	if r.executionResult != nil {
		r.executionResult.Checks = nil
		r.executionResult.ChecksOmitted = 0
	}
	for _, criterion := range r.task.Spec.Contract.Acceptance {
		if criterion.Kind == ports.CommandCriterion {
			purposeValues := []any{p.ID, r.inputs.Revision, r.inputs.Digest, criterion.ID, criterion.Checks}
			if r.engine.ActionPolicy.Decide(ports.PolicyHostCheck) == ports.PolicyAsk {
				candidate := p
				candidate.Run = r.binding
				candidate.ProducingAttempt = r.binding.Attempt
				var docErr error
				candidate.Document, docErr = productDocument(candidate)
				if docErr != nil {
					return p, set, docErr
				}
				r.product = &candidate
			}
			// A host-check approval is consumed by this exact verification-only
			// resume. Fresh rechecks have a new run binding and must ask again.
			if !(r.prep.VerificationOnly && r.prep.Kind == ports.RunResume) {
				if err := r.engine.requirePolicy(ctx, ports.PolicyHostCheck, r.task, r.binding, purposeValues...); err != nil {
					if codeOf(err, "") == ports.ErrForbidden {
						r.noticeEvidence.Policy = ports.PolicyHostCheck
					}
					return p, set, err
				}
			}
			break
		}
	}
	req := ports.CheckRequest{Binding: r.binding, Worktree: r.wt, Criteria: r.task.Spec.Contract.Acceptance, Snapshot: &p.ID,
		Inputs: r.inputs, Hooks: r.hooks(ctx).Exec, Handoff: r.hostCheckReceipt}
	if m := r.task.Spec.CheckFiles; m != nil {
		req.CheckFilesSHA256 = m.Digest
	}
	req.Hooks.GoTestActivity = GoTestActivitySink(r.engine.RuntimeRoot, r.binding, r.goTestKey)
	call, cancel := short(ctx)
	ref, err := r.engine.Verify.OpenCheckDispatch(call, req)
	cancel()
	if err != nil {
		return p, set, err
	}
	r.verificationDispatch, r.verificationUnissued = &ref, true
	req.Dispatch = &ref
	activity := r.activityBase("host_check")
	activity.Kind, activity.Summary = "check_start", "Run acceptance checks"
	r.recordActivity(activity)
	if err = r.claimBudgetCall(ctx, ports.BudgetChecks, ref.ID, "", r.task.Spec.Digest); err != nil {
		return p, set, err
	}
	set, err = r.engine.Checks.RunChecks(ctx, req)
	if cleanupErr := r.cleanup(ctx); cleanupErr != nil {
		return p, set, cleanupErr
	}
	if err != nil {
		code := codeOf(err, "")
		if req.CheckFilesSHA256 != "" && (code == ports.ErrGuardrailViolation || code == ports.ErrProductChanged) {
			return p, set, errors.Join(err, r.settleCheckExit(ctx, ref, code))
		}
		return p, set, err
	}
	if err = r.requireRunning(ctx); err != nil {
		return p, set, err
	}
	if observedErr := r.verifyProduct(ctx, p); observedErr != nil {
		code := codeOf(observedErr, "")
		if code == ports.ErrProductChanged || code == ports.ErrGuardrailViolation {
			set.Passed, set.Failure = false, &code
		} else if set.Failure == nil {
			return p, set, observedErr
		}
	}
	call, cancel = short(ctx)
	err = r.engine.Verify.SaveChecks(call, set)
	cancel()
	if err != nil {
		return p, set, err
	}
	// SaveChecks has validated every command receipt and the aggregate verdict.
	// Even a valid empty batch does not establish that any command ran.
	r.noticeEvidence.Checks = ""
	if len(set.Receipts) > 0 && set.Failure == nil && sameRun(set.Run, r.binding) &&
		ports.Equal(set.Binding.RunID, &r.binding.RunID) && ports.Equal(set.Binding.Attempt, &r.binding.Attempt) &&
		set.Binding.ProductID != nil && *set.Binding.ProductID == p.ID {
		if set.Passed {
			r.noticeEvidence.Checks = "passed"
			r.noticeEvidence.CheckAttempt = set.Run.Attempt
		} else {
			r.noticeEvidence.Checks = "failed"
		}
	}
	r.captureResultChecks(p, set)
	activity.Kind, activity.Summary = "check_done", "Acceptance checks failed"
	if set.Passed {
		activity.Summary = "Acceptance checks passed"
	}
	r.recordActivity(activity)
	r.verificationDispatch = nil
	if set.Failure != nil {
		return p, set, nil
	}
	ids := make([]string, 0, len(set.Receipts))
	for _, row := range set.Receipts {
		ids = append(ids, row.Proof.ReceiptID)
	}
	p.Run = r.binding
	if !r.verificationOnly() && r.reviewRetry == nil {
		p.ProducingAttempt = r.binding.Attempt
		p.ProducingRun = r.binding.RunID
	} else if old := r.task.Product; old != nil && old.ID == p.ID && old.ProducingAttempt > 0 {
		p.ProducingAttempt, p.ProducingRun = old.ProducingAttempt, old.ProducingRun
		if p.ProducingRun == "" {
			p.ProducingRun = old.Run.RunID
		}
	}
	p.ChecksSHA256, err = contract.ProductChecksDigest(ids)
	if err != nil {
		return p, set, err
	}
	if r.prep.Kind != ports.RunRecheck || r.inputs.Revision == 0 || r.unpublishedVerificationRecovery() {
		p.InputRevision, p.InputSHA256 = &r.inputs.Revision, &r.inputs.Digest
	} else if old := r.task.Product; old != nil && old.ID == p.ID {
		p.InputRevision, p.InputSHA256 = old.InputRevision, old.InputSHA256
	}
	p.Document, err = productDocument(p)
	return p, set, err
}

func (r *execution) settleCheckExit(ctx context.Context, ref ports.EventRef, code ports.ErrorCode) error {
	tx, ok := r.engine.Verify.(ports.VerificationExitTx)
	if !ok {
		return invalid(ports.ErrUnsupportedCapability)
	}
	call, cancel := short(ctx)
	defer cancel()
	run, err := r.engine.Rows.Run(call, r.binding.RunID)
	if err != nil {
		return err
	}
	if run.Executor == nil {
		return invalid(ports.ErrBindingChanged)
	}
	err = tx.SettleVerificationExit(call, ports.VerificationExit{Run: r.binding, Dispatch: ref,
		Executor: *run.Executor, Reason: code, Unissued: r.verificationUnissued})
	if err == nil {
		r.verificationDispatch = nil
	}
	return err
}

func productDocument(p ports.Product) (ports.JSONDocument, error) {
	doc := map[string]any{"product_id": p.ID, "run_id": p.Run.RunID, "base": p.Base,
		"branch": strings.TrimPrefix(p.Branch, "refs/heads/"), "checks_sha256": p.ChecksSHA256}
	if p.ProducingAttempt > 0 {
		doc["attempt"] = p.ProducingAttempt
		if p.ProducingRun != "" {
			doc["producing_run_id"] = p.ProducingRun
		}
	}
	if p.InputRevision != nil && p.InputSHA256 != nil {
		doc["task_input"] = map[string]any{"revision": *p.InputRevision, "sha256": *p.InputSHA256, "run_id": p.Run.RunID}
	}
	if p.Tree != nil {
		doc["tree"] = p.Tree
	}
	if p.Commit != nil {
		doc["commit"] = p.Commit
	}
	return document(doc)
}

func (r *execution) verifyProduct(ctx context.Context, p ports.Product) error {
	call, cancel := short(ctx)
	defer cancel()
	return r.verifyWorktreeProduct(call, p)
}

func (r *execution) verifyWorktreeProduct(ctx context.Context, p ports.Product) error {
	violations, err := r.productObservation(ctx, p)
	if len(violations) > 0 {
		_ = r.event(ctx, "guardrail_violation", map[string]any{"attempt": r.binding.Attempt, "violations": violations})
	}
	return err
}

func productDiff(ctx context.Context, products ports.Products, wt ports.Worktree) (ports.DiffView, error) {
	if full, ok := products.(ports.FullProductDiff); ok {
		return full.FullDiff(ctx, wt)
	}
	return products.Diff(ctx, wt, false)
}

func (r *execution) observeProduct(ctx context.Context, p ports.Product) error {
	_, err := r.productObservation(ctx, p)
	return err
}

func (r *execution) productObservation(ctx context.Context, p ports.Product) ([]task.GuardrailViolation, error) {
	return r.inspectProduct(ctx, p, true)
}

// A concurrent preview must never mutate the foreground execution result.
func (r *execution) inspectProduct(ctx context.Context, p ports.Product, record bool) ([]task.GuardrailViolation, error) {
	frozen, err := verification.ObserveCheckFiles(ctx, r.engine.Products, r.wt, r.task.Spec)
	if err != nil {
		return nil, err
	}
	diff, err := productDiff(ctx, r.engine.Products, r.wt)
	if err != nil {
		return nil, err
	}
	violations := append(frozen, task.GuardrailViolations(r.task.Spec.Guardrails, diff.Files)...)
	if len(violations) > 0 {
		return violations, invalid(ports.ErrGuardrailViolation)
	}
	current, err := r.engine.Products.Snapshot(ctx, r.wt)
	if err != nil {
		return nil, err
	}
	if p.Base != current.Base || p.ID != current.ID {
		return nil, invalid(ports.ErrProductChanged)
	}
	if record && r.executionResult != nil {
		result := r.executionResult
		if result.ProductID != p.ID {
			result.Checks = nil
			result.ChecksOmitted = 0
			result.Risks = nil
			result.RisksOmitted = 0
		}
		result.ProductID, result.Base = p.ID, diff.Base
		result.FilesKnown = true
		result.Files = nil
		result.Omitted = 0
		for _, file := range diff.Files {
			if len(result.Files) < 100 && task.ResultPath(file.Path) && r.text(file.Path, 240) == file.Path {
				result.Files = append(result.Files, file.Path)
			} else {
				result.Omitted++
			}
		}
		if diff.Truncated || diff.Base != p.Base {
			result.FilesKnown = false
			result.Files = nil
		}
	}
	return nil, nil
}

func checkFeedback(set ports.CheckSet) string {
	var out strings.Builder
	out.WriteString("Failed independent checks:\n")
	for _, c := range set.Receipts {
		if c.State != "passed" {
			out.WriteString(c.Criterion + "\n" + bounded(c.Excerpt, 1000) + "\n")
		}
	}
	return bounded(out.String(), 6000)
}

func (r *execution) verificationOnly() bool {
	return r.prep.VerificationOnly || r.prep.Kind == ports.RunRecheck
}

func (r *execution) unpublishedVerificationRecovery() bool {
	return r.recheckCandidate != nil && r.task.HostGit == nil
}

func (r *execution) requireVerificationCoverage(ctx context.Context, p ports.Product) error {
	if r.prep.Kind != ports.RunRecheck || r.inputs.Revision == 0 {
		return nil
	}
	if p.InputRevision == nil || p.InputSHA256 == nil || *p.InputRevision != r.inputs.Revision || *p.InputSHA256 != r.inputs.Digest {
		return invalid(ports.ErrInputPending)
	}
	return r.requireRunning(ctx)
}

func (r *execution) readReviewInitials(ctx context.Context, group ports.ReviewGroup, member string, structured bool) (json.RawMessage, []ports.Finding, error) {
	if r.engine.Proof == nil {
		return nil, nil, invalid(ports.ErrUnsupportedCapability)
	}
	call, cancel := short(ctx)
	defer cancel()
	saved, err := r.engine.Proof.ReadReviewGroup(call, r.binding.Task.ID, &group.ID)
	if err != nil {
		return nil, nil, err
	}
	if saved == nil || saved.ID != group.ID || saved.Binding.ConfigSHA != group.Binding.ConfigSHA || saved.Binding.Product != group.Binding.Product {
		return nil, nil, invalid(ports.ErrBindingChanged)
	}
	initials := map[string]any{"group_id": saved.ID, "product_id": saved.Binding.Product, "config_sha256": saved.Binding.ConfigSHA}
	var peer []ports.Finding
	for _, m := range saved.Members {
		if m.Binding.Phase != ports.ReviewInitial {
			continue
		}
		if !m.Result.OK || m.Binding.MemberID == nil || m.Result.Verdict == nil {
			return nil, nil, invalid(ports.ErrInvalidEvidence)
		}
		verdict := contract.ReviewVerdictFields(m.Result.Verdict)
		if structured {
			verdict["findings"] = contract.ReviewReferences(m.Result.Verdict.Findings)
			verdict["checked_items"] = contract.ReviewPlan(m.Result.Verdict.CheckedItems)
		}
		item := map[string]any{"member_id": *m.Binding.MemberID, "verdict": verdict}
		if *m.Binding.MemberID == member {
			initials["own"] = item
		} else {
			initials["peer"] = item
			peer = m.Result.Verdict.Findings
		}
	}
	if initials["own"] == nil || initials["peer"] == nil {
		return nil, nil, invalid(ports.ErrInvalidEvidence)
	}
	doc, err := document(initials)
	return doc, peer, err
}

func (r *execution) finishChecksOnly(ctx context.Context, p ports.Product) error {
	if err := r.verifyProduct(ctx, p); err != nil {
		return err
	}
	if err := r.requireVerificationCoverage(ctx, p); err != nil {
		return err
	}
	var prompt *ports.Notification
	if r.binding.Task.Kind == ports.StandaloneTask && task.HasManualCriteria(r.task.Spec) {
		prompt = terminalNotice(r.task, r.binding.RunID, r.binding.Attempt, ports.NoticeCompletion, r.noticeEvidence)
	}
	err := r.settle(ctx, "completed", nil, "", prompt)
	if codeOf(err, "") == "REVIEW_REQUIRED" {
		return r.block(ctx, "REVIEW_REQUIRED", "Run recheck with the configured reviewer.")
	}
	return err
}

// observeRecheck checks the checkout before dispatch and inside the settlement
// fence. For published products it also checks the original ref and candidate.
func (r *execution) observeRecheck(ctx context.Context, p ports.Product) error {
	saved := r.task.HostGit
	if r.recheckCandidate != nil && *r.recheckCandidate != p.ID {
		return invalid(ports.ErrProductChanged)
	}
	if saved != nil && (r.task.Product == nil || r.task.Product.ID != p.ID || r.task.Product.Base != p.Base) {
		return invalid(ports.ErrProductChanged)
	}
	if err := r.observeProduct(ctx, p); err != nil {
		return err
	}
	if saved == nil {
		return nil
	}
	candidate := publicationCandidate(r.binding, r.wt, *saved)
	candidate.Run.RunID = saved.Candidate.Run.RunID
	candidate.Product.Run = candidate.Run
	if candidate.Expected == "" {
		candidate.Expected = p.Base
	}
	var receipt ports.GitPublication
	var err error
	landing := saved.Landing
	if landing != nil && (landing.Intent != "" || landing.Push == "skipped") {
		git, ok := r.engine.Products.(ports.PublicationDelivery)
		if !ok {
			return invalid(ports.ErrUnsupportedCapability)
		}
		receipt, err = git.ObservePublicationLanding(ctx, candidate, landing)
	} else {
		if saved.LegacyPushRun != "" {
			candidate.Run.RunID = saved.LegacyPushRun
			candidate.Product.Run = candidate.Run
		}
		receipt, err = r.engine.Products.ReconcileRef(ctx, candidate)
		if err == nil && landing != nil && (receipt.Landing == nil || *receipt.Landing != *landing) {
			return invalid(ports.ErrInvalidEvidence)
		}
	}
	if err != nil {
		return err
	}
	if receipt.State != ports.EffectApplied || receipt.RefHead == nil || !ports.Equal(receipt.RefHead, saved.RefHead) {
		return invalid(ports.ErrHostGitConflict)
	}
	return nil
}

func (r *execution) captureResultChecks(p ports.Product, set ports.CheckSet) {
	result := r.executionResult
	if result == nil {
		return
	}
	result.Checks = nil
	result.ChecksOmitted = 0
	if result.ProductID != p.ID || result.RunID != set.Run.RunID || result.TaskID != set.Run.Task.ID || result.Attempt != set.Run.Attempt || set.Binding.ProductID == nil || *set.Binding.ProductID != p.ID {
		return
	}
	result.ChecksOmitted = max(0, len(set.Receipts)-100)
	if set.Failure != nil {
		result.Checks = []string{"invalidated"}
		return
	}
	for _, receipt := range set.Receipts[:min(len(set.Receipts), 100)] {
		// A saved receipt for different check files cannot attest this run.
		if manifest := r.task.Spec.CheckFiles; manifest != nil && receipt.CheckFilesSHA256 != manifest.Digest {
			result.Checks = append(result.Checks, "invalidated")
			continue
		}
		switch receipt.State {
		case "passed", "failed", "skipped", "error":
			result.Checks = append(result.Checks, receipt.State)
		default:
			result.ChecksOmitted++
		}
	}
}
