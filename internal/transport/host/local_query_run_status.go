package host

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent/activity"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/provider"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func (q *LocalQueries) observeMember(ctx context.Context, c ports.Caller, req ports.StatusRequest, member *ports.ChildSnapshot, parentSpec ports.SHA256) error {
	if member.RunID == nil {
		return nil
	}
	id := member.Task.ID
	row, run, err := q.Store.WatchdogTarget(ctx, id)
	if err != nil {
		var api *ports.APIError
		if errors.As(err, &api) && api.Code == ports.ErrNotFound {
			return nil
		}
		return err
	}
	binding := row.Summary.Task
	if run == nil || run.Binding.RunID != *member.RunID ||
		!record.Equal(binding.ParentID, member.Task.ParentID) ||
		!record.Equal(binding.Generation, &member.Generation) {
		return nil
	}
	view, err := q.status(ctx, req, row, run)
	if err != nil && contract.PublicError(err).Code == ports.ErrBindingChanged {
		return nil
	}
	if err == nil {
		source := row.Spec
		source.Digest = parentSpec
		q.acceptanceSources(ctx, c, &view, source)
		member.Observation = &view
	}
	return err
}

func (q *LocalQueries) status(ctx context.Context, req ports.StatusRequest, row ports.TaskRecord, active *ports.RunRecord) (ports.StatusView, error) {
	view := ports.StatusView{Task: row.Summary, CheckFiles: row.Spec.CheckFiles}
	view.Execution.Policy = ports.ObserverOnly
	view.Execution.Source = "local_task"
	view.Execution.Current = true
	view.Execution.Activity = ports.ObservationUnknown
	run := active
	if a := req.Activity; a != nil {
		if a.Limit < 0 || a.Limit > 100 {
			return view, contract.Error(ports.ErrUsage, nil)
		}
		page, err := q.activity(ctx, row, run, *a)
		if err != nil && a.Limit > 0 {
			return view, err
		}
		view.Activity = &page
		if a.Limit > 0 {
			view.Run = run
			if run != nil {
				view.Execution.At = runtime.ActivityAt(q.Runtime, row.Summary.Task.ID, run.Binding.RunID)
			}
			return view, nil
		}
	}
	document := make(map[string]any)
	if err := q.addStatusExecution(ctx, req, row, run, &view, document); err != nil {
		return ports.StatusView{}, err
	}
	if err := q.addStatusDiagnostics(ctx, req, row, run, &view, document); err != nil {
		return ports.StatusView{}, err
	}
	if err := q.addStatusHistory(ctx, req, row, run, document); err != nil {
		return ports.StatusView{}, err
	}
	if err := q.addStatusPublication(row, run, &view, document); err != nil {
		return ports.StatusView{}, err
	}
	id := row.Summary.Task.ID
	runtimeReport, err := q.Store.RuntimeEvidence(ctx, id, ports.EvidenceRuntime, 0, 20)
	if err != nil {
		return ports.StatusView{}, err
	}
	if task.TerminalState(string(row.Summary.State)) && terminalEvidenceQuiescent(run) {
		runtimeReport = terminalRuntimeEvidence(runtimeReport)
	}
	document["runtime_evidence"] = runtimeReport
	current, currentRun, err := q.Store.WatchdogTarget(ctx, id)
	if err != nil {
		return ports.StatusView{}, err
	}
	if current.Revision != row.Revision || !record.Equal(runID(currentRun), runID(run)) ||
		!record.Equal(current.Summary.Task.Generation, row.Summary.Task.Generation) {
		return ports.StatusView{}, contract.Error(ports.ErrBindingChanged, &id)
	}
	view.Document, err = json.Marshal(document)
	if err != nil {
		return ports.StatusView{}, err
	}
	outcome, _ := document["completion_outcome"].(ports.NoticeOutcome)
	facts := task.StatusFacts{Task: view.Task, RunID: runID(view.Run), ReportedState: view.Execution.Explanation.State,
		HasExecution: view.Run != nil, Current: true, Source: view.Execution.Source, ObservedAt: view.Execution.At, Inputs: view.Execution.Inputs,
		Criteria: view.Criteria, ManualUnverified: outcome.Manual == ports.NoticeStepUnverified}
	view.Execution.Explanation = task.Explain(facts).Explanation
	return view, nil
}

func terminalEvidenceQuiescent(run *ports.RunRecord) bool {
	return run == nil || run.State == ports.RunSettled && run.Child == nil
}

func terminalRuntimeEvidence(raw ports.JSONDocument) ports.JSONDocument {
	var doc map[string]any
	if json.Unmarshal(raw, &doc) != nil || doc == nil {
		return raw
	}
	doc["incidents"] = []any{}
	doc["incidents_truncated"] = false
	out, err := json.Marshal(doc)
	if err != nil {
		return raw
	}
	return ports.JSONDocument(out)
}

func (q *LocalQueries) addStatusExecution(ctx context.Context, req ports.StatusRequest, row ports.TaskRecord, run *ports.RunRecord, view *ports.StatusView, document map[string]any) error {
	if run != nil {
		view.Run = run
		at := runtime.ActivityAt(q.Runtime, row.Summary.Task.ID, run.Binding.RunID)
		view.Execution.At = at
		if run.State == ports.RunRunning {
			view.Execution.Explanation.State = "unknown"
			live, err := q.liveExecutor(ctx, row.Summary.Task.ID, *run, platform.Inspector{})
			if err != nil {
				return err
			}
			if live {
				view.Execution.Activity = ports.ObservationWitnessed
				view.Execution.Explanation.State = "active"
			}
		} else {
			view.Execution.Explanation.State = string(run.State)
		}
		inputs, handoff, environment, err := runtime.ReadExecutionView(ctx, q.Store, q.Store, row, *run)
		if err != nil {
			return err
		}
		view.Execution.Inputs = inputs
		view.Execution.Handoff = handoff
		view.Execution.Environment = environment
		if p := row.Product; p != nil && contract.ValidProduct(p.ID) && p.InputRevision != nil && p.InputSHA256 != nil &&
			contract.ValidSHA(*p.InputSHA256) && contract.ValidID(string(p.Run.RunID), "run") {
			view.Execution.InputCoverage = &ports.InputCoverage{
				Product: p.ID, Run: p.Run.RunID, Revision: *p.InputRevision, Generation: row.Summary.Task.Generation,
			}
			if p.Run.RunID == run.Binding.RunID {
				view.Execution.InputCoverage.At = run.FinishedAt
			}
		}
		attempt := run.Binding.Attempt
		if handoff != nil {
			attempt = handoff.Binding.Attempt
		} else if run.State == ports.RunSettled {
			attempt = max(attempt, parentactivity.ReadStage(run.Stage, run.Binding.RunID).Attempt)
		}
		if attempt != run.Binding.Attempt {
			bound := *run
			bound.Binding.Attempt = attempt
			view.Run = &bound
		}
	} else {
		view.Execution.Explanation.State = string(row.Summary.State)
	}
	uncertainty, err := q.Store.ExecutionUncertainty(ctx, row.Summary.Task.ID, runID(run))
	if err != nil {
		return err
	}
	if run == nil || run.State == ports.RunSettled {
		view.Execution.Explanation.State = "idle"
		uncertainChild := false
		if run != nil && run.Child != nil {
			obs, inspectErr := (platform.Inspector{}).Inspect(ctx, *run.Child)
			uncertainChild = inspectErr != nil || obs.Disposition != ports.ProcessAbsent && obs.Disposition != ports.ProcessOther
		}
		if !task.TerminalState(string(row.Summary.State)) && (uncertainty != nil || uncertainChild) {
			view.Execution.Explanation.State = "unknown"
		}
		if task.TerminalState(string(row.Summary.State)) {
			uncertainty = nil
		}
	} else if view.Execution.Activity != ports.ObservationWitnessed {
		view.Execution.Explanation.State = "unknown"
	}
	if view.Execution.Explanation.State != "unknown" {
		uncertainty = nil
	}
	document["execution_uncertainty"] = uncertainty
	checks, criteria, err := q.Store.VerificationSnapshot(ctx, row.Summary.Task, req.CheckHistory)
	if err != nil {
		return err
	}
	if run != nil {
		if progress, err := q.Store.ReadCheckProgress(ctx, row.Summary.Task.ID, run.Binding.RunID); err == nil &&
			(progress.Current != nil || progress.LastSettled != nil) {
			view.Execution.CheckProgress = &progress
		}
		view.Quota, err = q.Store.QuotaStatus(ctx, row.Summary.Task.ID, runID(run), time.Now())
		if err != nil {
			return err
		}
	}
	view.Checks, view.Criteria = checks, criteria
	handoff, err := q.Store.ReadHostCheckHandoff(ctx, ports.HostCheckHandoffRef{Task: row.Summary.Task.ID})
	if err != nil {
		return err
	}
	if handoff.Open != nil {
		view.HostCheckHandoff = task.HostCheckTaskGuidance(handoff, row, runID(run))
		if run != nil && run.State == ports.RunRunning && view.Execution.Activity == ports.ObservationWitnessed {
			task.SetHostContinuationStage(view.HostCheckHandoff, parentactivity.ReadStage(run.Stage, run.Binding.RunID).ID)
		}
		if handoff.Plan != nil && handoff.Plan.Environment == nil {
			view.Execution.HostCheck = task.ExplainHostCheck(handoff)
		}
	}
	view.Execution.Verification, err = q.Store.ReadVerificationLedger(ctx, row.Summary.Task, req.CheckHistory)
	if err != nil {
		return err
	}
	if req.VerifyRequirementProduct && view.Execution.Explanation.State != "unknown" {
		view.RequirementProduct = q.requirementProduct(ctx, row, run)
	}
	return nil
}

func (q *LocalQueries) addStatusDiagnostics(ctx context.Context, req ports.StatusRequest, row ports.TaskRecord, run *ports.RunRecord, view *ports.StatusView, document map[string]any) error {
	sample, alerts, sampleErr := q.Store.ReadWatchdog(ctx, row.Summary.Task.ID)
	service, watchErr := q.Layout.ObserverStatus(ctx)
	observerView := presentation.Watchdog(row, run, sample, alerts, service, time.Now())
	if sampleErr != nil || watchErr != nil {
		observerView = map[string]any{"state": "unavailable", "sample_error": "MONITOR_RECORD_UNAVAILABLE", "alerts": []any{},
			"observation": map[string]any{"state": "observer_unavailable", "current": false}}
	}
	id := row.Summary.Task.ID
	intervention, err := q.Store.Intervention(ctx, row, runID(run))
	view.Intervention = intervention
	if err != nil {
		return err
	}
	if n := view.Intervention; n != nil && n.Event == ports.BoardNoticeStalled && !currentObserverSample(service, n.ObservedAt) {
		view.Intervention = nil
	}
	document["watchdog"] = observerView
	document["stop_requested"] = row.Stop
	if view.Intervention != nil {
		document["intervention_notice"] = view.Intervention
	}
	if run != nil && row.Summary.Blocker != nil &&
		(*row.Summary.Blocker == "WORKER_BLOCKED" || *row.Summary.Blocker == "NEEDS_INPUT") {
		receipt, err := q.Store.WorkerBlocker(ctx, id, run.Binding.RunID)
		if err != nil {
			return err
		}
		if q.allowsWorkerBlocker(receipt) {
			document["worker_blocker"] = receipt
		}
	}
	if run != nil && run.State == ports.RunSettled && row.Summary.State == "blocked" && row.Summary.Blocker != nil && *row.Summary.Blocker == "WORKER_BLOCKED" {
		next, err := q.Store.WorkerNextStep(ctx, id, run.Binding.RunID)
		if err != nil {
			return err
		}
		if presentation.PublicStatusText(next) && !q.RejectWorkerBlockerDetails([]byte(next)) {
			document["next_step"] = next
		}
	}
	if row.Summary.Task.Kind == ports.StandaloneTask && row.Summary.State == "completed" &&
		row.Origin.Kind == contract.FeishuTaskOrigin && row.Origin.SessionID != nil &&
		req.ResultBinding != "" && *row.Origin.SessionID == req.ResultBinding && row.Product != nil {
		summary, err := q.Store.FeishuFinalSummary(ctx, id, *row.Product)
		if err != nil {
			return err
		}
		if summary != "" {
			document["final_summary"] = summary
		}
	}
	var liveReviewRun *ports.RunID
	if view.Execution.Activity == ports.ObservationWitnessed {
		liveReviewRun = runID(run)
	}
	acp, err := q.Store.ACPReviewStatus(ctx, id, liveReviewRun)
	if err != nil {
		return err
	}
	if acp != nil {
		document["acpx_reviewer"] = acp
	}
	if run != nil && row.Summary.State == "blocked" && row.Summary.Blocker != nil {
		readDetail := q.Store.WorkerPreExecutionDetail
		if *row.Summary.Blocker == "INVALID_PROTOCOL" {
			readDetail = q.Store.ReviewFailureDetail
		}
		detail, err := readDetail(ctx, id, run.Binding.RunID)
		if err != nil {
			return err
		}
		if len(detail) > 0 && len(detail) <= 2000 {
			env := os.Environ()
			var secrets []string
			for _, name := range credentialNames() {
				secrets = append(secrets, os.Getenv(name))
			}
			document["next_step"] = string(provider.Redact([]byte(detail), provider.Secrets(env, secrets)))
		}
	}
	if run != nil && row.Summary.Blocker != nil && *row.Summary.Blocker == "AUTH_BLOCKED" {
		evidence, err := q.Store.AuthenticationEvidence(ctx, id, run.Binding.RunID)
		if err != nil {
			return err
		}
		if evidence != nil {
			document["authentication_evidence"] = evidence
			document["authentication_witness"] = evidence["witness"]
		}
	}
	return nil
}

func (q *LocalQueries) addStatusHistory(ctx context.Context, req ports.StatusRequest, row ports.TaskRecord, run *ports.RunRecord, document map[string]any) error {
	id := row.Summary.Task.ID
	open := "open"
	questions, err := q.Store.Questions(ctx, &id, &open)
	if err != nil {
		return err
	}
	pending := make([]map[string]any, 0, len(questions))
	for _, question := range questions {
		if record.Equal(question.RunID, runID(run)) {
			pending = append(pending, presentation.InboxRow(question))
		}
	}
	document["pending"] = pending
	notices, err := q.Store.NoticeHistory(ctx, id)
	if err != nil {
		return err
	}
	delivery := make([]map[string]any, 0, len(notices))
	var completion any
	for _, n := range notices {
		var reason any
		if n.Reason != nil {
			switch *n.Reason {
			case ports.TaskFailureMuted, ports.NotificationModeSuppressed, ports.CompletionExpired, "REPOSITORY_MUTED", "NOTIFICATIONS_DISABLED", "INVALID_NOTICE_TARGET", "QUESTION_NOT_OPEN",
				"WATCHDOG_ALERT_INACTIVE", "PROGRESS_RUN_INACTIVE", "PROGRESS_WINDOW_EXPIRED", "PARENT_TASK_NOT_COMPLETED", "PARENT_EXCEPTION_INACTIVE":
				reason = *n.Reason
			default:
				reason = "DELIVERY_FAILED"
				if n.State == ports.NoticeUnknown {
					reason = "DELIVERY_UNCONFIRMED"
				}
			}
		}
		delivery = append(delivery, map[string]any{"id": n.ID, "kind": n.Kind, "state": n.State, "error": reason})
		if n.Kind == ports.NoticeCompletion {
			completion = n.State
		}
	}
	document["delivery"] = delivery
	if run != nil && row.Summary.Task.Kind == ports.StandaloneTask {
		outcome, err := q.Store.ReadCompletionOutcome(ctx, ports.ExecutionBinding{TaskID: id, RunID: runID(run)})
		if err != nil {
			return err
		}
		if outcome.Stage != "" {
			document["completion_outcome"] = outcome
		}
	}
	var sessionVerified *bool
	if row.Origin.Kind == "codex" && row.Origin.SessionID != nil {
		verified, verifyErr := verifyCodexSession(ctx, privateHome("CODEX_HOME", ".codex"), *row.Origin.SessionID)
		if verifyErr == nil {
			sessionVerified = &verified
		}
	}
	document["completion_notification"] = map[string]any{"origin": row.Origin.Kind, "state": completion, "session_verified": sessionVerified}
	document["worktree_state"] = row.WorktreeState
	if row.WorktreeState == "present" {
		document["worktree_observation"] = observeTaskCheckout(row)
	}
	if req.IncludeRecovery && run != nil {
		recovery, err := q.Store.RecoveryEvidence(ctx, id, run.Binding.RunID)
		if err != nil {
			return err
		}
		if len(recovery) != 0 {
			document["recovery"] = recovery
		}
	}
	review, panel, err := q.Store.StatusReviews(ctx, row, runID(run))
	if err != nil {
		return err
	}
	if len(review) != 0 {
		document["review"] = review
	}
	if len(panel) != 0 {
		document["review_panel"] = panel
	}
	history, repeated, err := q.Store.StatusHistory(ctx, row)
	if err != nil {
		return err
	}
	document["run_history"] = history
	document["repeated_worker_timeout"] = repeated
	document["spec_sha256"] = row.Spec.Digest
	document["reviewer_configured"] = row.Reviewer != nil
	return nil
}

func (q *LocalQueries) addStatusPublication(row ports.TaskRecord, run *ports.RunRecord, view *ports.StatusView, document map[string]any) error {
	id := row.Summary.Task.ID
	pushEnabled := row.Spec.PushEnabled()
	document["push_on_completion"] = pushEnabled
	if h := row.HostGit; h != nil {
		state, push := "pending", "pending"
		switch h.State {
		case ports.EffectApplied:
			state, push = "completed", "pushed"
		case ports.EffectRejected:
			state, push = "blocked", "not_attempted"
			if h.Reason != nil && (*h.Reason == ports.ErrHostPushFailed || *h.Reason == ports.ErrLandingRepairRequired) {
				push = "failed"
			}
		}
		finalization := map[string]any{
			"state": state, "error_code": h.Reason, "run_id": h.Candidate.Run.RunID,
			"product_id": h.Candidate.Product.ID, "commit": h.RefHead, "candidate_commit": h.Candidate.Commit,
			"branch": strings.TrimPrefix(h.Candidate.Ref, "refs/heads/"),
		}
		if h.Conflict != nil {
			finalization["conflict"] = landingConflictStatus(h.Conflict)
		}
		if pushEnabled {
			finalization["push"], finalization["push_state"] = push, push
			receipt := h.Landing
			if receipt == nil && !h.PushPending && q.Git != nil && h.Candidate.Commit != "" {
				var err error
				receipt, err = q.Git.PushReceipt(h.Candidate)
				if err != nil {
					return err
				}
			}
			if receipt == nil && h.State == ports.EffectApplied && h.Candidate.Commit != "" &&
				(h.Candidate.Commit == h.Candidate.Expected || h.Candidate.Expected == "" && h.Candidate.Commit == h.Candidate.Product.Base) {
				receipt = &ports.LandingReceipt{Push: "skipped", Head: h.Candidate.Commit}
			}
			if receipt != nil && receipt.Push != "" {
				finalization["push"], finalization["push_state"] = receipt.Push, receipt.Push
				if receipt.Target != "" {
					finalization["target_ref"], finalization["target_commit"] = receipt.Target, receipt.Head
				}
				if receipt.NonFastForward {
					finalization["push_rejection"] = "non_fast_forward"
				}
			}
		}
		document["host_finalization"] = finalization
	}
	document["commit_on_completion"] = row.Spec.Contract.CommitOnCompletion
	outcome, _ := document["completion_outcome"].(ports.NoticeOutcome)
	if row.Product != nil && row.Product.Run.Task.ID == id &&
		record.Equal(row.Product.Run.Task.Generation, row.Summary.Task.Generation) {
		commit := row.Product.Commit
		if h := row.HostGit; h != nil && h.Candidate.Product.ID == row.Product.ID && h.State == ports.EffectApplied && h.RefHead != nil {
			commit = h.RefHead
		} else if commit == nil {
			commit = row.Product.RetainedCommit
		}
		product := map[string]any{"product_id": row.Product.ID, "run_id": row.Product.Run.RunID,
			"commit": commit, "tree": row.Product.Tree, "checks_sha256": row.Product.ChecksSHA256}
		if row.Product.InputRevision != nil && *row.Product.InputRevision >= 0 &&
			row.Product.InputSHA256 != nil && contract.ValidSHA(*row.Product.InputSHA256) {
			product["task_input"] = map[string]any{"revision": *row.Product.InputRevision, "sha256": *row.Product.InputSHA256}
		}
		document["product"] = product
	}
	if row.Summary.Task.Kind == ports.StandaloneTask && run != nil && row.Product != nil {
		// A host retry can expose the occurrence only for the independently
		// bound, settled product shown in this status response.
		current := row.Product.Run.RunID == run.Binding.RunID
		if run.Kind == ports.RunHostGit || !current {
			current = run.Kind == ports.RunHostGit && outcome.Product == row.Product.ID
		}
		if o := task.ProductDecision(row, runID(run)); current && o != nil && outcome.Manual != ports.NoticeStepUnverified {
			view.AcceptanceOccurrence = o
			document["acceptance_occurrence"] = o
		}
	}
	if row.Acceptance != nil && row.Acceptance.Task.ID == id &&
		record.Equal(row.Acceptance.Task.Generation, row.Summary.Task.Generation) {
		if task.CompletedWithFailedChecks(row.Summary) {
			saved, err := record.Decode[record.Object](string(row.Acceptance.Detail))
			if err != nil {
				return err
			}
			history := make(record.Object)
			for _, key := range []string{"disposition", "criteria", "product_id", "base_commit", "run_id", "attachment_sha256", "receipt_id", "recorded_at"} {
				if value, ok := saved[key]; ok {
					history[key] = value
				}
			}
			document["legacy_acceptance"] = history
			document["acceptance"] = map[string]string{"disposition": "not_recorded"}
		} else {
			var saved struct {
				Run ports.RunID `json:"run_id"`
			}
			if run != nil && outcome.Manual != ports.NoticeStepUnverified &&
				json.Unmarshal(row.Acceptance.Detail, &saved) == nil && saved.Run == run.Binding.RunID {
				document["acceptance"] = map[string]any{"state": row.Acceptance.State, "run_id": saved.Run}
			}
		}
	}
	return nil
}

func landingConflictStatus(conflict *ports.LandingConflict) map[string]any {
	if conflict == nil {
		return nil
	}
	out := map[string]any{
		"category":    conflict.Category,
		"frozen_base": conflict.FrozenBase,
		"candidate":   conflict.Candidate,
		"target_ref":  conflict.TargetRef,
		"target_head": conflict.TargetHead,
		"paths":       conflict.Paths,
		"recovery":    conflict.Recovery,
	}
	if conflict.Receipt != nil {
		out["landing_receipt"] = conflict.Receipt
	}
	return out
}

func (q *LocalQueries) liveExecutor(ctx context.Context, id ports.TaskID, run ports.RunRecord, inspector ports.ProcessInspector) (bool, error) {
	if run.Executor == nil || inspector == nil {
		return false, nil
	}
	ledger, owner, err := q.Store.RuntimeRun(ctx, id)
	if err != nil {
		return false, err
	}
	obs, inspectErr := inspector.Inspect(ctx, *run.Executor)
	if ledger != nil && ledger.Binding.RunID == run.Binding.RunID && owner != nil &&
		owner.Process != nil && *owner.Process == *run.Executor && owner.Declaration.Policy == ports.ObserverOnly && owner.Declaration.Handover == ports.RuntimeHandoverVersion &&
		owner.Declaration.Schema == ports.LocalSchemaVersion &&
		inspectErr == nil && obs.Identity == *run.Executor && obs.Disposition == ports.ProcessLive {
		return true, nil
	}
	return false, nil
}

func observeTaskCheckout(row ports.TaskRecord) string {
	if row.Worktree == nil {
		return "unavailable"
	}
	return gitops.ObserveCheckout(*row.Worktree)
}
