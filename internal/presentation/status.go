package presentation

import (
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
)

// Status projects an authorized StatusView into the shared CLI/REST/MCP document.
func (p *Projector) Status(view ports.StatusView) map[string]any {
	facts := factsFromView(view)
	explanation := task.Explain(facts)
	meta := p.progressMetaFromView(view)
	doc := map[string]any{
		"task_id":     string(view.Task.Task.ID),
		"repo":        view.Task.Task.Repository.Alias,
		"status":      legacyStatus(view, meta.LegacyAdvisory),
		"reason":      nullableBlocker(view.Task.Blocker),
		"updated_at":  view.Task.Updated.Unix(),
		"progress":    p.Progress(explanation, meta),
		"explanation": explanationLegacy(explanation),
	}
	if view.Execution.Policy != "" {
		doc["execution_policy"] = view.Execution.Policy
	}
	if view.Run != nil {
		doc["active_run"] = map[string]any{
			"run_id":  string(view.Run.Binding.RunID),
			"state":   string(view.Run.State),
			"attempt": int64(view.Run.Binding.Attempt),
		}
	}
	if view.Run != nil {
		doc["execution_evidence"] = ExecutionEvidence(view.Run.Binding.RunID, view.Execution.Inputs, view.Execution.Handoff)
	}
	if len(view.Checks) > 0 {
		doc["checks"] = checkSummaries(view.Checks)
	}
	if len(view.Criteria) > 0 {
		doc["criterion_evidence"] = p.VerificationRows(view.Criteria)
		doc["verification_plan"] = p.VerificationPlan(view.Criteria)
	}
	if view.Review != nil {
		doc["review_receipt"] = reviewSummary(view.Review)
	}
	if view.Parent != nil {
		doc["parent"] = p.ParentSnapshot(view.Parent)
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
	var watched struct {
		Watchdog json.RawMessage `json:"watchdog"`
	}
	if json.Unmarshal(view.Document, &watched) == nil && len(watched.Watchdog) > 0 {
		doc["watchdog"] = watched.Watchdog
	}
	mergeLegacyDocument(doc, view.Document)
	return doc
}

func factsFromView(view ports.StatusView) task.StatusFacts {
	f := task.StatusFacts{
		Task:         view.Task,
		Dependencies: view.Execution.Explanation.Dependencies,
		BlockedBy:    blockedByFromDocument(view.Document),
		Inputs:       view.Execution.Inputs,
		Criteria:     view.Criteria,
		Source:       view.Execution.Source,
		ObservedAt:   view.Execution.At,
	}
	if view.Run != nil {
		rid := view.Run.Binding.RunID
		f.RunID = &rid
		f.Stop = view.Run.Stop
		f.HasExecution = view.Run.State == ports.RunRunning || view.Run.State == ports.RunLaunching
		if view.Run.Reason != nil {
			code := *view.Run.Reason
			f.Task.Blocker = &code
		}
	}
	f.Current = view.Execution.Current
	f.ReportedState = view.Execution.Explanation.State
	if view.Execution.Explanation.State == "" {
		f.ReportedState = string(view.Execution.Activity)
	}
	ex := view.Execution.Explanation
	if ex.Phase != "" || ex.Reason != "" {
		f.Dependencies = ex.Dependencies
	}
	return f
}

func (p *Projector) progressMetaFromView(view ports.StatusView) ProgressMeta {
	meta := ProgressMeta{BlockedBy: blockedByFromDocument(view.Document)}
	if snap := stringField(view.Document, "snapshot_ref"); snap != "" {
		meta.SnapshotRef = snap
	} else if view.Task.Task.Generation != nil && view.Task.Task.ControlEpoch != nil {
		meta.SnapshotRef = string(view.Task.Task.ID) + "/g" + itoa64(*view.Task.Task.Generation) + "/e" + itoa64(*view.Task.Task.ControlEpoch)
	}
	meta.WorkChange = stringField(view.Document, "work_change_state")
	meta.ActivitySource = coalesce(view.Execution.Source, p.DefaultSource, "observer")
	meta.ObservedAt = view.Execution.At
	meta.LegacyAdvisory = boolField(view.Document, "legacy_advisory_completion")
	meta.AuthenticationWitness = stringField(view.Document, "authentication_witness")
	return meta
}

func legacyStatus(view ports.StatusView, legacy bool) string {
	status := string(view.Task.State)
	if legacy {
		return "blocked"
	}
	return status
}

func explanationLegacy(e task.StatusExplanation) map[string]any {
	return map[string]any{
		"phase":                e.Phase,
		"reason_code":          e.Reason,
		"responsible":          e.Responsible,
		"reason_category":      e.ReasonCategory,
		"allowed_next_actions": e.ActionNames,
		"execution": map[string]any{
			"state":          e.State,
			"reported_state": e.ReportedState,
			"verified":       e.Verified,
			"stop_requested": e.Stop,
			"run_id":         nullableRunID(e.RunID),
		},
	}
}

func checkSummaries(checks []ports.CheckReceipt) []map[string]any {
	out := make([]map[string]any, 0, len(checks))
	for _, c := range checks {
		out = append(out, map[string]any{
			"criterion_id": c.Criterion,
			"state":        c.State,
			"receipt_id":   c.Proof.ReceiptID,
		})
	}
	return out
}

func reviewSummary(r *ports.ReviewReceipt) map[string]any {
	if r == nil {
		return nil
	}
	out := map[string]any{
		"receipt_id": r.Proof.ReceiptID,
		"product_id": string(r.Binding.Product),
		"run_id":     string(r.Binding.Run.RunID),
	}
	if r.Result.Verdict != nil {
		out["verdict"] = r.Result.Verdict.Verdict
	}
	return out
}

func nullableBlocker(code *ports.ErrorCode) any {
	if code == nil {
		return nil
	}
	return string(*code)
}

func mergeLegacyDocument(dst map[string]any, doc ports.JSONDocument) {
	if len(doc) == 0 {
		return
	}
	var extra map[string]any
	if err := json.Unmarshal(doc, &extra); err != nil {
		return
	}
	for k, v := range extra {
		if _, exists := dst[k]; !exists {
			dst[k] = v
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
	if len(doc) == 0 {
		return nil
	}
	var m map[string]any
	if json.Unmarshal(doc, &m) != nil {
		return nil
	}
	raw, ok := m["blocked_by"].([]any)
	if !ok {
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

func itoa64(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// ExecutionEvidence is the read-scope projection for a previously authorized
// task. Raw handoff facts, origin, repository paths and input bodies are private.
func ExecutionEvidence(run ports.RunID, inputs ports.InputProgress, handoff *ports.Handoff) map[string]any {
	doc := map[string]any{
		"run_id": run, "execution_policy": ports.ObserverOnly, "execution_deadline": nil,
		"inputs": map[string]any{
			"stored_revision": inputs.Stored, "selected_revision": inputs.Selected,
			"prepared_revision": inputs.Prepared, "native_ack_revision": inputs.NativeAck,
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
