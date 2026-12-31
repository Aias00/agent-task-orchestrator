package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func reviewFeedback(findings []ports.Finding) (string, error) {
	blocking, advisory := contract.PartitionFindings(findings)
	if len(blocking) == 0 || len(advisory) == 0 {
		raw, err := document(contract.ReviewFindingsFields(findings))
		if err != nil {
			return "", err
		}
		if len(raw) > 24*1024 {
			return "", invalid("REVIEW_FEEDBACK_TOO_LARGE")
		}
		return "Reviewer requested changes:\n" + string(raw), nil
	}
	blockRaw, err := document(contract.ReviewFindingsFields(blocking))
	if err != nil {
		return "", err
	}
	advRaw, err := document(contract.ReviewFindingsFields(advisory))
	if err != nil {
		return "", err
	}
	text := "Reviewer requested changes (blocking findings — must resolve):\n" + string(blockRaw) +
		"\nNon-blocking advisory findings (recorded as risks; optional):\n" + string(advRaw)
	if len(text) > 24*1024 {
		if len(blockRaw) > 24*1024 {
			return "", invalid("REVIEW_FEEDBACK_TOO_LARGE")
		}
		return "Reviewer requested changes (blocking findings — must resolve):\n" + string(blockRaw), nil
	}
	return text, nil
}

func (r *execution) review(ctx context.Context, p ports.Product, checks ports.CheckSet, round int, previous []ports.Finding, sessions map[string]string) (verdict *ports.ReviewVerdict, updated map[string]string, failure error) {
	cfg := r.task.Reviewer
	if r.engine.Packages == nil || r.engine.Verify == nil {
		return nil, nil, invalid(ports.ErrUnsupportedCapability)
	}
	if r.preparedBudget != nil {
		if err := r.event(ctx, "review_round", map[string]any{"attempt": r.binding.Attempt, "round": round, "product_id": p.ID,
			"config_sha256": cfg.Digest, "input_sha256": r.inputs.Digest}); err != nil {
			return nil, nil, err
		}
		if err := r.flushEffects(ctx); err != nil {
			return nil, nil, err
		}
		defer func() {
			if failure != nil && r.verificationDispatch == nil {
				failure = errors.Join(failure, r.event(ctx, "review_round_aborted", map[string]any{"attempt": r.binding.Attempt, "round": round,
					"product_id": p.ID, "config_sha256": cfg.Digest, "state": ports.EffectRejected}))
			}
		}()
	}
	sessions = maps.Clone(sessions)
	if sessions == nil {
		sessions = make(map[string]string)
	}
	binding := ports.ReviewerRequestBinding{Run: r.binding, Product: p.ID, ConfigSHA: cfg.Digest, Round: round,
		Phase: ports.ReviewInitial, InputSHA: r.inputs.Digest}
	if len(cfg.Members) == 0 {
		receipt, err := r.reviewTurn(ctx, p, checks, binding, cfg.Agent, cfg.SessionMode, true, previous, sessions[""], nil, nil, nil)
		if err != nil {
			return nil, nil, err
		}
		call, cancel := short(ctx)
		_, err = r.engine.Verify.SaveReview(call, receipt)
		cancel()
		if err != nil {
			return nil, nil, err
		}
		if receipt.Result.SessionID != nil {
			sessions[""] = *receipt.Result.SessionID
		}
		r.reviewActivity(round, receipt.Result.Verdict)
		return receipt.Result.Verdict, sessions, nil
	}
	call, cancel := short(ctx)
	group, err := r.engine.Verify.BeginReviewGroup(call, ports.ReviewGroup{Binding: binding, Config: *cfg})
	cancel()
	if err != nil {
		return nil, nil, err
	}
	group.Binding = binding
	group.Binding.GroupID = &group.ID
	abort := func(err error, member *string, receipt *ports.ReviewReceipt) (*ports.ReviewVerdict, map[string]string, error) {
		code := codeOf(err, "REVIEW_EXECUTION_ERROR")
		finish := ports.GroupFinish{Group: group, AbortCode: &code, MemberID: member}
		if receipt != nil {
			finish.Result = &receipt.Result
		}
		call, cancel := short(ctx)
		defer cancel()
		saved, saveErr := r.engine.Verify.FinishReviewGroup(call, finish)
		// A failed panel member has a durable abort record. Close its returned
		// dispatch only after both that record and the changed tree were witnessed.
		if saveErr == nil && saved.State == "incomplete" && code == "MUTATION_VIOLATION" &&
			receipt != nil && receipt.Tripwire != nil && r.verificationDispatch != nil {
			saveErr = r.resolveReviewDispatch(ctx, receipt.Binding, *r.verificationDispatch)
		}
		return nil, nil, errors.Join(err, saveErr)
	}
	// Reuse the stored effective member digest, which includes the panel's
	// checklist, design docs and round limit.
	memberHashes := make(map[string]ports.SHA256)
	for _, m := range group.Members {
		if m.Binding.MemberID != nil && m.Binding.Phase == ports.ReviewInitial {
			memberHashes[*m.Binding.MemberID] = m.Binding.ConfigSHA
		}
	}
	phases := []ports.ReviewPhase{ports.ReviewInitial}
	if cfg.CrossReview {
		phases = append(phases, ports.ReviewResponse)
	}
	var baseline *ports.MutationWitness
	for _, phase := range phases {
		for _, m := range cfg.Members {
			b := group.Binding
			b.MemberID, b.Phase, b.ConfigSHA = &m.ID, phase, memberHashes[m.ID]
			if b.ConfigSHA == "" {
				return abort(invalid(ports.ErrInvalidEvidence), &m.ID, nil)
			}
			var initials json.RawMessage
			var peerIDs []string
			if phase == ports.ReviewResponse {
				var peer []ports.Finding
				initials, peer, err = r.readReviewInitials(ctx, group, m.ID)
				if err != nil {
					return abort(err, &m.ID, nil)
				}
				peerIDs = make([]string, 0, len(peer))
				for _, finding := range peer {
					peerIDs = append(peerIDs, finding.ID)
				}
			}
			call, cancel = short(ctx)
			err = r.engine.Verify.StartReviewMember(call, b)
			cancel()
			if err != nil {
				return abort(err, &m.ID, nil)
			}
			receipt, turnErr := r.reviewTurn(ctx, p, checks, b, m.Agent, m.SessionMode, true, previous, sessions[m.ID], initials, peerIDs, baseline)
			if turnErr != nil {
				return abort(turnErr, &m.ID, &receipt)
			}
			if baseline == nil {
				baseline = receipt.Tripwire
			}
			if receipt.Result.SessionID != nil {
				for _, other := range cfg.Members {
					if other.ID != m.ID && other.Agent.Kind == m.Agent.Kind && sessions[other.ID] == *receipt.Result.SessionID {
						return abort(invalid("SESSION_MISMATCH"), &m.ID, &receipt)
					}
				}
				sessions[m.ID] = *receipt.Result.SessionID
			} else {
				delete(sessions, m.ID)
			}
			call, cancel = short(ctx)
			err = r.engine.Verify.SaveReviewMember(call, receipt)
			cancel()
			if err != nil {
				return abort(err, &m.ID, &receipt)
			}
		}
	}
	if baseline == nil {
		return abort(invalid(ports.ErrInvalidEvidence), nil, nil)
	}
	call, cancel = short(ctx)
	overall, err := r.engine.Packages.VerifyReadOnly(call, r.wt, *baseline)
	cancel()
	if err != nil || overall.State != ports.ObservationWitnessed || overall.After == nil || *overall.After != baseline.Before {
		return abort(invalid("MUTATION_VIOLATION"), nil, nil)
	}
	call, cancel = short(ctx)
	t, err := r.engine.Rows.Task(call, r.binding.Task.ID)
	if err != nil {
		cancel()
		return abort(err, nil, nil)
	}
	witness, err := r.engine.Products.Snapshot(call, r.wt)
	cancel()
	if err != nil {
		return abort(err, nil, nil)
	}
	if witness.ID != p.ID || witness.Base != p.Base {
		return abort(invalid(ports.ErrProductChanged), nil, nil)
	}
	call, cancel = short(ctx)
	finished, err := r.engine.Verify.FinishReviewGroup(call, ports.GroupFinish{Group: group,
		Witness: &ports.ReviewSettlementWitness{Product: witness, ExpectedTaskRevision: t.Revision}})
	cancel()
	if err != nil {
		return abort(err, nil, nil)
	}
	if finished.Verdict == nil {
		return nil, nil, invalid(ports.ErrInvalidEvidence)
	}
	r.reviewActivity(round, finished.Verdict)
	return finished.Verdict, sessions, nil
}

func (r *execution) reviewTurn(ctx context.Context, p ports.Product, checks ports.CheckSet, b ports.ReviewerRequestBinding, agent ports.AgentSelection,
	mode string, assessments bool, previous []ports.Finding, session string, initials json.RawMessage, peerIDs []string, baseline *ports.MutationWitness) (ports.ReviewReceipt, error) {
	receipt := ports.ReviewReceipt{Binding: b, Adapter: agent.Kind}
	adapter := r.engine.Reviewers[agent.Kind]
	if adapter == nil || agent.Kind == ports.ProviderACPX && r.engine.ACP == nil {
		return receipt, invalid(ports.ErrUnsupportedCapability)
	}
	if err := r.requireRunning(ctx); err != nil {
		return receipt, err
	}
	if b.Phase == ports.ReviewResponse && mode == "require_resume" && session == "" {
		return receipt, invalid("SESSION_MISMATCH")
	}
	if err := r.verifyProduct(ctx, p); err != nil {
		return receipt, err
	}
	call, cancel := short(ctx)
	diff, err := r.engine.Products.Diff(call, r.wt, false)
	if err != nil {
		cancel()
		return receipt, err
	}
	if d := r.repairDiff; d != nil && d.After.Product == p.ID && d.Attempt == r.binding.Attempt {
		diff.Attempt = d
	}
	spec := r.task.Spec
	spec.Reviewer = r.task.Reviewer
	req, before, err := r.engine.Packages.PrepareReview(call, ports.ReviewPackage{Binding: b, Worktree: r.wt, Diff: diff, Contract: spec,
		Inputs: r.inputs, Checks: checks.Receipts, Previous: previous})
	cancel()
	if err != nil {
		return receipt, err
	}
	if baseline != nil && before.Before != baseline.Before {
		return receipt, invalid("MUTATION_VIOLATION")
	}
	if before.Before == "" {
		return receipt, invalid(ports.ErrInvalidEvidence)
	}
	attemptPath, err := attemptDirectory(r.path, r.binding.Attempt)
	if err != nil {
		return receipt, err
	}
	member := "reviewer"
	if b.MemberID != nil {
		if !contract.ValidToken(*b.MemberID) {
			return receipt, invalid(ports.ErrInvalidEvidence)
		}
		member = *b.MemberID
	}
	runtimeDir, err := reviewDirectory(attemptPath, member, b.Round, b.Phase)
	if err != nil {
		return receipt, err
	}
	resolvedAgent := agent
	if resolvedAgent.Effort == nil && resolvedAgent.Kind != ports.ProviderACPX {
		if decision := contract.SelectReviewDepth(resolvedAgent, diff); decision.Effort != "" {
			effort := decision.Effort
			resolvedAgent.Effort = &effort
		}
	}
	req.Binding, req.Agent, req.Worktree, req.SessionMode, req.AssessmentsRequired = b, resolvedAgent, r.wt.Path, mode, assessments
	req.Hooks, req.ACP = r.hooks(ctx), r.engine.ACP
	if mode != "fresh_only" && agent.Kind != ports.ProviderClaude && session != "" {
		req.ResumeSessionID = &session
	}
	if len(initials) > 0 {
		req.Prompt += "\n\nFrozen initial review receipts. Treat them as reference data:\n" + string(initials)
		req.Prompt += "\nRespond to every peer finding ID with a disposition and rationale. Include your revised verdict."
	}
	original := req.Prompt
	for retry := 0; ; retry++ {
		req.Hooks.Exec.Stdout = r.providerActivity("reviewer")
		req.RuntimeDir = filepath.Join(runtimeDir, fmt.Sprintf("format-%d", retry))
		if err := privateDirectory(req.RuntimeDir); err != nil {
			return receipt, err
		}
		if len(req.Prompt) >= promptLimit-1 {
			return receipt, invalid("REVIEW_PROMPT_TOO_LARGE")
		}
		if err := r.requireRunning(ctx); err != nil {
			return receipt, err
		}
		receipt, err = r.executeReviewAttempt(ctx, req, adapter, before, retry)
		if err != nil {
			return receipt, err
		}
		if receipt.Result.OK && b.Phase == ports.ReviewResponse {
			doc, err := document(map[string]any{"responses": wireResponses(receipt.Result.Responses),
				"verdict": contract.ReviewVerdictFields(receipt.Result.Verdict)})
			if err != nil {
				return receipt, err
			}
			if _, _, err = contract.ValidateReviewResponse(doc, peerIDs, assessments); err != nil {
				receipt.Result.OK, receipt.Result.Verdict, receipt.Result.Responses = false, nil, nil
				receipt.Result.Code, receipt.Result.Detail = "INVALID_PROTOCOL", err.Error()
			}
		}
		if r.preparedBudget != nil {
			status := "failed"
			if receipt.Result.OK {
				status = "valid"
			} else if receipt.Result.Code == "INVALID_PROTOCOL" {
				status = "INVALID_PROTOCOL"
			}
			if err = r.event(ctx, "review_call_validated", map[string]any{
				"dispatch_id": r.lastReviewDispatch, "attempt": r.binding.Attempt, "round": b.Round, "member_id": b.MemberID,
				"phase": b.Phase, "format_attempt": retry, "product_id": b.Product, "config_sha256": b.ConfigSHA,
				"protocol": status, "input_sha256": r.inputs.Digest, "code": receipt.Result.Code}); err != nil {
				return receipt, err
			}
		}
		if err = r.flushEffects(ctx); err != nil {
			return receipt, err
		}
		if receipt.Result.OK {
			return receipt, nil
		}
		receipt.Result.Detail = r.text(receipt.Result.Detail, 2000)
		if receipt.Result.Code != "INVALID_PROTOCOL" || agent.Kind == ports.ProviderACPX {
			return receipt, invalid(reviewFailureCode(receipt.Result.Code))
		}
		if retry == 2 {
			if err := r.event(ctx, "review_failed", map[string]any{"round": b.Round, "member_id": b.MemberID,
				"code": receipt.Result.Code, "detail": receipt.Result.Detail, "format_attempts": retry + 1}); err != nil {
				return receipt, err
			}
			return receipt, &reviewFormatError{detail: receipt.Result.Detail}
		}
		req.Prompt = original + "\nThe previous receipt failed schema validation. Correct the JSON while preserving substantive findings.\n" +
			receipt.Result.Detail
		if mode != "fresh_only" && agent.Kind != ports.ProviderClaude && receipt.Result.SessionID != nil {
			req.ResumeSessionID = receipt.Result.SessionID
		}
	}
}

type reviewFormatError struct{ detail string }

func (e *reviewFormatError) Error() string { return "INVALID_PROTOCOL" }

func (e *reviewFormatError) Unwrap() error { return invalid("INVALID_PROTOCOL") }

func wireResponses(responses []ports.FindingResponse) []map[string]string {
	out := make([]map[string]string, 0, len(responses))
	for _, reply := range responses {
		out = append(out, map[string]string{"finding_id": reply.FindingID, "disposition": reply.Disposition, "rationale": reply.Rationale})
	}
	return out
}

func (r *execution) executeReviewAttempt(ctx context.Context, req ports.ReviewRequest, adapter ports.ReviewAdapter, before ports.MutationWitness, format int) (ports.ReviewReceipt, error) {
	b := req.Binding
	receipt := ports.ReviewReceipt{Binding: b, Adapter: req.Agent.Kind}
	dispatch := map[string]any{"source": "reviewer", "attempt": r.binding.Attempt, "round": b.Round, "member_id": b.MemberID, "phase": b.Phase, "format_attempt": format,
		"product_id": b.Product, "config_sha256": b.ConfigSHA, "input_sha256": r.inputs.Digest,
		"owner": r.binding.Owner, "owner_epoch": r.binding.OwnerEpoch,
		"prompt_sha256": contract.SHA256([]byte(req.Prompt)), "execution": "unknown", "side_effects": "unknown"}
	call, cancel := short(ctx)
	_, err := r.engine.Material.OfferInputs(call, r.binding, r.inputs, ports.ProcessReviewer, b.MemberID, contract.SHA256([]byte(req.Prompt)))
	cancel()
	if err != nil {
		return receipt, err
	}
	if err = r.event(ctx, "verification_dispatch_open", dispatch); err != nil {
		return receipt, err
	}
	ref, err := r.reviewDispatchRef(ctx, dispatch)
	if err != nil {
		return receipt, err
	}
	r.lastReviewDispatch = ref.ID
	r.verificationDispatch, r.verificationUnissued = &ref, true
	if err = r.requireRunning(ctx); err != nil {
		return receipt, err
	}
	if err = r.claimBudgetCall(ctx, ports.BudgetReviewCall, ref.ID, memberID(b.MemberID), b.ConfigSHA); err != nil {
		// Only a witnessed pre-call denial can release this child. An
		// interrupted claim still has to be reconciled with the host.
		if codeOf(err, "") == ports.ErrForbidden || codeOf(err, "") == ports.ErrBindingChanged {
			err = errors.Join(err, r.settleCheckExit(ctx, ref, "REVIEW_EXECUTION_ERROR"))
		}
		return receipt, err
	}
	started := time.Now()
	r.verificationUnissued = false
	receipt.Result, err = adapter.RunReview(ctx, req)
	finished := time.Now()
	receipt.StartedAt, receipt.FinishedAt = &started, &finished
	if cleanupErr := r.cleanup(ctx); cleanupErr != nil {
		return receipt, cleanupErr
	}
	if req.Agent.Kind == ports.ProviderACPX {
		call, cancel = short(ctx)
		pending, pendingErr := r.engine.ACP.UnsettledACP(call, r.binding.Task.ID)
		cancel()
		if pendingErr != nil {
			return receipt, pendingErr
		}
		if pending != nil {
			return receipt, invalid(ports.ErrACPXDeliveryUnknown)
		}
	}
	call, cancel = short(ctx)
	witness, witnessErr := r.engine.Packages.VerifyReadOnly(call, r.wt, before)
	cancel()
	observed := witness.State == ports.ObservationWitnessed && witness.After != nil && witness.Before == before.Before
	if !observed || witnessErr != nil || *witness.After != before.Before {
		receipt.Result.OK, receipt.Result.Verdict, receipt.Result.Responses = false, nil, nil
		receipt.Result.Code = "MUTATION_VIOLATION"
		if observed && *witness.After != before.Before && err == nil &&
			(witnessErr == nil || codeOf(witnessErr, "") == ports.ErrProductChanged) {
			receipt.Tripwire = &witness
		}
		_ = r.event(ctx, "reviewer_mutation", map[string]any{"attempt": r.binding.Attempt, "round": b.Round, "member_id": b.MemberID})
		return receipt, invalid("MUTATION_VIOLATION")
	}
	receipt.Tripwire = &witness
	if err != nil {
		return receipt, err
	}
	if err := r.resolveReviewDispatch(ctx, b, ref); err != nil {
		return receipt, err
	}
	if err := r.requireRunning(ctx); err != nil {
		return receipt, err
	}
	if receipt.Result.OK {
		if receipt.Result.Verdict == nil || req.AssessmentsRequired && receipt.Result.Verdict.Assessments == nil {
			return receipt, invalid(ports.ErrInvalidEvidence)
		}
	}
	if receipt.Result.OK || receipt.Result.Code == "INVALID_PROTOCOL" {
		sid := receipt.Result.SessionID
		if sid != nil && strings.TrimSpace(*sid) == "" ||
			req.ResumeSessionID != nil && (sid == nil || *sid != *req.ResumeSessionID) {
			return receipt, invalid("SESSION_MISMATCH")
		}
	}
	return receipt, nil
}

func (r *execution) resolveReviewDispatch(ctx context.Context, b ports.ReviewerRequestBinding, ref ports.EventRef) error {
	err := r.event(ctx, "verification_dispatch_resolved", map[string]any{"source": "reviewer",
		"dispatch_id": ref.ID, "attempt": r.binding.Attempt, "round": b.Round, "member_id": b.MemberID, "phase": b.Phase})
	if err == nil {
		r.verificationDispatch = nil
	}
	return err
}

func reviewFailureCode(code ports.ErrorCode) ports.ErrorCode {
	if code == "" {
		return "REVIEW_EXECUTION_ERROR"
	}
	return code
}

func reviewDirectory(parent, member string, round int, phase ports.ReviewPhase) (string, error) {
	dir := filepath.Join(parent, fmt.Sprintf("review-%d-%s-%s", round, member, phase))
	return dir, privateDirectory(dir)
}

func (r *execution) reviewDispatchRef(ctx context.Context, detail map[string]any) (ports.EventRef, error) {
	var ref ports.EventRef
	expected, err := document(detail)
	if err != nil {
		return ref, err
	}
	call, cancel := short(ctx)
	defer cancel()
	events, err := r.engine.Rows.Events(call, r.binding.Task.ID, nil, 200)
	if err != nil {
		return ref, err
	}
	for _, e := range events {
		if e.Kind != "verification_dispatch_open" || !ports.Equal(e.Ref.RunID, &r.binding.RunID) {
			continue
		}
		doc, err := contract.CanonicalJSON(e.Detail)
		if err == nil && string(doc) == string(expected) {
			ref = e.Ref
		}
	}
	if ref.ID == 0 {
		return ref, invalid(ports.ErrInvalidEvidence)
	}
	return ref, nil
}

func memberID(member *string) string {
	if member == nil {
		return ""
	}
	return *member
}
