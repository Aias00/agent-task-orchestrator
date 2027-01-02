package presentation

import (
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// TaskList projects list pagination with legacy task summary fields.
func (p *Projector) TaskList(list ports.TaskList) map[string]any {
	tasks := make([]map[string]any, 0, len(list.Tasks))
	var blocked []ports.TaskID
	for _, t := range list.Tasks {
		row := p.TaskSummary(t)
		// Controller parents coordinate a graph without running on a
		// member node. Placement belongs to the individual members.
		if list.Authority == ports.ClusterAuthority && t.Task.Kind == ports.ParentTask {
			row["backend"] = "cluster"
		}
		tasks = append(tasks, row)
		// Inbox is action-oriented. Include even non-actionable blockers in the
		// authorized page index without reading other pages or expanding scopes.
		if t.State == "blocked" {
			blocked = append(blocked, t.Task.ID)
		}
	}
	out := map[string]any{"tasks": tasks, "next_cursor": list.NextCursor}
	if len(blocked) > 0 {
		out["blocked_on_page"] = blocked
	}
	if list.ViewDigest != "" {
		out["view_digest"] = list.ViewDigest
	}
	if list.NextCursor != nil {
		out["next_cursor"] = string(*list.NextCursor)
	}
	if list.HasMore {
		out["has_more"] = true
	}
	return out
}

// TaskSummary matches projections.task_summary legacy fields.
func (p *Projector) TaskSummary(t ports.TaskSummary) map[string]any {
	status := coalesce(string(t.State), "unknown")
	out := map[string]any{
		"task_id":    string(t.Task.ID),
		"repo":       string(t.Task.Repository.Alias),
		"status":     status,
		"updated_at": publicTime(&t.Updated),
		"reason":     nullableBlocker(t.Blocker),
	}
	if t.Task.Node != nil {
		out["execution_node_id"] = string(t.Task.Node.Node)
		out["backend"] = "cluster"
	}
	if t.Task.Kind != "" && t.Task.Kind != ports.StandaloneTask {
		applyPublicIdentity(out, t.Task)
	}
	if t.Followup != nil {
		out["followup"] = t.Followup
		if t.Followup.Reason != "" {
			out["reason"] = t.Followup.Reason
		}
	}
	if t.Dependencies != nil {
		dependencies := make([]map[string]ports.TaskID, 0, len(t.Dependencies))
		for _, id := range t.Dependencies {
			dependencies = append(dependencies, map[string]ports.TaskID{"task_id": id})
		}
		out["dependencies"] = dependencies
	}
	if t.History != nil {
		out["history"] = t.History
	}
	if t.PendingAcceptance {
		out["pending_acceptance"] = true
	}
	applyForegroundClosure(out, t.ForegroundClosure)
	return out
}

// InboxPage projects inbox pagination with legacy row shape.
func (p *Projector) InboxPage(page ports.Page[ports.Question]) map[string]any {
	return p.InboxPageWithTotal(page, page.InboxTotal)
}

// InboxPageWithTotal takes the count before slicing the authorized rows.
func (p *Projector) InboxPageWithTotal(page ports.Page[ports.Question], total *int64) map[string]any {
	rows := make([]map[string]any, 0, len(page.Items))
	for _, q := range page.Items {
		rows = append(rows, InboxRow(q))
	}
	out := map[string]any{
		"requests":    rows,
		"count":       total,
		"next_cursor": page.NextCursor,
	}
	if page.InboxTask != nil {
		out["task_id"] = *page.InboxTask
	}
	if page.InboxTask != nil || len(page.Unavailable) != 0 {
		unavailable := page.Unavailable
		if unavailable == nil {
			unavailable = []ports.InboxUnavailable{}
		}
		out["unavailable"] = unavailable
	}
	return out
}

// InboxRow maps one authorized question to the historical inbox row.
func InboxRow(q ports.Question) map[string]any {
	out := map[string]any{
		"request_id":   string(q.ID),
		"task_id":      string(q.TaskID),
		"kind":         q.Kind,
		"question":     q.Text,
		"reason":       q.Reason,
		"created_at":   publicTime(&q.OpenedAt),
		"continuation": q.Continuation,
	}
	if q.Occurrence != nil {
		raw, _ := json.Marshal(q.Occurrence)
		out["occurrence"] = json.RawMessage(raw)
	}
	if q.Clarification != nil {
		out["clarification"] = q.Clarification
	}
	return out
}

// Trace projects trace/events with legacy and paginated metadata.
func (p *Projector) Trace(view ports.TraceView) map[string]any {
	id := view.TaskID
	if id == "" && len(view.Events) != 0 {
		id = view.Events[0].Ref.TaskID
	}
	return p.TraceForTask(view, id)
}

// TraceForTask also binds empty pages to the authorized public task ID.
func (p *Projector) TraceForTask(view ports.TraceView, id ports.TaskID) map[string]any {
	if view.Timeline != nil {
		return timelineFields(*view.Timeline)
	}
	events := make([]map[string]any, 0, len(view.Events))
	for _, e := range view.Events {
		events = append(events, map[string]any{
			"id": e.Ref.ID, "run_id": nullableRunID(e.Ref.RunID), "kind": e.Kind,
			"created_at": publicTime(&e.OccurredAt), "detail": publicTraceDetail(e),
		})
	}
	out := map[string]any{"events": events}
	if id != "" {
		out["task_id"] = id
	}
	if member := view.Member; member != nil && member.ParentID != nil {
		out["parent_task_id"], out["child_key"] = *member.ParentID, member.ChildName
	}
	if view.RunID != nil && view.Execution != nil {
		out["execution_evidence"] = ExecutionEvidence(*view.RunID, view.Execution.Inputs, view.Execution.Handoff)
	}
	if view.Paginated {
		out["next_cursor"] = view.NextCursor
	}
	return out
}

func publicTraceDetail(event ports.Event) ports.JSONDocument {
	switch event.Kind {
	case ports.WorkerProtocolActivityEvent:
		if fact := ports.DecodeWorkerProtocolActivity(event.Detail); event.Ref.RunID != nil && fact != nil && fact.Dispatch < event.Ref.ID {
			body, _ := json.Marshal(fact)
			return body
		}
		return nil
	case "run_prepared":
		var mode ports.RunPreparationMode
		if json.Unmarshal(event.Detail, &mode) != nil {
			return nil
		}
		if mode.ReviewContinuation != nil {
			mode.ReviewContinuation.RepairSignature = ""
		}
		if mode.ReviewRetry != nil {
			mode.ReviewRetry.Checks = nil
		}
		body, _ := json.Marshal(mode)
		return body
	case "review_failed":
		fields := publicObject(event.Detail)
		if raw := fields["retry"]; raw != nil {
			var retry ports.ReviewRetry
			if json.Unmarshal(raw, &retry) != nil {
				return nil
			}
			retry.Checks = nil
			fields["retry"], _ = json.Marshal(retry)
		}
		body, _ := json.Marshal(fields)
		return body
	case "notification_enqueued", "notification_disposed", "notification_dispatch_intent", "notification_sent", "followup_queued",
		"retry_failure_delivery", "retry_predecessor", "retry_replacement", "notice_follow_through":
		return nil
	case ports.RemoteDeliveryIntentEvent, ports.RemoteDeliveryOpenedEvent, ports.RemoteDeliveryObservedEvent:
		var detail struct {
			Scope       ports.RemoteDeliveryScope        `json:"scope"`
			Observation *ports.RemoteDeliveryObservation `json:"observation,omitempty"`
		}
		if json.Unmarshal(event.Detail, &detail) != nil {
			return nil
		}
		body, _ := json.Marshal(detail)
		return body
	case "host_check_handoff_opened", "host_check_handoff_received":
		return HostCheckTraceDetail(event)
	case "worker_failure_evidence":
		fields := publicObject(event.Detail)
		delete(fields, "quota_binding")
		delete(fields, "failure_binding_sha256")
		data, _ := json.Marshal(fields)
		return data
	case "worker_repair_coverage", "worker_repair_failure":
		// Trace readers can see gaps without receiving worker-supplied
		// observations or repository paths from the private review package.
		fields := publicObject(event.Detail)
		delete(fields, "repair_checks")
		delete(fields, "failure_signature")
		data, _ := json.Marshal(fields)
		return data
	case "worker_finished":
		return record.StripWorkerBlockerDetail(event.Detail)
	case "question_answered", "acceptance_recorded":
		fields := publicObject(event.Detail)
		delete(fields, "decision")
		delete(fields, "decision_result")
		delete(fields, "answer_request_sha256")
		data, _ := json.Marshal(fields)
		return data
	case ports.WorktreeArchiveIntentEvent, ports.WorktreeArchivedEvent, ports.WorktreeRestoreIntentEvent, ports.WorktreeRestoredEvent,
		ports.WorktreeRemovalIntentEvent, ports.WorktreeRemovalPreparedEvent,
		ports.RunEnvironmentSamplingEvent, ports.RunChildStartedEvent, ports.RunChildCleanupEvent, ports.RunChildRecoveryEvent, ports.WorkerEnvironmentEvent, ports.DescendantObservationEvent,
		"worker_handoff", "worker_dispatch_open", ports.AttemptBeforeEvent, ports.AttemptAfterEvent, "dependency_manifest", "task_input_snapshot",
		"task_input_offer", "native_input_ack", "native_input_grant", "native_input_offered", "runtime_incident", "feishu_final_result":
		return nil
	}
	return event.Detail
}

// Diff projects authorized diff metadata.
func (p *Projector) Diff(view ports.DiffView, taskID ports.TaskID) map[string]any {
	if view.Attempt != nil {
		taskID = view.Attempt.Task
	}
	out := map[string]any{
		"task_id":   string(taskID),
		"base":      string(view.Base),
		"truncated": view.Truncated,
	}
	if view.Attempt != nil {
		attempt := *view.Attempt
		if attempt.ReviewCoverage == nil {
			coverage := attempt.Coverage(view.Truncated)
			attempt.ReviewCoverage = &coverage
		}
		out["attempt_diff"] = &attempt
		out["review_coverage"] = attempt.ReviewCoverage
	} else {
		out["review_coverage"] = diffCoverage(view)
	}
	if len(view.Files) > 0 {
		files := make([]map[string]any, 0, len(view.Files))
		for _, f := range view.Files {
			row := map[string]any{"path": f.Path, "status": f.Status}
			if f.Added != nil {
				row["added"] = *f.Added
			}
			if f.Deleted != nil {
				row["deleted"] = *f.Deleted
			}
			files = append(files, row)
		}
		out["files"] = files
	}
	if len(view.Patch) > 0 {
		out["patch_bytes"] = len(view.Patch)
	}
	return out
}

func diffCoverage(view ports.DiffView) *ports.DiffReviewCoverage {
	unreviewable := 0
	for _, file := range view.Files {
		if (file.Binary != nil && *file.Binary) || !ports.HasLineChanges(file.Added, file.Deleted) {
			unreviewable++
		}
	}
	// The Git summary retains the total when the public file list is capped.
	var summary struct {
		Added     int  `json:"added_count"`
		Modified  int  `json:"modified_count"`
		Deleted   int  `json:"deleted_count"`
		Truncated bool `json:"truncated"`
	}
	total := len(view.Files)
	truncated := view.Truncated
	if json.Unmarshal(view.Summary, &summary) == nil {
		total = max(total, summary.Added+summary.Modified+summary.Deleted)
		truncated = truncated || summary.Truncated || total > len(view.Files)
	}
	coverage := ports.NewDiffReviewCoverage(total, unreviewable+(total-len(view.Files)), truncated, "")
	return &coverage
}

// InputList projects material pagination.
func (p *Projector) InputList(view ports.InputListView) map[string]any {
	items := make([]map[string]any, 0, len(view.Items))
	for _, r := range view.Items {
		row := map[string]any{
			"id":        r.ID,
			"revision":  int64(r.Revision),
			"actor":     string(r.Actor),
			"origin":    string(r.Origin),
			"text":      r.Text,
			"digest":    string(r.Digest),
			"timestamp": r.At.Unix(),
		}
		if len(r.Materials) > 0 {
			materials := make([]map[string]any, 0, len(r.Materials))
			for _, reference := range r.Materials {
				item := map[string]any{}
				if reference.Path != nil {
					item["path"] = *reference.Path
				}
				if reference.Commit != nil {
					item["commit"] = *reference.Commit
				}
				materials = append(materials, item)
			}
			row["materials"] = materials
		}
		if r.Withdraws != "" {
			row["withdraw_input_id"] = r.Withdraws
		}
		if r.Supersedes != "" {
			row["supersedes_input_id"] = r.Supersedes
		}
		if r.SourceRef != nil {
			row["source_ref"] = r.SourceRef
		}
		if r.Repair != nil {
			row["repair_source"] = r.Repair
		}
		items = append(items, row)
	}
	out := map[string]any{
		"task_id":         string(view.TaskID),
		"stored_revision": int64(view.StoredRevision),
		"inputs":          items,
	}
	if view.NextCursor != nil {
		out["next_cursor"] = *view.NextCursor
	}
	if view.HasMore {
		out["has_more"] = true
	}
	return out
}

// Reviews forwards section-specific items with paging metadata.
func (p *Projector) Reviews(page ports.ReviewPage) map[string]any {
	return map[string]any{
		"section":     string(page.Section),
		"items":       page.Items,
		"next_cursor": page.NextCursor,
		"has_more":    page.HasMore,
	}
}

func ReviewDetails(page ports.ReviewPage, req ports.ReviewsRequest, id ports.TaskID) map[string]any {
	items := page.Items
	if items == nil {
		items = []ports.JSONDocument{}
	}
	doc := map[string]any{"task_id": id, "section": page.Section, "items": items, "total": page.Total, "next_cursor": page.NextCursor}
	if checks := reportedCoverage(page, req); len(checks) != 0 {
		doc["reported_coverage"] = checks
	}
	switch {
	case page.Section == ports.ReviewLegacy || req.ReviewID != nil:
		doc["review_id"] = req.ReviewID
	case req.GroupID != nil:
		doc["group_id"], doc["member_id"] = req.GroupID, req.MemberID
	}
	meta := publicObject(page.Metadata)
	for _, key := range []string{"run_id", "product_id", "verdict", "summary", "assessments"} {
		if raw, ok := meta[key]; ok {
			doc[key] = raw
		}
	}
	return doc
}

// Evidence projects the authorized section using the historical top-level keys.
func (p *Projector) Evidence(view ports.EvidenceView) map[string]any {
	out := map[string]any{"task_id": view.Target.ID}
	if view.Target.ParentID != nil {
		out["parent_task_id"], out["child_key"] = *view.Target.ParentID, view.Target.ChildName
	}
	if view.Section == ports.EvidenceTrace && view.Timeline != nil {
		for key, value := range timelineFields(*view.Timeline) {
			out[key] = value
		}
		return out
	}
	var keys []string
	switch view.Section {
	case ports.EvidenceMergePreview:
		keys = []string{"merge_preview", "scope_comparisons", "members"}
	case ports.EvidenceStallDiagnosis:
		keys = []string{"stall_diagnosis", "takeover_brief", "takeover_text", "exportable", "members"}
	case ports.EvidenceChecks:
		keys = []string{"check_id", "state", "run_id", "attempt", "generation", "execution_class",
			"source_instance", "dispatch_event_id", "product_id", "input_revision", "input_sha256", "result"}
	case ports.EvidenceRuntime:
		keys = []string{"usage", "incidents", "incidents_truncated", "unobserved_tasks"}
	case ports.EvidenceUsage:
		keys = []string{"samples", "next_cursor", "usage"}
	case ports.EvidenceIncidents:
		keys = []string{"incidents", "next_cursor"}
	case ports.EvidenceDelivery:
		keys = []string{"run", "disposition", "delivery_reminders", "source_instance", "trace_source_instance", "offline", "observed_at"}
	case ports.EvidenceContext:
		keys = []string{"generation", "run_id", "limit_bytes", "attempts", "rejections", "delivery_stages"}
	case ports.EvidenceRunEval:
		keys = []string{"generation", "run_id", "timing", "first_pass", "rework", "usage", "notifications"}
	case ports.EvidenceAttribution:
		keys = []string{"run_id", "generation", "viewer_role", "request_submission", "resource_authorization", "model_and_compute", "cost_attribution", "product_and_acceptance"}
	case ports.EvidenceRunUsage:
		keys = []string{"runs", "next_cursor"}
	case ports.EvidenceTimeline:
		keys = []string{"events", "next_cursor", "has_more"}
	case ports.EvidenceTrace:
		keys = []string{"events", "next_cursor", "execution_evidence"}
	case ports.EvidenceReviews:
		keys = []string{"section", "items", "next_cursor", "has_more"}
	case ports.EvidenceManifest:
		keys = []string{"repo", "role", "backend", "status", "reason", "generation", "run_id",
			"parent_status", "stop_requested", "execution", "execution_policy", "execution_deadline",
			"input_sha256", "manifest", "registered_receipt", "children", "final_acceptance", "runtime_evidence"}
	case ports.EvidenceSpec:
		if view.Target.ParentID == nil {
			out["section"] = string(view.Section)
			if len(view.Document) != 0 {
				out["document"] = view.Document
			}
			return out
		}
		keys = []string{"spec_sha256", "spec"}
	case ports.EvidenceHistory:
		keys = []string{"items", "next_cursor"}
	case ports.EvidenceVersionDiff:
		keys = []string{"before_tree", "after_tree", "run_id", "generation", "changes"}
	case ports.EvidenceAttempts:
		keys = []string{"items", "next_cursor"}
	case ports.EvidenceDiff:
		keys = []string{"base", "branch", "worktree_state", "summary", "files", "patch", "truncated", "patch_bytes", "attempt_diff", "review_coverage"}
	case ports.EvidenceExecution:
		keys = []string{"run_id", "execution_policy", "execution_deadline", "inputs", "handoff"}
	default:
		out["section"] = string(view.Section)
		if len(view.Document) != 0 {
			out["document"] = view.Document
		}
		return out
	}
	section := publicObject(view.Document)
	if view.Section == ports.EvidenceExecution {
		var run ports.RunID
		if json.Unmarshal(section["run_id"], &run) == nil {
			if environment := publicRunEnvironment(run, view.Environment); environment != nil {
				out["execution_environment"] = environment
			}
		}
	}
	for _, key := range keys {
		if raw, ok := section[key]; ok {
			if key == "incidents" && view.Target.Kind != ports.ParentTask {
				out[key] = publicIncidentRows(raw, view.Target.ID)
			} else {
				out[key] = raw
			}
		}
	}
	return out
}

func publicIncidentRows(raw json.RawMessage, task ports.TaskID) any {
	var rows []map[string]json.RawMessage
	if json.Unmarshal(raw, &rows) != nil || rows == nil {
		return nil
	}
	id, _ := json.Marshal(task)
	out := make([]map[string]json.RawMessage, 0, len(rows))
	for _, row := range rows {
		if row == nil {
			continue
		}
		item := map[string]json.RawMessage{"task_id": id}
		for _, key := range []string{"cursor", "latest_event", "first_seen", "last_seen", "occurrences",
			"fingerprint", "provider", "category", "phase", "origin", "code"} {
			if v := row[key]; v != nil {
				item[key] = v
			}
		}
		out = append(out, item)
	}
	return out
}

// Binding projects agent binding discovery.
func (p *Projector) Binding(b ports.AgentBinding) map[string]any {
	out := map[string]any{
		"task_id": string(b.TaskID),
		"worker": map[string]any{
			"kind":      string(b.Worker.Kind),
			"transport": string(b.Worker.Transport),
		},
		"origin": map[string]any{"kind": b.Origin.Kind},
	}
	if b.Worker.Model != nil {
		out["worker"].(map[string]any)["model"] = *b.Worker.Model
	}
	if b.Reviewer != nil {
		agent := b.Reviewer.Agent
		selection := map[string]any{"kind": agent.Kind}
		if agent.Effort != nil {
			selection["effort"] = *agent.Effort
		}
		if agent.Model != nil {
			selection["model"] = *agent.Model
		}
		out["reviewer"] = map[string]any{"kind": string(agent.Kind), "agent": selection}
	}
	return out
}

// Submission exposes the public identifiers used by status and evidence calls.
type SubmissionView struct {
	ports.SubmissionReceipt
	TaskID   ports.TaskID  `json:"task_id"`
	Run      *ports.RunID  `json:"run_id,omitempty"`
	Status   string        `json:"status,omitempty"`
	After    ports.TaskID  `json:"after_task_id,omitempty"`
	Sequence ports.EventID `json:"sequence,omitempty"`
}

func Submission(receipt ports.SubmissionReceipt) SubmissionView {
	var pending struct {
		Dispatch string        `json:"dispatch"`
		After    ports.TaskID  `json:"after_task_id"`
		Sequence ports.EventID `json:"sequence"`
	}
	var status string
	if json.Unmarshal(receipt.Detail, &pending) == nil && pending.Dispatch == "queued" && pending.After != "" {
		status = "queued"
	}
	return SubmissionView{SubmissionReceipt: receipt, TaskID: receipt.Task.ID, Run: receipt.RunID, Status: status, After: pending.After, Sequence: pending.Sequence}
}

// HostCheckTraceDetail keeps command and output material at the receipt
// authority. Trace identifies the execution and publishes its outcomes.
func HostCheckTraceDetail(event ports.Event) ports.JSONDocument {
	switch event.Kind {
	case "host_check_handoff_opened":
		var plan ports.HostCheckPlan
		if json.Unmarshal(event.Detail, &plan) != nil {
			return nil
		}
		criteria := []string{}
		for _, command := range plan.Commands {
			if len(criteria) == 0 || criteria[len(criteria)-1] != command.Criterion {
				criteria = append(criteria, command.Criterion)
			}
		}
		result, _ := json.Marshal(map[string]any{"executor": plan.Execute.Executor, "worker_probe": plan.WorkerProbe,
			"host_probe": plan.HostProbe, "input_revision": plan.InputRevision, "criteria": criteria, "candidate": plan.Candidate})
		return result
	case "host_check_handoff_received":
		var saved struct {
			Open    ports.EventID          `json:"open_event_id"`
			Receipt ports.HostCheckReceipt `json:"value"`
		}
		if json.Unmarshal(event.Detail, &saved) != nil {
			return nil
		}
		type outcome struct {
			Result   ports.HostCheckResult `json:"result"`
			Code     ports.ErrorCode       `json:"code,omitempty"`
			ExitCode *int                  `json:"exit_code,omitempty"`
		}
		results := make([]outcome, 0, len(saved.Receipt.Report.Commands))
		for _, command := range saved.Receipt.Report.Commands {
			results = append(results, outcome{command.Result, command.Code, command.ExitCode})
		}
		result, _ := json.Marshal(map[string]any{"open_event_id": saved.Open, "receipt_sha256": saved.Receipt.Digest,
			"executor": saved.Receipt.Executor, "started_at": saved.Receipt.Report.StartedAt,
			"finished_at": saved.Receipt.Report.FinishedAt, "commands": results})
		return result
	default:
		return nil
	}
}
