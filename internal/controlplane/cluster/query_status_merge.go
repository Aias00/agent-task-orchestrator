package cluster

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent/activity"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

// The caller binds the RPC to the frozen node instance. PG owns task status
// and the expected run; the node contributes only matched read evidence.
// Older nodes reject unknown status options. Preserve the full status response
// when only the optional live summary was requested.
func readStatusEvidence(request ports.NodeEvidenceRequest, read func(ports.NodeEvidenceRequest) (ports.NodeEvidence, error)) (ports.NodeEvidence, error) {
	result, err := read(request)
	if err != nil && request.Status.Activity != nil && request.Status.Activity.Limit == 0 {
		fallback := *request.Status
		fallback.Activity = nil
		request.Status = &fallback
		return read(request)
	}
	return result, err
}

func (s Service) mergeNodeStatus(out, observed *ports.StatusView, local ports.TaskID, run ports.RunID, generation *ports.Generation) {
	if observed == nil || observed.Run == nil || observed.Task.Task.ID != local {
		return
	}
	binding := observed.Run.Binding
	if binding.RunID != run || binding.Task.ID != local ||
		!record.Equal(binding.Task.Generation, generation) ||
		!record.Equal(observed.Task.Task.Generation, generation) {
		return
	}
	result := s.boundNodeExecutionResult(out, observed, local, run, generation)
	out.Run = &ports.RunRecord{
		Binding: ports.RunBinding{Task: out.Task.Task, RunID: run, Attempt: binding.Attempt},
		State:   observed.Run.State, Stop: observed.Run.Stop, StartedAt: observed.Run.StartedAt, FinishedAt: observed.Run.FinishedAt,
		Stage: parentactivity.PublicStage(observed.Run.Stage, run),
	}
	if result != nil {
		out.Run.Stage = task.WithExecutionResult(out.Run.Stage, *result)
	}
	if page := observed.Activity; page != nil {
		protected := s.protectedValues()
		page.ProtectText(func(s string) bool {
			return slices.ContainsFunc(protected, func(v string) bool { return v != "" && strings.Contains(s, v) })
		})
		out.Activity = page
	}
	out.Execution.Source = "node_read"
	var reason ports.ErrorCode
	if observed.Task.Blocker != nil {
		reason = *observed.Task.Blocker
	}
	observedDocument := record.Get[record.Object](record.Object{"status": observed.Document}, "status")
	out.Intervention = boundIntervention(record.Get[*ports.InterventionNotice](observedDocument, "intervention_notice"),
		ports.ExecutionBinding{TaskID: out.Task.Task.ID, RunID: &run, Generation: generation},
		local, out.Task.State, reason)
	out.Execution.At = observed.Execution.At
	inputs := observed.Execution.Inputs
	if out.Execution.Inputs.Stored > inputs.Stored {
		inputs.Stored = out.Execution.Inputs.Stored
		inputs.Pending = inputs.Covered == nil || *inputs.Covered < inputs.Stored
	}
	out.Execution.Inputs = inputs
	out.Execution.Environment = observed.Execution.Environment
	if check := observed.Execution.HostCheck; check != nil && check.Open.TaskID == local && record.Equal(check.Open.RunID, &run) {
		copy := *check
		copy.Open.TaskID = out.Task.Task.ID
		out.Execution.HostCheck = &copy
	}
	out.HostCheckHandoff = boundHostCheckGuidance(observed.HostCheckHandoff, &run)
	if g := out.HostCheckHandoff; g != nil && (out.Task.State == "waiting_input" || out.Task.State == "completed" || out.Task.State == "passed" || out.Run.Stop) {
		g.Phase, g.Owner, g.Next, g.Assignee, g.LeaseUntil, g.Missing = "", "", "", nil, nil, nil
	}
	if observed.Execution.Verification != nil {
		out.Execution.Verification = observed.Execution.Verification
	}
	if progress := observed.Execution.CheckProgress; progress != nil {
		bind := func(check *ports.CheckExecution) *ports.CheckExecution {
			if check == nil || check.Task != local || check.Run != run || !record.Equal(check.Generation, generation) {
				return nil
			}
			copy := *check
			copy.Task = out.Task.Task.ID
			return &copy
		}
		current, settled := bind(progress.Current), bind(progress.LastSettled)
		if current != nil || settled != nil {
			out.Execution.CheckProgress = &ports.CheckProgress{Current: current, LastSettled: settled}
		}
	}
	if coverage := observed.Execution.InputCoverage; coverage != nil && coverage.Run == run &&
		record.Equal(coverage.Generation, generation) {
		out.Execution.InputCoverage = coverage
	}
	if proof := observed.Execution.Handoff; proof != nil &&
		proof.Binding.RunID == run && proof.Binding.Task.ID == local &&
		proof.Binding.Attempt == binding.Attempt && record.Equal(proof.Binding.Task.Generation, generation) {
		out.Execution.Handoff = &ports.Handoff{
			Version: proof.Version, Status: proof.Status, Binding: out.Run.Binding,
			Inputs: ports.InputSnapshot{Revision: proof.Inputs.Revision},
		}
		if proof.Dispatch != nil && proof.Dispatch.TaskID == local && record.Equal(proof.Dispatch.RunID, &run) {
			out.Execution.Handoff.Dispatch = &ports.EventRef{ID: proof.Dispatch.ID}
		}
	}
	fields := record.Get[record.Object](record.Object{"status": out.Document}, "status")
	if fields == nil {
		fields = make(record.Object)
	}
	// Replace the entire question set, including a confirmed empty set.
	delete(fields, "pending")
	_ = fields.Set("pending_current", false)
	var pending []record.Object
	if observed.Execution.Current && observed.Task.State == out.Task.State && !observed.Run.Stop &&
		sameObservationNode(out.Task.Task.Node, observed.Task.Task.Node) &&
		sameObservationNode(out.Task.Task.Node, binding.Task.Node) {
		// Settlement retains the last review stage even after the decision
		// closes. Only carry the known blocker from this bound run.
		if reason == "" && observed.Run.Reason != nil {
			reason = *observed.Run.Reason
		}
		if reason == "" && record.Get[string](observedDocument, "reason") == "REVIEW_CHANGES_REQUESTED" {
			reason = "REVIEW_CHANGES_REQUESTED"
		}
		if out.Task.State == "blocked" && out.Task.Blocker == nil && observed.Run.State == ports.RunSettled &&
			reason == "REVIEW_CHANGES_REQUESTED" {
			out.Task.Blocker = &reason
		}
		pending = publicPending(observedDocument, local, out.Task.Task.ID, run, generation)
		if pending != nil {
			_ = fields.Set("pending", pending)
			_ = fields.Set("pending_current", true)
		}
	}
	currentBudget := slices.ContainsFunc(pending, func(row record.Object) bool {
		return record.Get[string](row, "kind") == ports.ReviewBudgetQuestion &&
			record.Get[string](row, "reason") == "REVIEW_CHANGES_REQUESTED"
	})
	// A matched read replaces optional product and blocker evidence as a unit.
	for _, key := range []string{"worker_blocker", "host_finalization", "next_step", "product"} {
		delete(fields, key)
	}
	for _, key := range []string{"runtime_evidence", "run_history", "execution_uncertainty", "repeated_worker_timeout", "product", "watchdog",
		"host_finalization", "next_step", "reviewer_configured", "review", "review_panel", "stop_requested", "worker_blocker"} {
		if key == "next_step" && (len(pending) == 0 && out.Task.State == "waiting_input" ||
			!currentBudget && reason == "REVIEW_CHANGES_REQUESTED") {
			continue
		}
		if raw := observedDocument[key]; len(raw) != 0 {
			fields[key] = publicDocument(raw)
		}
	}
	out.Document, _ = contract.Encode(fields)
	out.Checks, out.Review = observed.Checks, observed.Review
	out.NodeAcceptanceSuggestions = make(map[string]ports.AcceptanceSource)
	for criterion, suggestion := range observed.NodeAcceptanceSuggestions {
		if suggestion.Task == local && suggestion.Run == run {
			out.NodeAcceptanceSuggestions[criterion] = suggestion
		}
	}
	if q := observed.Quota; q != nil && q.Run == run && q.Authorization == "ineligible" {
		out.Quota = q
	}
	if len(observed.Criteria) > 0 {
		out.Criteria = observed.Criteria
	}
}

// The parent can carry just a frozen node name. Its fence and RPC
// placement check the instance before this merge.
func sameObservationNode(expected, observed *ports.NodeBinding) bool {
	return expected == nil || observed == nil || expected.Node == observed.Node &&
		(expected.Instance == "" || expected.Instance == observed.Instance) &&
		(expected.Cluster == "" || expected.Cluster == observed.Cluster)
}

// Validate the node's original occurrence before translating the task ID.
// The decision ID remains opaque and is checked by the mutation authority.
func publicPending(fields record.Object, local, public ports.TaskID, run ports.RunID, generation *ports.Generation) []record.Object {
	if _, present := fields["pending_current"]; present && !record.Get[bool](fields, "pending_current") {
		return nil
	}
	rows := record.Get[[]record.Object](fields, "pending")
	for _, row := range rows {
		id := record.Get[ports.RequestID](row, "request_id")
		if record.Get[ports.TaskID](row, "task_id") != local || !contract.ValidID(string(id), "request") {
			return nil
		}
		if raw := row["occurrence"]; len(raw) > 0 {
			occurrence := task.PublicActionOccurrence(record.Get[*ports.DecisionOccurrence](row, "occurrence"), local, public)
			if occurrence == nil || occurrence.Kind != ports.CommandAnswer || occurrence.QuestionID != id ||
				!record.Equal(occurrence.RunID, &run) || !record.Equal(occurrence.Generation, generation) {
				return nil
			}
			_ = row.Set("occurrence", occurrence)
		} else if record.Get[string](row, "kind") == ports.ReviewBudgetQuestion {
			return nil
		}
		_ = row.Set("task_id", public)
		for key := range row {
			switch key {
			case "task_id", "request_id", "kind", "reason", "question", "created_at", "continuation", "clarification", "occurrence":
			default:
				delete(row, key)
			}
		}
	}
	return rows
}

func boundNodeRecovery(observed *ports.StatusView, id ports.TaskID, run ports.RunID, generation *ports.Generation) map[string]any {
	if observed == nil || observed.Run == nil || observed.Task.Task.ID != id || observed.Run.Binding.RunID != run ||
		observed.Run.Binding.Task.ID != id || !record.Equal(observed.Run.Binding.Task.Generation, generation) {
		return nil
	}
	status := record.Get[record.Object](record.Object{"status": observed.Document}, "status")
	recovery := record.Get[record.Object](status, "recovery")
	token := record.Get[ports.SHA256](recovery, "recovery_token")
	if record.Get[ports.RunID](recovery, "run_id") != run || !contract.ValidSHA(token) {
		return nil
	}
	return map[string]any{"run_id": run, "recovery_token": token,
		"worker_event_id": record.Get[*ports.EventID](recovery, "worker_event_id"),
		"input_ids":       record.Get[[]string](recovery, "input_ids")}
}

func mergeNodeRecovery(out, observed *ports.StatusView, id ports.TaskID, run ports.RunID, generation *ports.Generation) {
	if out.Run == nil || out.Run.Binding.RunID != run {
		return
	}
	recovery := boundNodeRecovery(observed, id, run, generation)
	if recovery == nil {
		return
	}
	status := record.Get[record.Object](record.Object{"status": out.Document}, "status")
	if status == nil {
		status = record.Object{}
	}
	_ = status.Set("recovery", recovery)
	out.Document, _ = contract.Encode(status)
}

// PG supplies the public/local mapping, instance, generation and product.
// Remote raw stage is never merged: the presentation whitelist rebuilds it.
func (s Service) boundNodeExecutionResult(out, observed *ports.StatusView, local ports.TaskID, run ports.RunID, generation *ports.Generation) *ports.ExecutionResult {
	b := out.Task.Task
	if b.Node == nil || b.Node.Instance == "" || (b.LocalTaskID == nil && b.ID != local || b.LocalTaskID != nil && *b.LocalTaskID != local) || !record.Equal(b.Generation, generation) {
		return nil
	}
	if observed.Run == nil || observed.Run.Binding.RunID != run || observed.Run.Binding.Task.ID != local || observed.Task.Task.ID != local || !record.Equal(observed.Task.Task.Generation, generation) || !record.Equal(observed.Run.Binding.Task.Generation, generation) {
		return nil
	}
	if !record.Equal(observed.Task.Task.Node, b.Node) || observed.Run.Binding.Task.Node != nil && !record.Equal(observed.Run.Binding.Task.Node, b.Node) {
		return nil
	}
	// Older SQLite rows omit run.Node. The matched response task and PG
	// placement supply identity; never derive it from execution_result.
	bound := *observed
	runCopy := *observed.Run
	runCopy.Binding.Task.Node = b.Node
	bound.Run = &runCopy
	result := task.PublicExecutionResult(bound)
	if result == nil || observed.Run.Binding.Attempt != 0 && observed.Run.Binding.Attempt != result.Attempt || result.NodeInstance != b.Node.Instance || !record.Equal(result.Generation, generation) {
		return nil
	}
	observedFields := record.Get[record.Object](record.Object{"doc": observed.Document}, "doc")
	observedProduct := record.Get[record.Object](observedFields, "product")
	if record.Get[ports.ProductID](observedProduct, "product_id") != result.ProductID || record.Get[ports.RunID](observedProduct, "run_id") != run {
		return nil
	}
	fields := record.Get[record.Object](record.Object{"doc": out.Document}, "doc")
	product := record.Get[record.Object](fields, "product")
	if raw := product["product_id"]; len(raw) > 0 && record.Get[ports.ProductID](product, "product_id") != result.ProductID {
		return nil
	}
	if raw := product["run_id"]; len(raw) > 0 && record.Get[ports.RunID](product, "run_id") != run {
		return nil
	}
	if out.Run != nil && (out.Run.Binding.RunID != run || out.Run.Binding.Attempt != 0 && out.Run.Binding.Attempt != result.Attempt) {
		return nil
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return nil
	}
	for _, value := range s.protectedValues() {
		encoded, _ := json.Marshal(value)
		if value != "" && (bytes.Contains(raw, []byte(value)) || len(encoded) > 2 && bytes.Contains(raw, encoded[1:len(encoded)-1])) {
			return nil
		}
	}
	result.TaskID = b.ID
	return result
}
