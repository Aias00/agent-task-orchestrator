package runtime

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
)

func (r *execution) check(ctx context.Context) (ports.Product, ports.CheckSet, error) {
	var set ports.CheckSet
	call, cancel := short(ctx)
	p, err := r.engine.Products.Snapshot(call, r.wt)
	cancel()
	if err != nil {
		return p, set, err
	}
	if err = r.verifyProduct(ctx, p); err != nil {
		return p, set, err
	}
	req := ports.CheckRequest{Binding: r.binding, Worktree: r.wt, Criteria: r.task.Spec.Contract.Acceptance, Snapshot: &p.ID,
		Inputs: r.inputs, Hooks: r.hooks(ctx).Exec}
	call, cancel = short(ctx)
	ref, err := r.engine.Verify.OpenCheckDispatch(call, req)
	cancel()
	if err != nil {
		return p, set, err
	}
	set, err = r.engine.Checks.RunChecks(ctx, req)
	if cleanupErr := r.cleanup(ctx); cleanupErr != nil {
		return p, set, cleanupErr
	}
	if err != nil {
		if codeOf(err, "") == ports.ErrProductChanged {
			// Each completed invocation was observed by the check runner,
			// but there is no common product for this batch.
			observedErr := r.verifyProduct(ctx, p)
			if codeOf(observedErr, "") == ports.ErrGuardrailViolation {
				err = observedErr
			}
			if closeErr := r.event(ctx, "verification_dispatch_resolved", map[string]any{"source": "checks",
				"dispatch_id": ref.ID, "attempt": r.binding.Attempt, "code": codeOf(err, ports.ErrProductChanged)}); closeErr != nil {
				return p, set, closeErr
			}
		}
		return p, set, err
	}
	if err = r.requireRunning(ctx); err != nil {
		return p, set, err
	}
	if err = validateChecks(req, set); err != nil {
		return p, set, err
	}
	set.Dispatch = &ref
	call, cancel = short(ctx)
	err = r.engine.Verify.SaveChecks(call, set)
	cancel()
	if err != nil {
		return p, set, err
	}
	if err = r.verifyProduct(ctx, p); err != nil {
		_ = r.event(ctx, "checks_snapshot_changed", map[string]any{"attempt": r.binding.Attempt, "product_id": p.ID, "code": codeOf(err, ports.ErrProductChanged)})
		return p, set, err
	}
	ids := make([]string, 0, len(set.Receipts))
	for _, row := range set.Receipts {
		ids = append(ids, row.Proof.ReceiptID)
	}
	p.Run = r.binding
	p.ChecksSHA256, err = contract.ProductChecksDigest(ids)
	if err != nil {
		return p, set, err
	}
	if r.prep.Kind != ports.RunRecheck || r.inputs.Revision == 0 {
		p.InputRevision, p.InputSHA256 = &r.inputs.Revision, &r.inputs.Digest
	} else if old := r.task.Product; old != nil && old.ID == p.ID {
		p.InputRevision, p.InputSHA256 = old.InputRevision, old.InputSHA256
	}
	p.Document, err = productDocument(p)
	return p, set, err
}

func validateChecks(req ports.CheckRequest, set ports.CheckSet) error {
	r := req.Binding
	b := set.Binding
	if b.TaskID != r.Task.ID || !equal(b.RunID, &r.RunID) || !equal(b.Attempt, &r.Attempt) || !equal(b.Base, &req.Worktree.Base) ||
		!equal(b.ProductID, req.Snapshot) || set.ExpectedInputs.Revision != req.Inputs.Revision || set.ExpectedInputs.Digest != req.Inputs.Digest {
		return invalid(ports.ErrBindingChanged)
	}
	expected := make([]ports.Criterion, 0)
	for _, c := range req.Criteria {
		if c.Kind == ports.CommandCriterion {
			expected = append(expected, c)
		}
	}
	if len(expected) != len(set.Receipts) {
		return invalid(ports.ErrInvalidEvidence)
	}
	passed := true
	for i, check := range set.Receipts {
		c := expected[i]
		if c.ID != check.Criterion || len(check.Invocations) == 0 || len(check.Invocations) > len(c.Checks) {
			return invalid(ports.ErrInvalidEvidence)
		}
		for j, call := range check.Invocations {
			if !slices.Equal(call.Argv, c.Checks[j]) || call.Passed != (call.ExitCode == 0) || !call.Passed && j != len(check.Invocations)-1 {
				return invalid(ports.ErrInvalidEvidence)
			}
		}
		last := check.Invocations[len(check.Invocations)-1]
		if last.Passed && (check.State != "passed" || len(check.Invocations) != len(c.Checks)) || !last.Passed && check.State != "failed" {
			return invalid(ports.ErrInvalidEvidence)
		}
		digest, err := contract.CheckReceiptDigest(r.Task.ID, c.ID, check.State, check.Invocations)
		if err != nil || string(digest) != check.Proof.ReceiptID {
			return invalid(ports.ErrInvalidEvidence)
		}
		passed = passed && last.Passed
	}
	if set.Passed != passed {
		return invalid(ports.ErrInvalidEvidence)
	}
	return nil
}

func productDocument(p ports.Product) (ports.JSONDocument, error) {
	doc := map[string]any{"product_id": p.ID, "run_id": p.Run.RunID, "base": p.Base,
		"branch": strings.TrimPrefix(p.Branch, "refs/heads/"), "checks_sha256": p.ChecksSHA256}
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
	diff, err := r.engine.Products.Diff(call, r.wt, false)
	if err != nil {
		return err
	}
	violations := task.GuardrailViolations(r.task.Spec.Guardrails, diff.Files)
	if len(violations) > 0 {
		_ = r.event(ctx, "guardrail_violation", map[string]any{"attempt": r.binding.Attempt, "violations": violations})
		return invalid(ports.ErrGuardrailViolation)
	}
	current, err := r.engine.Products.Snapshot(call, r.wt)
	if err != nil {
		return err
	}
	if p.Base != current.Base || p.ID != current.ID {
		return invalid(ports.ErrProductChanged)
	}
	return nil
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

func (r *execution) checkRecheckCoverage(ctx context.Context, p ports.Product) error {
	if r.prep.Kind != ports.RunRecheck || r.inputs.Revision == 0 {
		return nil
	}
	if r.inputs.Revision == 0 {
		return nil
	}
	if p.InputRevision == nil || p.InputSHA256 == nil || *p.InputRevision != r.inputs.Revision || *p.InputSHA256 != r.inputs.Digest {
		return invalid(ports.ErrInputPending)
	}
	return r.requireRunning(ctx)
}

func (r *execution) readReviewInitials(ctx context.Context, group ports.ReviewGroup, member string) (json.RawMessage, []ports.Finding, error) {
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
		item := map[string]any{"member_id": *m.Binding.MemberID, "verdict": wireVerdict(m.Result.Verdict)}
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

func wireVerdict(v *ports.ReviewVerdict) map[string]any {
	findings := make([]any, 0, len(v.Findings))
	for _, f := range v.Findings {
		if len(f.Document) > 0 {
			findings = append(findings, f.Document)
			continue
		}
		findings = append(findings, map[string]string{"id": f.ID, "severity": f.Severity, "category": f.Category, "file": f.File,
			"lines": f.Lines, "title": f.Title, "evidence": f.Evidence, "required_fix": f.RequiredFix})
	}
	verdict := map[string]any{"verdict": v.Verdict, "summary": v.Summary, "findings": findings,
		"checked_items": v.CheckedItems, "residual_risks": v.Risks}
	if v.Assessments != nil {
		a := v.Assessments
		verdict["assessments"] = map[string]any{"requirements": map[string]string{"conclusion": a.Requirements.Conclusion, "summary": a.Requirements.Summary},
			"code_quality": map[string]string{"conclusion": a.CodeQuality.Conclusion, "summary": a.CodeQuality.Summary}, "missing_evidence": a.MissingEvidence}
	}
	return verdict
}

func (r *execution) finishChecksOnly(ctx context.Context, p ports.Product) error {
	block := func() error { return r.block(ctx, "REVIEW_REQUIRED", "Run recheck with the configured reviewer.") }
	cfg := r.task.Reviewer
	if cfg == nil || len(cfg.Members) == 0 || r.engine.Proof == nil {
		return block()
	}
	call, cancel := short(ctx)
	group, err := r.engine.Proof.ReadReviewGroup(call, r.binding.Task.ID, nil)
	cancel()
	if err != nil {
		return err
	}
	if group == nil || group.State != "completed" || group.Binding.Product != p.ID ||
		group.Binding.ConfigSHA != cfg.Digest || group.Verdict == nil || group.Verdict.Verdict != "approve" {
		return block()
	}
	if err = r.verifyProduct(ctx, p); err != nil {
		return err
	}
	if err = r.checkRecheckCoverage(ctx, p); err != nil {
		return err
	}
	// The shared transaction revalidates the retained panel aggregate,
	// original successful run, current product and input on settlement.
	err = r.settle(ctx, "completed", nil, "", nil)
	if codeOf(err, "") == ports.ErrInvalidEvidence {
		return block()
	}
	return err
}
