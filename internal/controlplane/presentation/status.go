package presentation

import (
	"encoding/json"
	"regexp"
	"strconv"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent/activity"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task/notice"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/credential"
)

var privateStatusText = regexp.MustCompile(`://[^/\s]+@|-----BEGIN (?:[A-Z ]+ )?PRIVATE KEY-----`)

// PublicStatusText screens free text from retained status records. Callers
// also check the credentials configured on their host or controller.
func PublicStatusText(s string) bool {
	return s != "" && !credential.Contains(s) && !privateStatusText.MatchString(s)
}

// Status projects an authorized StatusView into the shared CLI/REST/MCP document.
func (p *Projector) Status(view ports.StatusView) map[string]any {
	return p.status(view, false)
}

// StatusWithoutAnswers preserves the verified phase and responsibility,
// but does not disclose decisions available only to an answerer.
func (p *Projector) StatusWithoutAnswers(view ports.StatusView) map[string]any {
	return p.status(view, true)
}

func (p *Projector) status(view ports.StatusView, hideAnswers bool) map[string]any {
	fields := publicObject(view.Document)
	stage := publicStage(view, fields)
	facts := factsFromView(view, fields, stage)
	meta := p.progressMetaFromView(view, fields, facts.BlockedBy)
	if raw := stage["convergence"]; raw != nil {
		var sample ports.WorkerConvergence
		if json.Unmarshal(raw, &sample) == nil && sample.Action != "unknown" && sample.Changed != nil {
			meta.WorkChange = "changed"
		}
	}
	facts.Task.State = ports.TaskState(displayStatus(view))
	explanation := task.Explain(facts)
	if hideAnswers {
		// Both projections below pair the operations with their public names.
		actions, names := explanation.NextActions[:0], explanation.ActionNames[:0]
		for i, name := range explanation.ActionNames {
			if name != "answer" && name != "inspect_inbox" {
				actions = append(actions, explanation.NextActions[i])
				names = append(names, name)
			}
		}
		explanation.NextActions, explanation.ActionNames = actions, names
	}
	guidance := view.HostCheckHandoff
	hostCheckActive := guidance != nil && guidance.Phase != "" && !facts.Stop &&
		explanation.Phase != "waiting_human" && explanation.Phase != "completed"
	if hostCheckActive {
		g := guidance
		explanation.Phase, explanation.Responsible = g.Phase, string(g.Owner)
		if g.ProgressAt != nil {
			explanation.At = g.ProgressAt
		}
	}
	doc := map[string]any{
		"task_id":     string(view.Task.Task.ID),
		"repo":        view.Task.Task.Repository.Alias,
		"status":      displayStatus(view),
		"reason":      nullableBlocker(view.Task.Blocker),
		"updated_at":  publicTime(&view.Task.Updated),
		"progress":    p.Progress(explanation, meta),
		"explanation": explanationLegacy(explanation, view.Task.Task),
		"checks":      checkSummaries(view.Checks, view.CheckFiles),
		"review":      reviewSummary(view.Review),
	}
	if result := publicExecutionResult(view); result != nil {
		doc["execution_result"] = result
	}
	if view.Execution.HostCheck != nil {
		doc["host_check_execution"] = view.Execution.HostCheck
	}
	if view.Execution.CheckProgress != nil {
		doc["host_check_progress"] = view.Execution.CheckProgress
	}
	if view.HostCheckHandoff != nil {
		doc["host_check_handoff"] = view.HostCheckHandoff
		if hostCheckActive && view.HostCheckHandoff.Next != "" {
			doc["next_step"] = view.HostCheckHandoff.Next
		}
	}
	if view.Intervention != nil {
		doc["intervention_notice"] = view.Intervention
	}
	if len(view.RemoteDelivery) != 0 {
		doc["remote_delivery"] = view.RemoteDelivery
	}
	if view.Task.History != nil {
		doc["history"] = view.Task.History
	}
	if view.RetryLineage != nil {
		doc["retry_lineage"] = view.RetryLineage
	}
	if view.Execution.Verification != nil {
		doc["verification_ledger"] = view.Execution.Verification
	}
	if view.Quota != nil {
		doc["quota"] = view.Quota
	}
	binding := view.Task.Task
	if view.Task.Followup != nil {
		doc["followup"] = view.Task.Followup
		if view.Task.Followup.Reason != "" {
			doc["reason"] = view.Task.Followup.Reason
		}
	}
	applyPublicIdentity(doc, binding)
	if view.Execution.Source == "cluster_snapshot" || binding.Kind == ports.ParentTask && stringValue(fields["backend"]) == "cluster" {
		doc["backend"] = "cluster"
	}
	execution := map[string]any{
		"state": explanation.State, "run_id": nullableRunID(explanation.RunID),
		"verified": explanation.Verified, "stop_requested": explanation.Stop,
		"execution_policy": ports.ObserverOnly, "execution_deadline": nil,
		"elapsed_seconds": nil,
	}
	if stage != nil {
		doc["stage"] = stage
	}
	if view.Execution.Current && view.Run != nil && view.Run.StartedAt != nil && view.Run.FinishedAt != nil &&
		!view.Run.FinishedAt.Before(*view.Run.StartedAt) {
		execution["elapsed_seconds"] = view.Run.FinishedAt.Sub(*view.Run.StartedAt).Seconds()
	}
	doc["execution"] = execution
	if view.Execution.Policy != "" {
		doc["execution_policy"], doc["execution_deadline"] = view.Execution.Policy, nil
	}
	if (view.Execution.Current && view.Run != nil || view.Execution.Source == "parent_checkpoint") && fields["input"] == nil {
		doc["input"] = inputProgress(view.Execution.Inputs)
	}
	if view.Run != nil {
		doc["active_run"] = map[string]any{
			"run_id":  string(view.Run.Binding.RunID),
			"state":   string(view.Run.State),
			"attempt": int64(view.Run.Binding.Attempt),
		}
		evidence := ExecutionEvidence(view.Run.Binding.RunID, view.Execution.Inputs, view.Execution.Handoff)
		if environment := publicRunEnvironment(view.Run.Binding.RunID, view.Execution.Environment); environment != nil {
			evidence["execution_environment"] = environment
		}
		doc["execution_evidence"] = evidence
	}
	if view.Criteria != nil {
		doc["criterion_evidence"] = p.VerificationRows(view.Criteria)
		doc["verification_plan"] = p.VerificationPlan(view.Criteria)
	}
	checkFiles := view.CheckFiles
	if view.Parent != nil {
		checkFiles = view.Parent.Definition.Spec.CheckFiles
	}
	if checkFiles != nil {
		doc["check_files"] = contract.CheckFilesView(checkFiles)
	}
	if view.Review != nil {
		doc["review_receipt"] = reviewSummary(view.Review)
	}
	if view.Parent != nil {
		parent := p.parentSnapshot(view.Parent, hideAnswers)
		doc["parent"] = parent
		for _, key := range []string{"children", "final_acceptance", "control_epoch", "stop_requested", "runtime_evidence", "integration_node_id", "final_node_id", "activity"} {
			if value, exists := parent[key]; exists {
				doc[key] = value
			}
		}
		doc["backend"] = parent["backend"]
	} else if binding.Kind == ports.ParentTask {
		for _, key := range []string{"control_epoch", "stop_requested"} {
			if fields[key] != nil {
				doc[key] = fields[key]
			}
		}
		if fields["children"] != nil {
			var children []json.RawMessage
			if json.Unmarshal(fields["children"], &children) == nil {
				rows := make([]map[string]any, 0, len(children))
				for _, child := range children {
					rows = append(rows, checkpointMember(child))
				}
				doc["children"] = rows
			}
		}
		if fields["final_acceptance"] != nil {
			doc["final_acceptance"] = checkpointMember(fields["final_acceptance"])
		}
	}
	if view.ParentActivity != nil && binding.Kind == ports.ParentTask {
		doc["activity"] = view.ParentActivity
	}
	if view.NodeObservation != nil {
		doc["node_observation"] = p.NodeObservation(*view.NodeObservation)
	}
	if len(view.Commands.Items) > 0 {
		doc["commands"] = view.Commands.Items
	}
	if view.ParentCommands != nil {
		doc["parent_commands"] = view.ParentCommands.Items
	}
	if len(view.RequirementCoverage) > 0 {
		doc["requirement_coverage"] = view.RequirementCoverage
	}
	if raw := fields["watchdog"]; len(raw) > 0 {
		var owner *ports.RunRecord
		if statusRunMatches(view) {
			owner = view.Run
		}
		doc["watchdog"] = publicWatchdog(raw, owner, view.Intervention)
	}
	mergeLegacyDocument(doc, fields)
	applyControllerIntervention(doc, view.Intervention)
	if facts.QuestionsKnown {
		doc["pending_current"] = true
	} else if fields["pending"] != nil || fields["pending_current"] != nil || facts.Source == "parent_checkpoint" && facts.Task.State == "waiting_input" {
		delete(doc, "pending")
		doc["pending_current"] = false
	}
	failedCompletion := task.CompletedWithFailedChecks(view.Task)
	if failedCompletion {
		doc["legacy_advisory_completion"] = true
		if doc["acceptance"] != nil {
			doc["acceptance"] = map[string]string{"disposition": "not_recorded"}
		}
		delete(doc, "acceptance_occurrence")
	}
	// Older nodes recorded the published commit only in host_finalization.
	if raw, ok := doc["product"].(json.RawMessage); ok {
		host, _ := doc["host_finalization"].(json.RawMessage)
		id, commit := stringField(raw, "product_id"), stringField(host, "commit")
		if stringField(raw, "commit") == "" && id != "" && id == stringField(host, "product_id") &&
			stringField(host, "state") == "completed" && contract.ValidOID(ports.GitOID(commit)) {
			product := publicObject(raw)
			product["commit"], _ = json.Marshal(commit)
			doc["product"] = product
		}
	}
	if explanation.Review == "awaiting_review_budget" {
		doc["review_state"] = explanation.Review
		if doc["next_step"] == nil {
			doc["next_step"] = "Review the findings, grant 1–50 more rounds and resume, or stop the task."
		}
	}
	if doc["next_step"] == nil && facts.Task.State == "blocked" && !facts.Stop {
		switch explanation.Reason {
		case string(ports.ErrProviderExecutableMismatch), string(ports.ErrProviderProbeFailed), string(ports.ErrProviderProbeTimeout):
			doc["next_step"] = "Run ato agent doctor on the execution host to verify the configured worker executable."
		}
	}
	if receipt := WorkerBlocker(view); receipt != nil {
		doc["worker_blocker"] = receipt
	}
	if h := foregroundHandoff(view, fields, stage); h != nil {
		doc["foreground_handoff"] = h
	}
	applyForegroundClosure(doc, view.Task.ForegroundClosure)
	if view.Task.ForegroundClosure != nil {
		doc["next_step"] = nil
	}
	if view.AcceptanceOccurrence != nil && !failedCompletion {
		doc["acceptance_occurrence"] = view.AcceptanceOccurrence
	}
	if hideAnswers {
		delete(doc, "pending")
		if facts.QuestionsKnown {
			doc["pending_restricted"] = true
		}
		if facts.OpenQuestions > 0 || explanation.Review == "awaiting_review_budget" {
			delete(doc, "next_step")
		}
	}
	if !hideAnswers && len(view.ParentExceptionInbox) > 0 {
		doc["parent_exception_inbox"] = view.ParentExceptionInbox
	}
	if len(view.FollowThrough) > 0 {
		doc["notice_follow_through"] = controllerNotices(view.FollowThrough)
	}
	if view.Run != nil && view.Run.Binding.Task.ID == binding.ID && ports.Equal(view.Run.Binding.Task.Generation, binding.Generation) {
		if recovery := notice.TransportRecovery(view.Run); recovery != nil {
			doc["transport_recovery"] = recovery
		}
	}
	return doc
}

func applyForegroundClosure(doc map[string]any, closure *ports.ForegroundClosure) {
	if closure != nil {
		doc["status"] = "completed"
		doc["reason"] = "FOREGROUND_CLOSED"
		doc["foreground_closure"] = closure
	}
}

func factsFromView(view ports.StatusView, fields, stage map[string]json.RawMessage) task.StatusFacts {
	f := task.StatusFacts{
		Task:         view.Task,
		Dependencies: view.Execution.Explanation.Dependencies,
		BlockedBy:    blockedByFromFields(fields),
		Inputs:       view.Execution.Inputs,
		Criteria:     view.Criteria,
		Source:       view.Execution.Source,
		ObservedAt:   view.Execution.At,
	}
	if view.Task.Task.Kind == ports.StandaloneTask && view.Task.State == "completed" {
		var outcome ports.NoticeOutcome
		f.ManualUnverified = json.Unmarshal(fields["completion_outcome"], &outcome) == nil && outcome.Manual == ports.NoticeStepUnverified
	}
	if view.Run != nil {
		rid := view.Run.Binding.RunID
		f.RunID = &rid
		f.Stop = view.Run.Stop
		f.HasExecution = view.Run.State == ports.RunRunning || view.Run.State == ports.RunLaunching
		if ledger := view.Execution.Verification; ledger != nil && ledger.Policy == ports.VerificationFingerprintV1 &&
			ledger.Latest != nil && ledger.Latest.Run == rid && view.Task.State == "blocked" && view.Run.State == ports.RunSettled {
			f.VerificationResponsible = ledger.Latest.Responsible
		}
		if view.Execution.Current && f.Task.Blocker == nil && view.Run.Reason != nil {
			f.Task.Blocker = view.Run.Reason
		}
	}
	if view.Parent != nil {
		f.Stop = view.Parent.Stop
	} else if view.Task.Task.Kind == ports.ParentTask {
		f.Stop = string(fields["stop_requested"]) == "true"
	}
	f.Current = view.Execution.Current
	if stage != nil {
		f.StageID = stringValue(stage["stage_id"])
		_ = json.Unmarshal(stage["no_progress_streak"], &f.NoProgressStreak)
	}
	var pending []struct {
		ID         ports.RequestID           `json:"request_id"`
		Task       ports.TaskID              `json:"task_id"`
		Kind       string                    `json:"kind"`
		Reason     ports.ErrorCode           `json:"reason"`
		Occurrence *ports.DecisionOccurrence `json:"occurrence"`
	}
	currentQuestions := f.Current && f.Source != "cluster_snapshot" &&
		(f.Source != "node_read" || string(fields["pending_current"]) == "true")
	if raw := fields["pending"]; currentQuestions && json.Unmarshal(raw, &pending) == nil && pending != nil {
		f.QuestionsKnown, f.OpenQuestions = true, len(pending)
		for _, row := range pending {
			if row.Kind != ports.ReviewBudgetQuestion {
				continue
			}
			o := row.Occurrence
			if row.Reason == "REVIEW_CHANGES_REQUESTED" &&
				row.Task == f.Task.Task.ID && f.RunID != nil && o != nil && o.Kind == ports.CommandAnswer &&
				o.TaskID == row.Task && o.QuestionID == row.ID && task.ValidOccurrence(o.ID) &&
				ports.Equal(o.RunID, f.RunID) && ports.Equal(o.Generation, f.Task.Task.Generation) {
				f.ReviewBudgetOpen = true
			}
		}
	}
	f.ReportedState = view.Execution.Explanation.State
	if view.Execution.Explanation.State == "" {
		f.ReportedState = string(view.Execution.Activity)
	}
	if (f.ReportedState == "active" || f.ReportedState == "running") && view.Execution.Activity != ports.ObservationWitnessed {
		f.ReportedState = "unknown"
	}
	ex := view.Execution.Explanation
	if ex.Phase != "" || ex.Reason != "" {
		f.Dependencies = ex.Dependencies
	}
	return f
}

func (p *Projector) progressMetaFromView(view ports.StatusView, fields map[string]json.RawMessage, blockedBy []string) ProgressMeta {
	meta := ProgressMeta{BlockedBy: blockedBy}
	if snap := stringValue(fields["snapshot_ref"]); snap != "" {
		meta.SnapshotRef = snap
	} else if view.Task.Task.Generation != nil && view.Task.Task.ControlEpoch != nil {
		meta.SnapshotRef = string(view.Task.Task.ID) + "/g" + strconv.FormatInt(int64(*view.Task.Task.Generation), 10) + "/e" + strconv.FormatInt(int64(*view.Task.Task.ControlEpoch), 10)
	}
	meta.WorkChange = stringValue(fields["work_change_state"])
	meta.ActivitySource = coalesce(view.Execution.Source, p.DefaultSource, "observer")
	meta.ObservedAt = view.Execution.At
	meta.AuthenticationWitness = stringValue(fields["authentication_witness"])
	return meta
}

func displayStatus(view ports.StatusView) string {
	if task.CompletedWithFailedChecks(view.Task) {
		return "blocked"
	}
	if view.Task.ForegroundClosure != nil {
		return "completed"
	}
	return coalesce(string(view.Task.State), "unknown")
}

func explanationLegacy(e task.StatusExplanation, binding ports.TaskBinding) map[string]any {
	actions := e.ActionNames
	if actions == nil {
		actions = []string{}
	}
	var next any
	targets := make(map[string]ports.TaskID, len(actions))
	for i, action := range actions {
		if i == 0 {
			next = action
		}
		targets[action] = binding.ID
		if action == "stop" && binding.ParentID != nil {
			targets[action] = *binding.ParentID
		}
	}
	at := e.At
	if at == nil {
		at = &e.RecordedAt
	}
	return map[string]any{
		"phase":                e.Phase,
		"reason_code":          e.Reason,
		"responsible":          nullableString(e.Responsible),
		"reason_category":      nullableString(e.ReasonCategory),
		"allowed_next_actions": actions,
		"next_action":          next, "action_task_ids": targets,
		"input": inputProgress(e.Inputs), "host_checks": e.HostChecks,
		"review": e.Review, "manual_acceptance": e.ManualAcceptance,
		"evidence": map[string]any{"source": e.Source, "at": publicTime(at),
			"recorded_at": publicTime(&e.RecordedAt), "run_id": nullableRunID(e.RunID)},
		"execution": map[string]any{
			"state":          e.State,
			"reported_state": e.ReportedState,
			"verified":       e.Verified,
			"stop_requested": e.Stop,
			"run_id":         nullableRunID(e.RunID),
		},
	}
}

func checkSummaries(checks []ports.CheckReceipt, manifest *ports.FrozenCheckFiles) []map[string]any {
	out := make([]map[string]any, 0, len(checks))
	for _, c := range checks {
		if manifest != nil && c.CheckFilesSHA256 != manifest.Digest {
			out = append(out, map[string]any{"criterion_id": c.Criterion, "state": "pending"})
			continue
		}
		row := map[string]any{
			"criterion_id": c.Criterion,
			"state":        c.State,
			"receipt_id":   c.Proof.ReceiptID,
		}
		if c.Delegated != nil {
			row["host_check_receipt_event_id"] = c.Delegated.ID
		}
		if c.CheckFilesSHA256 != "" {
			row["check_files_sha256"] = c.CheckFilesSHA256
		}
		out = append(out, row)
	}
	return out
}

func reviewSummary(r *ports.ReviewReceipt) any {
	if r == nil {
		return nil
	}
	out := map[string]any{
		"receipt_id":    r.Proof.ReceiptID,
		"product_id":    string(r.Binding.Product),
		"round":         r.Binding.Round,
		"reviewer_kind": nullableString(string(r.Adapter)),
		"current":       nil,
		"run_id":        string(r.Binding.Run.RunID),
	}
	if r.Result.Verdict != nil {
		out["verdict"] = r.Result.Verdict.Verdict
	}
	return out
}

func publicStage(view ports.StatusView, document map[string]json.RawMessage) map[string]json.RawMessage {
	if !view.Execution.Current || !statusRunMatches(view) {
		return nil
	}
	fields := publicObject(view.Run.Stage)
	// A task-level stage can still describe the preceding run during resume.
	// Reject it before copying any fields used to explain the current run.
	runID, bound := fields["run_id"]
	sameRun := stringValue(runID) == string(view.Run.Binding.RunID)
	if fields == nil || (bound && !sameRun) {
		// Older writers can leave the run stage unbound. A current watchdog
		// sample can still identify the stage for a witnessed node run.
		if view.Execution.Source != "node_read" || view.Run.State != ports.RunRunning || view.Execution.Activity != ports.ObservationWitnessed {
			return nil
		}
		watchdog := publicObject(document["watchdog"])
		observation := publicObject(watchdog["observation"])
		sample := publicObject(observation["last_sample"])
		if stringValue(watchdog["state"]) != "observing" || string(observation["current"]) != "true" ||
			string(sample["execution_verified"]) != "true" || stringValue(sample["run_id"]) != string(view.Run.Binding.RunID) ||
			parentactivity.Stage(stringValue(sample["stage"])) == "" {
			return nil
		}
		return map[string]json.RawMessage{"stage_id": sample["stage"]}
	}
	if _, ok := stageAttempt(view.Run, fields); !ok {
		return nil
	}
	out := make(map[string]json.RawMessage)
	for _, key := range []string{"stage_id", "category", "state", "turn", "attempts", "max_attempts",
		"elapsed_seconds", "execution_failures", "verification_failures", "review_rework_rounds",
		"no_progress_streak", "max_no_progress", "progress_made", "repeated_kind", "max_execution_failures", "max_review_rounds", "remaining_stage_ids"} {
		if fields[key] != nil {
			out[key] = fields[key]
		}
	}
	if stringValue(fields["stage_id"]) == "implement" && view.Run.State == ports.RunRunning {
		// Older stages can carry a retry flag across a dispatch boundary.
		// Require a matching observation before projecting the live flag.
		if fields["progress_made"] != nil {
			out["progress_made"] = json.RawMessage("false")
		}
		if c, advanced := publicConvergence(fields["convergence"], view.Run.StartedAt); c != nil &&
			sameRun && view.Run.Binding.RunID != "" && (fields["state"] == nil || stringValue(fields["state"]) == "running") {
			out["convergence"] = c
			var streak int
			if advanced && json.Unmarshal(fields["no_progress_streak"], &streak) == nil && streak == 0 && string(fields["progress_made"]) == "true" {
				out["progress_made"] = fields["progress_made"]
			}
		}
	}
	if facts := notice.RunFacts(view.Run, view.Task.Blocker); facts.ReadOnlyFailure != "" {
		out["read_only_failure"], _ = json.Marshal(facts.ReadOnlyFailure)
	}
	var delta *ports.ReviewBlockerDelta
	if sameRun && json.Unmarshal(fields["review_blockers"], &delta) == nil && delta != nil &&
		delta.New >= 0 && delta.Repeated >= 0 && delta.NoLongerReported >= 0 &&
		delta.EvidenceChanged >= 0 && delta.EvidenceChanged <= delta.Repeated {
		out["review_blockers"], _ = json.Marshal(delta)
	}
	var steps []map[string]json.RawMessage
	if json.Unmarshal(fields["steps"], &steps) == nil && steps != nil {
		outSteps := make([]map[string]json.RawMessage, 0, len(steps))
		for _, step := range steps {
			clean := make(map[string]json.RawMessage)
			for _, key := range []string{"stage_id", "step_id", "state", "attempts"} {
				if v := step[key]; v != nil {
					clean[key] = v
				}
			}
			outSteps = append(outSteps, clean)
		}
		out["steps"], _ = json.Marshal(outSteps)
	}
	return out
}

func nullableBlocker(code *ports.ErrorCode) any {
	if code == nil {
		return nil
	}
	return string(*code)
}

// Cluster parent status currently supplies controller checkpoint summaries
// rather than full member read views.
func checkpointMember(raw json.RawMessage) map[string]any {
	fields := publicObject(raw)
	out := map[string]any{}
	for _, key := range []string{"task_id", "parent_task_id", "child_key", "role", "generation", "run_id", "reason", "execution_node_id", "acceptance_occurrence"} {
		if fields[key] != nil {
			out[key] = fields[key]
		}
	}
	if stringValue(fields["role"]) == string(ports.FinalTask) {
		out["role"] = "final_acceptance"
	}
	out["status"] = coalesce(stringValue(fields["state"]), "unknown")
	out["execution"] = map[string]any{"state": "unknown", "verified": false}
	out["backend"] = "cluster"
	return out
}

func applyPublicIdentity(doc map[string]any, binding ports.TaskBinding) {
	role := string(binding.Kind)
	if binding.Kind == ports.FinalTask {
		role = "final_acceptance"
	}
	if role == "" {
		role = "standalone"
	}
	doc["role"], doc["parent_task_id"] = role, binding.ParentID
	doc["execution_node_id"], doc["backend"] = nil, "local"
	if binding.Node != nil {
		doc["execution_node_id"], doc["backend"] = binding.Node.Node, "cluster"
	}
	if binding.ChildName != "" {
		doc["child_key"] = binding.ChildName
	}
	if binding.Generation != nil {
		doc["generation"] = *binding.Generation
	}
}

func nullableString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func mergeLegacyDocument(dst map[string]any, extra map[string]json.RawMessage) {
	if dst["review"] == nil && extra["review"] != nil {
		review := publicObject(extra["review"])
		dst["review"] = selectEvidenceFields(review, "run_id", "product_id", "reviewer_kind", "verdict", "round", "current", "assessments")
	}
	// The read adapter supplies these already-sanitized section DTOs.
	mergeHistoryDocument(dst, extra)
	if stringValue(extra["worktree_state"]) == "present" {
		switch observed := stringValue(extra["worktree_observation"]); observed {
		case "missing", "binding_changed", "inaccessible", "unavailable", "linked":
			dst["worktree_observation"] = observed
		}
	}
	if raw := extra["completion_outcome"]; len(raw) != 0 {
		outcome := publicObject(raw)
		if len(outcome) != 0 {
			dst["completion_outcome"] = selectEvidenceFields(outcome, "stage", "product_id", "host_checks", "check_attempt", "review",
				"manual_acceptance", "manual_count", "commit", "commit_id", "local_landing", "landing_target", "landing_head",
				"landing_event", "push", "remote_targets", "remote_verified", "remote_not_contained", "remote_target_absent", "update")
		}
	}
	for _, key := range []string{"input", "runtime_evidence", "failure_evidence",
		"recovery", "check_history", "review_panel",
		"final_summary", "product", "commit_on_completion", "push_on_completion", "host_finalization", "acceptance", "acceptance_occurrence", "pending", "delivery", "worktree_state",
		"next_step", "parent_exception_delivery", "conflict_repair", "legacy_acceptance", "acpx_reviewer", "completion_notification",
		"reviewer_configured", "authentication_evidence", "spec_sha256", "blocked_by", "error"} {
		if _, exists := dst[key]; !exists && extra[key] != nil {
			dst[key] = extra[key]
		}
	}
}

func stringField(doc ports.JSONDocument, key string) string {
	if len(doc) == 0 {
		return ""
	}
	var m map[string]any
	if json.Unmarshal(doc, &m) != nil {
		return ""
	}
	v, _ := m[key].(string)
	return v
}

func boolField(doc ports.JSONDocument, key string) bool {
	if len(doc) == 0 {
		return false
	}
	var m map[string]any
	if json.Unmarshal(doc, &m) != nil {
		return false
	}
	v, _ := m[key].(bool)
	return v
}

func blockedByFromDocument(doc ports.JSONDocument) []string {
	return blockedByFromFields(publicObject(doc))
}

func blockedByFromFields(fields map[string]json.RawMessage) []string {
	var raw []any
	if err := json.Unmarshal(fields["blocked_by"], &raw); err != nil || raw == nil {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// ExecutionEvidence is the read-scope projection for a previously authorized
// task. Raw handoff facts, origin, repository paths and input bodies are private.
func ExecutionEvidence(run ports.RunID, inputs ports.InputProgress, handoff *ports.Handoff) map[string]any {
	doc := map[string]any{
		"run_id": run, "execution_policy": ports.ObserverOnly, "execution_deadline": nil,
		"inputs": map[string]any{
			"stored_revision": inputs.Stored, "selected_revision": inputs.Selected,
			"prepared_revision": inputs.Prepared, "native_ack_revision": inputs.NativeAck,
			"native_offered_revision": inputs.NativeOffered, "native_delivery_state": inputs.NativeDelivery, "delivery_mode": inputs.DeliveryMode,
			"covered_revision": inputs.Covered, "pending": inputs.Pending,
		},
	}
	if handoff != nil && handoff.Binding.RunID == run {
		proof := map[string]any{
			"version": handoff.Version, "status": handoff.Status,
			"attempt": handoff.Binding.Attempt, "selected_revision": handoff.Inputs.Revision,
		}
		if handoff.Dispatch != nil {
			proof["dispatch_event_id"] = handoff.Dispatch.ID
		}
		doc["handoff"] = proof
	}
	return doc
}
