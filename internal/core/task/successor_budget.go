package task

import (
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// VerificationAction is shared with the native SQLite decision writer. Its
// ordering matters for a mixed batch and for the observation-only policy.
func VerificationAction(policy ports.VerificationPolicy, eligible bool, issues []ports.VerificationIssue) (string, string) {
	if policy == ports.VerificationFingerprintV1 {
		if slices.ContainsFunc(issues, func(i ports.VerificationIssue) bool { return i.Attribution == ports.VerificationHostEnvironment }) {
			return "host_recheck", "structured_host_error"
		}
		if slices.ContainsFunc(issues, func(i ports.VerificationIssue) bool { return i.Attribution == ports.VerificationUnknown }) {
			return "controller_review", "diagnosis_required"
		}
		if slices.ContainsFunc(issues, func(i ports.VerificationIssue) bool { return i.AutoReworks >= 1 }) {
			return "controller_review", "fingerprint_rework_consumed"
		}
	}
	if eligible {
		return "worker_rework", "verification_retry_available"
	}
	return "controller_review", "verification_retry_unavailable"
}

func SuccessorBudgetPolicy(spec ports.FrozenSpec, reviewer *ports.ReviewerConfig) (ports.BudgetPolicy, error) {
	frozen, err := contract.ReadFrozenTask(spec.Document, spec.Digest, spec.Repo, spec.BaseTree)
	if err != nil {
		return ports.BudgetPolicy{}, err
	}
	if frozen.Reviewer != nil && reviewer == nil {
		return ports.BudgetPolicy{}, invalidSuccessor()
	}
	p := ports.BudgetPolicy{MaxAttempts: max(1, frozen.Contract.MaxAttempts), Verification: frozen.Contract.VerificationPolicy.Effective()}
	if reviewer != nil {
		cfg, err := contract.ReadFrozenReviewer(reviewer.Document, reviewer.Digest)
		if err != nil || cfg.Digest != reviewer.Digest {
			return p, invalidSuccessor()
		}
		p.ReviewLimit = contract.EffectiveAutoReviewRounds(cfg.MaxRounds, cfg.AutoReworkLimit, 0)
		p.Reviewer = cfg.Digest
		if len(cfg.Members) == 0 && cfg.Agent.Kind == ports.ProviderACPX {
			p.SingleFormat = []string{""}
		}
		p.CrossReview = cfg.CrossReview
		for _, member := range cfg.Members {
			p.Members = append(p.Members, member.ID)
			if member.Agent.Kind == ports.ProviderACPX {
				p.SingleFormat = append(p.SingleFormat, member.ID)
			}
		}
	}
	return p, nil
}

// BudgetGroupID is derived exactly once from the source authority. Instance
// identifies the authority database for local work, not an executor in a cluster.
func BudgetGroupID(root ports.ExecutionLocation) (ports.SHA256, error) {
	if !ValidExecutionLocation(root) {
		return "", invalidSuccessor()
	}
	var namespace any = root.Site.Instance
	if root.Site.Authority == ports.ClusterAuthority {
		namespace = root.Site.Node.Cluster
	}
	key := root.Key
	if key.Parent != "" {
		return contract.Digest([]any{"budget_group/v1", root.Site.Authority, namespace, "member", key.Parent, key.Child})
	}
	return contract.Digest([]any{"budget_group/v1", root.Site.Authority, namespace, "standalone", key.Task})
}

func ValidBudgetHead(head ports.BudgetHead) bool {
	return ValidExecutionLocation(head.Location) && contract.ValidSHA(head.Contract) && head.Fence > 0
}

func BudgetSuccessor(from, to ports.BudgetHead) bool {
	return ValidBudgetHead(from) && ValidBudgetHead(to) && to.Fence > from.Fence && ExecutionSuccessor(from.Location, to.Location)
}

func ExecutionSuccessor(a, b ports.ExecutionLocation) bool {
	if !ValidExecutionLocation(a) || !ValidExecutionLocation(b) || a.Site.Authority != b.Site.Authority || a.Site.Node.Cluster != b.Site.Node.Cluster ||
		a.Site.Authority == ports.LocalAuthority && a.Site.Instance != b.Site.Instance {
		return false
	}
	if a.Key.Parent == "" {
		return b.Key.Parent == "" && b.Key.Task != a.Key.Task
	}
	return a.Key.Parent == b.Key.Parent && a.Key.Child == b.Key.Child && a.Key.Task == b.Key.Task && b.Key.Generation == a.Key.Generation+1
}

func BudgetOrigin(head ports.BudgetHead, policy ports.BudgetPolicy) (ports.BudgetSnapshot, error) {
	var out ports.BudgetSnapshot
	if !ValidBudgetHead(head) || policy.MaxAttempts < 1 || policy.MaxAttempts > 10 || policy.ReviewLimit < 0 || policy.ReviewLimit > 50 ||
		policy.Verification != ports.VerificationObserveV1 && policy.Verification != ports.VerificationFingerprintV1 ||
		len(policy.Members) > 8 || len(policy.Members) == 1 || policy.CrossReview && len(policy.Members) != 2 ||
		policy.ReviewLimit == 0 && (policy.Reviewer != "" || len(policy.Members) != 0) ||
		policy.ReviewLimit > 0 && !contract.ValidSHA(policy.Reviewer) {
		return out, invalidSuccessor()
	}
	for i, id := range policy.Members {
		if !contract.ValidToken(id) || slices.Contains(policy.Members[:i], id) {
			return out, invalidSuccessor()
		}
	}
	g, err := BudgetGroupID(head.Location)
	if err != nil {
		return out, err
	}
	out.Group, out.Head, out.Policy = g, head, policy
	out.Execution = ports.BudgetWindow{Limit: policy.MaxAttempts, Series: g}
	out.Verification = out.Execution
	out.Review = ports.BudgetWindow{Limit: policy.ReviewLimit, Series: g}
	return out, nil
}

func BudgetRunValid(r ports.BudgetRun) bool {
	return ValidBudgetHead(r.Head) && r.Run != "" && r.Owner != "" && r.OwnerEpoch > 0 &&
		(r.Kind == ports.RunInitial || r.Kind == ports.RunResume || r.Kind == ports.RunRecheck && r.VerificationOnly)
}

func BudgetPermit(group ports.SHA256, run ports.BudgetRun, a ports.BudgetAction) (ports.SHA256, error) {
	if !BudgetRunValid(run) || !contract.ValidSHA(group) || a.Attempt < 1 || a.Intent < 1 || !contract.ValidSHA(a.Payload) {
		return "", invalidSuccessor()
	}
	return EvidenceDigest("budget_action/v1", []any{group, run, a})
}

func BudgetEventKey(group ports.SHA256, run ports.BudgetRun, a ports.BudgetAction, dimension, qualifier string) (ports.SHA256, error) {
	return EvidenceDigest("budget_event/v1", []any{group, dimension, qualifier, run.Head.Location, run.Run, a.Attempt, a.Stage, a.Intent, a.Round})
}

func exhausted(w ports.BudgetWindow) bool { return w.Used+w.Reserved >= w.Limit }

// BudgetRisk returns the single possible failure slot, if any. Observation
// operations still acquire a permit and settle their real receipt.
func BudgetRisk(s *ports.BudgetSnapshot, r ports.BudgetRun, a ports.BudgetAction) (*ports.BudgetWindow, error) {
	if s.Head != r.Head || !BudgetRunValid(r) || !contract.ValidSHA(a.Input) {
		return nil, staleSuccessor()
	}
	if a.Stage != ports.BudgetReviewCall && (a.RoundPermit != "" || a.Member != "" || a.FormatAttempt != 0 || a.Phase != "" || a.Previous != "") ||
		a.Stage != ports.BudgetWorker && a.RepairPermit != "" ||
		a.RepairPermit == "" && (a.RepairProduct != "" || a.RepairReceipt != 0) ||
		a.RepairPermit != "" && (!contract.ValidProduct(a.RepairProduct) || a.RepairReceipt < 1) {
		return nil, invalidSuccessor()
	}
	if a.Stage != ports.BudgetReview && a.Stage != ports.BudgetReviewCall && (a.Round != 0 || a.Config != "") {
		return nil, invalidSuccessor()
	}
	var window *ports.BudgetWindow
	switch a.Stage {
	case ports.BudgetWorker:
		if r.VerificationOnly || a.Product != "" {
			return nil, invalidSuccessor()
		}
		window = &s.Execution
		if exhausted(s.Verification) || s.Review.Limit > 0 && exhausted(s.Review) {
			return nil, contract.Error(ports.ErrBusy, nil)
		}
	case ports.BudgetChecks, ports.BudgetGuardrail:
		if !contract.ValidProduct(a.Product) {
			return nil, invalidSuccessor()
		}
		if !r.VerificationOnly {
			window = &s.Verification
		}
	case ports.BudgetReview, ports.BudgetReviewCall:
		if !contract.ValidProduct(a.Product) || s.Policy.ReviewLimit < 1 || s.Policy.Reviewer != a.Config || a.Round < 1 {
			return nil, invalidSuccessor()
		}
		if a.Stage == ports.BudgetReview && !r.VerificationOnly {
			window = &s.Review
		}
	default:
		return nil, invalidSuccessor()
	}
	if window != nil && exhausted(*window) {
		return nil, contract.Error(ports.ErrBusy, nil)
	}
	return window, nil
}

func (s *BudgetState) settleChecks(r ports.BudgetRun, a ports.BudgetAction, result ports.BudgetResult, d *ports.BudgetDecision) (int, error) {
	checks := result.Checks
	if checks == nil || a.Stage == ports.BudgetGuardrail && (checks.Passed || checks.Failure != nil) {
		return 0, invalidSuccessor()
	}
	if checks.Passed {
		if checks.Failure != nil || len(checks.Issues) > 0 {
			return 0, invalidSuccessor()
		}
		s.Verification.Used = 0
		s.Verification.Series = result.Evidence
		return 0, nil
	}
	if checks.Failure != nil {
		if *checks.Failure == "" || checks.RepairEligible || len(checks.Issues) > 0 {
			return 0, invalidSuccessor()
		}
		d.Action, d.Reason = "controller_review", "check_batch_failure"
		return 0, nil
	}
	if len(checks.Issues) == 0 {
		return 0, invalidSuccessor()
	}
	seen := map[ports.VerificationIssueKey]ports.VerificationIssue{}
	for _, issue := range checks.Issues {
		k := issue.VerificationIssueKey
		if k.Criterion == "" || !contract.ValidSHA(k.Fingerprint) ||
			issue.Attribution != ports.VerificationImplementation && issue.Attribution != ports.VerificationUnknown && issue.Attribution != ports.VerificationHostEnvironment {
			return 0, invalidSuccessor()
		}
		if prior, ok := seen[k]; ok {
			if prior.Attribution != issue.Attribution {
				return 0, invalidSuccessor()
			}
			continue
		}
		seen[k] = issue
		old := s.Issues[k]
		issue.AutoReworks, issue.EnvironmentRechecks = old.AutoReworks, old.EnvironmentRechecks
		d.Issues = append(d.Issues, issue)
	}
	count := 1
	if a.Stage == ports.BudgetGuardrail && r.VerificationOnly ||
		a.Stage == ports.BudgetChecks && s.Policy.Verification == ports.VerificationFingerprintV1 &&
			slices.ContainsFunc(d.Issues, func(i ports.VerificationIssue) bool { return i.Attribution == ports.VerificationHostEnvironment }) {
		count = 0
	}
	eligible := checks.RepairEligible && !r.VerificationOnly && s.Verification.Used+count < s.Verification.Limit
	d.Action, d.Reason = VerificationAction(s.Policy.Verification, eligible, d.Issues)
	for i, issue := range d.Issues {
		if d.Action == "worker_rework" {
			issue.AutoReworks++
		}
		d.Issues[i] = issue
		s.Issues[issue.VerificationIssueKey] = ports.VerificationLedgerIssue{VerificationIssue: issue, Event: result.Receipt, Run: r.Run, Product: a.Product}
	}
	if d.Action == "worker_rework" {
		var err error
		d.RepairPermit, err = EvidenceDigest("budget_repair/v1", []any{s.Group, d.Permit, result.Receipt, result.Evidence, d.Issues})
		if err != nil {
			return 0, err
		}
	}
	return count, nil
}

// BudgetState is a transaction-local working set. Issues only contains the
// issue keys in this decision, loaded under the group lock before evaluation.
type BudgetState struct {
	ports.BudgetSnapshot
	Issues map[ports.VerificationIssueKey]ports.VerificationLedgerIssue
}

func (s *BudgetState) SettleBudget(r ports.BudgetRun, a ports.BudgetAction, res ports.BudgetResult, reserved bool, d *ports.BudgetDecision) error {
	if res.Receipt <= 0 || !contract.ValidSHA(res.Evidence) || res.Effect != ports.EffectApplied && res.Effect != ports.EffectRejected && res.Effect != ports.EffectNotIssued {
		return invalidSuccessor()
	}
	if res.Effect != ports.EffectApplied && (res.Worker != "" || res.WorkerError != "" || res.Checks != nil || res.Verdict != "" || res.ReviewID != 0 || res.CallStatus != "") {
		return invalidSuccessor()
	}
	var w *ports.BudgetWindow
	delta := 0
	switch a.Stage {
	case ports.BudgetWorker:
		w = &s.Execution
		if res.Effect == ports.EffectApplied {
			switch res.Worker {
			case ports.WorkerFailed:
				if res.WorkerError == "" {
					delta = 1
				}
			case ports.WorkerNeedsInput, ports.WorkerCompleted, ports.WorkerBlocked:
			default:
				if res.WorkerError == "" {
					return invalidSuccessor()
				}
			}
		}
	case ports.BudgetChecks, ports.BudgetGuardrail:
		w = &s.Verification
		if res.Effect == ports.EffectApplied {
			var err error
			delta, err = s.settleChecks(r, a, res, d)
			if err != nil {
				return err
			}
		}
	case ports.BudgetReview:
		w = &s.Review
		if res.Effect == ports.EffectApplied {
			if res.ReviewID <= 0 {
				return invalidSuccessor()
			}
			switch res.Verdict {
			case "request_changes":
				if reserved {
					delta = 1
				}
			case "approve":
				if reserved {
					w.Used, w.Limit, w.Series = 0, s.Policy.ReviewLimit, res.Evidence
					s.Pending = 0
				}
			case "blocked":
			default:
				return invalidSuccessor()
			}
		}
	case ports.BudgetReviewCall:
		if res.Effect == ports.EffectApplied && res.CallStatus != "valid" && res.CallStatus != "INVALID_PROTOCOL" && res.CallStatus != "failed" {
			return invalidSuccessor()
		}
		return nil
	default:
		return invalidSuccessor()
	}
	if reserved {
		if w.Reserved <= 0 {
			return invalidSuccessor()
		}
		w.Reserved--
		w.Used += delta
	}
	w.Total += int64(delta)
	if w.Used+w.Reserved > w.Limit {
		return contract.Error(ports.ErrBusy, nil)
	}
	return nil
}

// CheckBudgetHistory verifies the sealed source against every observed run.
// The source reader, not a retry-stage projection, owns the run inventory.
func CheckBudgetHistory(h ports.BudgetHistory) error {
	if len(h.Runs) == 0 || !contract.ValidSHA(h.Digest) {
		return invalidSuccessor()
	}
	policy, err := EvidenceDigest("budget_policy/v1", h.Policy)
	if err != nil {
		return err
	}
	var previous ports.EventID
	var generation ports.Generation
	var archived *ports.ArchivedBudgetPolicy
	seen := make(map[ports.RunID]bool)
	for _, row := range h.Runs {
		if prior := row.Prior; prior != nil {
			if h.Source.Location.Key.Parent == "" || prior.Generation < generation || prior.Generation >= h.Source.Location.Key.Generation ||
				!contract.ValidSHA(prior.Contract) || archived != nil && prior.Generation == generation &&
				(prior.Contract != archived.Contract || prior.Reviewer != archived.Reviewer || !slices.Equal(prior.SingleFormat, archived.SingleFormat)) {
				return invalidSuccessor()
			}
			effective := h.Policy
			effective.Reviewer, effective.SingleFormat = prior.Reviewer, prior.SingleFormat
			if _, err := BudgetOrigin(h.Source, effective); err != nil {
				return err
			}
			archived, generation = prior, prior.Generation
		} else {
			generation = h.Source.Location.Key.Generation
		}
		if row.Run == "" || seen[row.Run] || row.Spec != h.Source.Contract || row.Limits != policy ||
			!contract.ValidSHA(row.Stage) || !contract.ValidSHA(row.Receipts) || len(row.Events) < 1 ||
			row.Prepared <= previous || row.Settled <= row.Prepared || row.Events[0].Step != ports.BudgetPrepare ||
			row.Events[0].Receipt != row.Prepared {
			return invalidSuccessor()
		}
		seen[row.Run] = true
		for i, e := range row.Events {
			// A legacy single-format provider has no separate review_failed
			// event. Only its witnessed non-verdict can share the settlement
			// position, never a dispatch or a charge.
			terminal := e.Receipt == row.Settled && e.Step == ports.BudgetSettle && e.Result != nil &&
				e.Result.Effect == ports.EffectRejected && len(e.Result.PriorCalls) == 1
			if e.Run.Head != h.Source || e.Run.Run != row.Run || e.Step == ports.BudgetAdvance || e.Step == ports.BudgetUnknown ||
				i > 0 && e.Step == ports.BudgetPrepare || e.Receipt <= previous ||
				(e.Receipt >= row.Settled && !terminal && e.Step != ports.BudgetApprove && e.Step != ports.BudgetNewReview) {
				return invalidSuccessor()
			}
			previous = e.Receipt
		}
		previous = max(previous, row.Settled)
	}
	want, err := EvidenceDigest("budget_history/v1", []any{h.Source, h.Policy, h.Runs})
	if err != nil || want != h.Digest {
		return invalidSuccessor()
	}
	return nil
}

func BudgetEventValid(e ports.BudgetEvent) bool {
	if (e.Step == ports.BudgetRecheck) != (e.Recheck != nil) || (e.Step == ports.BudgetNewReview) != (e.Repair != nil) {
		return false
	}
	if !contract.ValidSHA(e.Evidence) || e.Receipt < 1 {
		return false
	}
	if e.Step != ports.BudgetPrepare && e.ExpectedCursor != "" || e.Step != ports.BudgetAdvance && (e.Next != nil || e.NextReviewer != "") ||
		(e.Step == ports.BudgetApprove) != (e.Grant != nil) ||
		(e.Step == ports.BudgetSettle) != (e.Result != nil) {
		return false
	}
	a := e.Action
	if e.Step == ports.BudgetReserve {
		return e.Permit == "" && a.Intent == e.Receipt
	}
	if a != (ports.BudgetAction{}) {
		return false
	}
	switch e.Step {
	case ports.BudgetRecheck:
		return e.Permit == "" && e.Recheck.Event == e.Receipt && e.Recheck.Run == e.Run.Run &&
			e.Recheck.FailureEvent > 0 && e.Recheck.FailureEvent < e.Receipt && contract.ValidProduct(e.Recheck.Product) && len(e.Recheck.Issues) > 0
	case ports.BudgetApprove:
		return e.Permit == "" && e.Grant.AnswerEvent == e.Receipt && e.Grant.Evidence == e.Evidence
	case ports.BudgetNewReview:
		loc, source := e.Run.Head.Location, e.Repair
		return e.Permit == "" && loc.Key.Parent == "" && source.Task == loc.Key.Task && source.Run == e.Run.Run &&
			source.Generation == nil && source.Final == nil && contract.ValidProduct(source.Product)
	case ports.BudgetPrepare, ports.BudgetAdvance, ports.BudgetClose:
		return e.Permit == ""
	case ports.BudgetSettle:
		return e.Result.Receipt == e.Receipt && e.Result.Evidence == e.Evidence && contract.ValidSHA(e.Permit)
	case ports.BudgetIssue, ports.BudgetUnknown:
		return contract.ValidSHA(e.Permit)
	}
	return false
}
