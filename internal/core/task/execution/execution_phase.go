package execution

import (
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

// ProjectExecutionPhase is the shared, I/O-free projection for a card or a
// parent row. Sources establish freshness and authorization before projection.
func ProjectExecutionPhase(root ports.TaskID, f ports.ExecutionPhaseFacts) ports.ExecutionCard {
	if root == "" {
		root = f.TaskID
	}
	questions, questionGaps, openQuestion, budget := executionQuestions(f)
	phase, responsible, reason, next := executionPhase(f, openQuestion)
	var hostCheck *ports.HostCheckGuidance
	if g := f.HostCheck; g != nil && !f.StopRequested && !f.StopSettled && !openQuestion && f.RawStatus != "waiting_input" &&
		!(phase == ports.PhaseStopped || phase == ports.PhasePassed || phase == ports.PhaseAwaitingAcceptance || phase == ports.PhaseReconciling) {
		switch g.Phase {
		case "waiting_host", "host_environment", "refresh_host_plan", "product_repair", "check_diagnosis":
			phase = ports.PhaseBlocked
		case "host_check_claimed", "host_check_running", "importing_host_receipt", "worker_reconciliation", "continuation_host_checks", "continuation_review":
			phase = ports.PhaseVerifying
		}
		if g.Phase != "" {
			hostCheck = g
			next = g.Next
			if g.Phase != "continuation_host_checks" && g.Phase != "continuation_review" {
				f.PhaseSince = g.ProgressAt
			}
			switch g.Owner {
			case ports.ProcessCheck:
				responsible = ports.ResponsibleExecutionHost
			case ports.ProcessExecutor:
				responsible = ports.ResponsibleController
			case ports.ProcessWorker:
				responsible = ports.ResponsibleWorker
			case ports.ProcessReviewer:
				responsible = ports.ResponsibleReviewer
			}
		}
	}
	if phase == ports.PhaseAwaitingAcceptance || phase == ports.PhaseReconciling {
		questions = nil
	}
	answerable := len(questions) != 0
	intervention := f.Intervention
	if intervention != nil && ((intervention.Event == ports.BoardNoticeStalled && (f.StopRequested || f.RawStatus != "running")) ||
		(intervention.Event != ports.BoardNoticeStalled && phase != ports.PhaseBlocked)) {
		intervention = nil
	}
	needsIntervention := phase == ports.PhaseBlocked &&
		(slices.Contains(f.AllowedActions, "resume") || slices.Contains(f.AllowedActions, "answer"))
	card := ports.ExecutionCard{
		NoticeEvidence: f.NoticeEvidence,
		RootTaskID:     root, ControlEpoch: f.ControlEpoch, ExecutionBinding: f.ExecutionBinding, ProductID: f.ProductID,
		TaskLifecycleTimes: f.TaskLifecycleTimes,
		Kind:               f.Kind, Title: f.Title, ChildKey: f.ChildKey, Node: f.Node,
		RawStatus: f.RawStatus, RawReason: f.RawReason, DisplayPhase: phase, Responsible: responsible,
		Reason: reason, NextStep: next, Review: executionReview(f), HostCheck: hostCheck,
		Intervention: intervention, NeedsIntervention: needsIntervention,
		StopFence: f.StopRequested || f.StopSettled, BlockingMember: f.BlockingMember,
		Activity: f.Activity, ActiveWorker: f.ActiveWorker, ActiveWorkerAt: f.ActiveWorkerAt, WorkerStarts: f.WorkerStarts,
		PhaseSince: f.PhaseSince, LastObservedAt: f.LastObservedAt, ChecksPassedAt: f.ChecksPassedAt,
		Dependencies: f.Dependencies, WaitingFor: f.WaitingFor, Reconciliation: f.Reconciliation, Questions: questions, AssignedToMe: answerable || needsIntervention,
		Deliverables: f.Deliverables, PlannedHandoffs: f.PlannedHandoffs,
		MissingSources: append(append([]ports.ActionItemGap{}, f.MissingSources...), questionGaps...),
		AllowedActions: []string{},
	}
	if phase == ports.PhaseAwaitingAcceptance {
		// Manual-only contracts can settle an empty batch. Its timestamp is
		// useful for phase timing but does not establish a command result.
		card.NoticeEvidence.Checks = ""
		if f.Technical != nil && len(f.Technical.CommandCriteria) > 0 && executionCommandsPassed(f) {
			card.NoticeEvidence.Checks = "passed"
		}
	}
	if phase == ports.PhasePassed || phase == ports.PhaseAwaitingAcceptance || phase == ports.PhaseUnknown && f.ManualUnverified {
		o := &card.NoticeOutcome
		o.Stage, o.Product = ports.NoticeRunFinished, card.ProductID
		if executionMember(f.Kind) && phase == ports.PhasePassed {
			o.Stage = ports.NoticeMemberPassed
		}
		if phase == ports.PhaseAwaitingAcceptance {
			o.Manual = ports.NoticeStepPending
		} else if f.ManualUnverified {
			o.Manual = ports.NoticeStepUnverified
		}
		if f.Technical != nil && len(f.Technical.CommandCriteria) > 0 {
			o.Checks = ports.NoticeStepUnverified
			if executionCommandsPassed(f) {
				o.Checks = ports.NoticeStepPassed
			}
		}
		if f.Technical != nil && f.Technical.ReviewerConfigured {
			o.Review = ports.NoticeStepUnverified
			if card.Review == "passed" {
				o.Review = ports.NoticeStepPassed
			}
		}
	}
	// Require the effective reviewer configuration as well as a matching
	// active stage. A retained stage with no review contract leaves
	// verification with the execution host.
	if phase == ports.PhaseVerifying && f.RawStatus == "running" && !openQuestion &&
		f.Technical != nil && f.Technical.ReviewerConfigured &&
		f.Run != nil && f.Run.Current && f.Run.Active && f.Run.Stage == "review" &&
		sameExecutionRun(f.ExecutionBinding, f.Run.ExecutionBinding) {
		card.Review = "reviewing"
		if hostCheck == nil {
			card.Responsible = ports.ResponsibleReviewer
			card.NextStep = "Wait for the reviewer to finish the current round."
		}
	}
	if budget && !f.StopRequested && !f.StopSettled && (phase == ports.PhaseBlocked || phase == ports.PhaseNeedsInput) {
		card.Review = "awaiting_review_budget"
		card.Reason = "REVIEW_CHANGES_REQUESTED"
		card.Responsible = ports.ResponsibleHuman
		if answerable {
			card.NextStep = "Review the findings, grant 1–50 more rounds and resume, or stop the task."
		} else {
			card.NextStep = "Wait for an authorized person to review the request."
		}
		card.ActiveWorker = nil
	}
	if phase == ports.PhaseUnknown && len(f.MissingSources) == 0 {
		card.MissingSources = append(card.MissingSources, ports.ActionItemGap{
			Source: "execution_phase", TaskID: f.TaskID, ObservedAt: f.LastObservedAt, Code: "phase_unavailable",
		})
	}
	for _, action := range f.AllowedActions {
		switch action {
		case "accept":
			continue // Manual acceptance stays at the original entry point.
		case "answer":
			if !answerable {
				continue
			}
		case "resume":
			if openQuestion && answerable {
				card.CanResumeAfterAnswer = true
			}
			if openQuestion || hostCheck != nil && f.RawReason == ports.ErrHostCheckHandoffPending {
				continue
			}
		}
		card.AllowedActions = append(card.AllowedActions, action)
	}
	return card
}

func executionPhase(f ports.ExecutionPhaseFacts, openQuestion bool) (ports.DisplayPhase, ports.ExecutionResponsible, ports.ErrorCode, string) {
	state, reason := f.RawStatus, f.RawReason
	member := executionMember(f.Kind)
	currentRun := f.Run != nil && f.Run.Current && f.RunID != nil && *f.RunID != "" &&
		sameExecutionRun(f.ExecutionBinding, f.Run.ExecutionBinding)
	active := currentRun && f.Run.Active
	waiting := f.DependenciesPending || len(f.WaitingFor) != 0
	switch {
	case f.StopRequested && (!f.StopSettled || member && active &&
		slices.Contains([]ports.TaskState{"passed", "completed", "failed", "blocked"}, state)):
		return ports.PhaseStopping, ports.ResponsibleExecutionHost, reason, "Wait for stop settlement and cleanup"
	case terminalExecutionStop(state):
		return ports.PhaseStopped, ports.ResponsibleNone, reason, ""
	case member && f.ParentCheckpoint != nil && f.ParentCheckpoint.WaitingDependency:
		return ports.PhaseWaitingDependency, ports.ResponsibleUpstreamMember, reason, "Wait for the frozen upstream inputs"
	case member && f.ParentCheckpoint != nil && f.ParentCheckpoint.RecheckPending:
		return ports.PhaseReconciling, ports.ResponsibleParentScheduler, reason, "Wait for read-only verification of the retained product"
	case member && f.ParentCheckpoint != nil && f.ParentCheckpoint.NeedsRecovery:
		return ports.PhaseBlocked, ports.ResponsibleOperator, reason, "Inspect the stopped run and reconcile its execution through the parent"
	case member && f.ParentCheckpoint != nil && f.ParentCheckpoint.CleanupBlocked || f.Kind == ports.ParentTask && state == "reconciling" && reason == ports.ErrCleanupBlocked:
		return ports.PhaseBlocked, ports.ResponsibleExecutionHost, reason, "Inspect the current blocker"
	case member && (state == "invalidating" || state == "resetting"):
		return ports.PhaseReconciling, ports.ResponsibleExecutionHost, reconciliationReason(f), "Wait for invalidated execution cleanup"
	case member && state == "invalidated" || f.Kind == ports.ParentTask && state == "reconciling":
		return ports.PhaseReconciling, executionOwner(f.Responsible, ports.ResponsibleParentScheduler, ports.ResponsibleOperator), reconciliationReason(f), "Reconcile the current product bindings"
	case f.Kind == ports.ParentTask && state == "waiting_input" && f.ManualPending != nil:
		return ports.PhaseAwaitingAcceptance, ports.ResponsibleHuman, reason, "Review the current member product"
	case f.Kind == ports.ParentTask && state == "waiting_input":
		return ports.PhaseNeedsInput, ports.ResponsibleHuman, reason, "Review the current member question"
	case f.Kind == ports.ParentTask && state == "awaiting_acceptance":
		return ports.PhaseAwaitingAcceptance, ports.ResponsibleHuman, reason, "Review the current member product"
	case f.Kind == ports.ParentTask && state == "notifying":
		return ports.PhaseNotifying, ports.ResponsibleParentScheduler, reason, "Delivery notification in progress"
	case !f.StopRequested && !f.StopSettled && f.Kind != ports.ParentTask && (!member || f.Generation != nil && f.InputSHA != "") &&
		sameExecutionProduct(f.ExecutionProductBinding, f.ManualPending):
		return ports.PhaseAwaitingAcceptance, ports.ResponsibleHuman, reason, "Review the current product in the original workbench or CLI"
	case member && state == "integration_conflict" && f.ConflictRepair != nil && f.ConflictRepair.State == "running":
		return ports.PhaseRunning, ports.ResponsibleWorker, f.ConflictRepair.Reason, "Automatic conflict repair in progress"
	case member && state == "integration_conflict" && f.ConflictRepair != nil && f.ConflictRepair.State == "ready":
		return ports.PhaseQueued, ports.ResponsibleParentScheduler, f.ConflictRepair.Reason, "Wait for the scheduler to apply the repair"
	case f.ManualUnverified && !f.StopRequested && !f.StopSettled:
		return ports.PhaseUnknown, ports.ResponsibleNone, reason, "Verify the current manual acceptance receipt"
	case executionMemberPassed(f) || !member && state == "completed" && (f.Kind == ports.ParentTask || reason == ""):
		return ports.PhasePassed, ports.ResponsibleNone, reason, ""
	case state == "blocked" && reason == ports.ErrHostFinalizationPending && !f.StopRequested && !f.StopSettled &&
		currentRun && f.Run.Stage == "host_finalization":
		return ports.PhaseVerifying, ports.ResponsibleExecutionHost, reason, "Wait for host verification"
	case state == "blocked" || state == "failed" || state == "completed" && !member && reason != "" || member && state == "integration_conflict":
		if reason == ports.ErrVerificationEnvironment {
			return ports.PhaseBlocked, ports.ResponsibleExecutionHost, reason, "Restore the host prerequisites and recheck the candidate"
		}
		if state == "integration_conflict" && f.ConflictRepair != nil && f.ConflictRepair.Reason != "" {
			reason = f.ConflictRepair.Reason
		}
		return ports.PhaseBlocked, blockedExecutionOwner(f.Responsible, reason), reason, "Inspect the current blocker"
	case openQuestion:
		return ports.PhaseNeedsInput, ports.ResponsibleHuman, reason, "Review the current question"
	case member && f.ParentCheckpoint != nil && !sameExecutionProduct(f.ExecutionProductBinding, f.ParentCheckpoint.Passed) && executionTechnicalPassed(f):
		return ports.PhaseAwaitingParentReceipt, ports.ResponsibleParentScheduler, reason, "Wait for the parent to record the current product"
	case member && state == "integrating" || active && (f.Run.Stage == "verify" || f.Run.Stage == "review" || f.Run.Stage == "host_finalization"):
		return ports.PhaseVerifying, ports.ResponsibleExecutionHost, reason, "Wait for host verification"
	case active && !f.Run.ChecksOnly && slices.Contains([]string{"implement", "review_rework", "verification_repair"}, f.Run.Stage):
		return ports.PhaseRunning, ports.ResponsibleWorker, reason, "Monitor the current run"
	case f.Kind == ports.ParentTask && state == "running":
		return ports.PhaseRunning, ports.ResponsibleParentScheduler, reason, "Monitor the parent checkpoint"
	case !waiting && (f.DependenciesReady || f.Kind == ports.ParentTask) &&
		slices.Contains([]ports.TaskState{"queued", "pending", "reserved", "retry_pending", "preparing", "launching", "resuming"}, state):
		return ports.PhaseQueued, executionOwner(f.Responsible, ports.ResponsibleParentScheduler, ports.ResponsibleNode), reason, "Wait for execution capacity"
	case waiting:
		return ports.PhaseWaitingDependency, ports.ResponsibleUpstreamMember, reason, "Wait for the frozen upstream inputs"
	default:
		return ports.PhaseUnknown, ports.ResponsibleOperator, reason, "Inspect the missing observations"
	}
}

func executionMember(kind ports.TaskKind) bool {
	return kind == ports.ChildTask || kind == ports.FinalTask
}

func terminalExecutionStop(state ports.TaskState) bool {
	return state == "stopped" || state == "cancelled"
}

func sameExecutionRun(a, b ports.ExecutionBinding) bool {
	return a.TaskID != "" && a.TaskID == b.TaskID && ports.Equal(a.RunID, b.RunID) && ports.Equal(a.Generation, b.Generation)
}

func sameExecutionProduct(a ports.ExecutionProductBinding, b *ports.ExecutionProductBinding) bool {
	return b != nil && knownExecutionProduct(a) && a.ProductID == b.ProductID &&
		a.InputSHA == b.InputSHA && sameExecutionRun(a.ExecutionBinding, b.ExecutionBinding)
}

func knownExecutionProduct(p ports.ExecutionProductBinding) bool {
	return p.TaskID != "" && p.RunID != nil && *p.RunID != "" && p.ProductID != ""
}

func executionMemberPassed(f ports.ExecutionPhaseFacts) bool {
	return executionMember(f.Kind) && f.RawStatus == "passed" && f.Generation != nil && f.ParentCheckpoint != nil &&
		sameExecutionProduct(f.ExecutionProductBinding, f.ParentCheckpoint.Passed)
}

func executionTechnicalPassed(f ports.ExecutionPhaseFacts) bool {
	t := f.Technical
	if f.Generation == nil || t == nil || !knownExecutionProduct(f.ExecutionProductBinding) ||
		t.ReviewerConfigured && !sameExecutionProduct(f.ExecutionProductBinding, t.ReviewPassed) {
		return false
	}
	return len(t.CommandCriteria) == 0 || executionCommandsPassed(f)
}

func executionCommandsPassed(f ports.ExecutionPhaseFacts) bool {
	t := f.Technical
	return t.Checks != nil && sameExecutionProduct(f.ExecutionProductBinding, &t.Checks.Binding) &&
		!slices.ContainsFunc(t.CommandCriteria, func(id string) bool { return !slices.Contains(t.Checks.PassedCriteria, id) })
}

func executionReview(f ports.ExecutionPhaseFacts) string {
	switch {
	case f.Technical == nil:
		return "unknown"
	case !f.Technical.ReviewerConfigured:
		return "not_applicable"
	case sameExecutionProduct(f.ExecutionProductBinding, f.Technical.ReviewPassed):
		return "passed"
	default:
		return "pending"
	}
}

func executionQuestions(f ports.ExecutionPhaseFacts) ([]ports.ExecutionQuestionRef, []ports.ActionItemGap, bool, bool) {
	if f.StopRequested || f.StopSettled || slices.Contains([]ports.TaskState{"stopped", "cancelled", "passed", "completed", "awaiting_acceptance"}, f.RawStatus) {
		return nil, nil, false, false
	}
	var refs []ports.ExecutionQuestionRef
	var gaps []ports.ActionItemGap
	var openQuestion, budget bool
	for _, question := range f.Questions {
		item := question.Item
		if item.Type != ports.ActionQuestion {
			continue
		}
		id := ports.RequestID(item.ID)
		binding := ports.ExecutionBinding{TaskID: item.TaskID, RunID: item.RunID, Generation: item.Generation}
		code := ""
		switch {
		case !sameExecutionRun(f.ExecutionBinding, binding) || !contract.ValidID(item.ID, "request"):
			code = "question_binding_unavailable"
		case (f.Kind == ports.ChildTask || f.Kind == ports.FinalTask) && f.RunID == nil:
			code = "question_binding_unavailable"
		case item.Freshness != "current":
			code = "question_stale"
		default:
			openQuestion = true
			o := item.Occurrence
			if o == nil || o.Version != 1 || !task.ValidOccurrence(o.ID) || o.Kind != ports.CommandAnswer || o.QuestionID != id ||
				!sameExecutionRun(f.ExecutionBinding, ports.ExecutionBinding{TaskID: o.TaskID, RunID: o.RunID, Generation: o.Generation}) {
				code = "question_occurrence_unavailable"
			} else {
				budget = budget || f.RunID != nil && item.QuestionKind == ports.ReviewBudgetQuestion
				if question.CanAnswer {
					refs = append(refs, ports.ExecutionQuestionRef{Topic: question.Topic, QuestionID: id, OccurrenceID: o.ID, ReviewBudget: item.QuestionKind == ports.ReviewBudgetQuestion})
				}
			}
		}
		if code != "" {
			gaps = append(gaps, ports.ActionItemGap{TaskID: f.TaskID, Source: item.Source,
				SourceInstance: item.SourceInstance, ObservedAt: item.ObservedAt, Code: code})
		}
	}
	return refs, gaps, openQuestion, budget
}

func executionOwner(actual, fallback, alternative ports.ExecutionResponsible) ports.ExecutionResponsible {
	if actual == alternative {
		return actual
	}
	return fallback
}

func reconciliationReason(f ports.ExecutionPhaseFacts) ports.ErrorCode {
	if f.Reconciliation != nil && f.Reconciliation.Reason != "" {
		return f.Reconciliation.Reason
	}
	return f.RawReason
}

func blockedExecutionOwner(actual ports.ExecutionResponsible, reason ports.ErrorCode) ports.ExecutionResponsible {
	switch actual {
	case ports.ResponsibleController, ports.ResponsibleExecutionHost, ports.ResponsibleOperator:
		return actual
	}
	switch reason {
	case ports.ErrInputPending, ports.ErrInputDeliveryUnknown, ports.ErrLeaseLost,
		"REPAIR_NOT_AUTHORIZED", "REPAIR_AUTHORITY_MISSING":
		return ports.ResponsibleController
	case ports.ErrChecksRequired, ports.ErrCleanupBlocked, ports.ErrGuardrailViolation, ports.ErrLaunchFailed,
		"CHECKS_FAILED", "REPAIR_CLEANUP_UNVERIFIED", "REPAIR_WORKER_UNAVAILABLE", "MUTATION_VIOLATION":
		return ports.ResponsibleExecutionHost
	default:
		return ports.ResponsibleOperator
	}
}
