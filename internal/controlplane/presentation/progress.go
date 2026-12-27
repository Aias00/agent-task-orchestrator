package presentation

import (
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

// Progress assembles UP-01 progress from a shared status explanation.
func (p *Projector) Progress(explanation task.StatusExplanation, meta ProgressMeta) map[string]any {
	activityState := explanation.State
	if explanation.State == "unknown" {
		activityState = "unknown"
	} else if explanation.State == "active" {
		activityState = "active"
	} else {
		activityState = "quiet"
	}
	source := explanation.Source
	if source == "" {
		source = p.DefaultSource
	}
	var observed any
	if meta.ObservedAt != nil {
		observed = meta.ObservedAt.Unix()
	} else if explanation.At != nil {
		observed = explanation.At.Unix()
	}
	workChange := meta.WorkChange
	if workChange == "" {
		workChange = "unknown"
	}
	next := make([]map[string]any, 0, len(explanation.NextActions))
	for i, hint := range explanation.NextActions {
		name := ""
		if i < len(explanation.ActionNames) {
			name = explanation.ActionNames[i]
		}
		if name == "" {
			name = string(hint.Operation)
		}
		row := map[string]any{
			"operation": name,
			"task_id":   string(hint.Target.TaskID),
			"reason":    hint.Reason,
		}
		if child := hint.Target.ChildTaskID; child != nil {
			row["child_task_id"] = string(*child)
		}
		if meta.SnapshotRef != "" {
			row["binding_ref"] = meta.SnapshotRef
		}
		next = append(next, row)
	}
	out := map[string]any{
		"version":     schemaVersion,
		"phase":       explanation.Phase,
		"reason_code": explanation.Reason,
		"activity": map[string]any{
			"state":       activityState,
			"source":      coalesce(meta.ActivitySource, source),
			"observed_at": observed,
		},
		"work_change":     map[string]any{"state": workChange},
		"next_actions":    next,
		"responsible":     explanation.Responsible,
		"reason_category": explanation.ReasonCategory,
		"execution": map[string]any{
			"state":          explanation.State,
			"reported_state": explanation.ReportedState,
			"run_id":         nullableRunID(explanation.RunID),
			"verified":       explanation.Verified,
			"stop_requested": explanation.Stop,
		},
		"input":                inputProgress(explanation.Inputs),
		"host_checks":          explanation.HostChecks,
		"review":               explanation.Review,
		"manual_acceptance":    explanation.ManualAcceptance,
		"allowed_next_actions": explanation.ActionNames,
	}
	if meta.SnapshotRef != "" {
		out["snapshot_ref"] = meta.SnapshotRef
	}
	if milestones := meta.AcceptanceMilestones; len(milestones) > 0 {
		out["acceptance_milestones"] = milestones
	} else {
		out["acceptance_milestones"] = []any{}
	}
	if len(meta.BlockedBy) > 0 {
		out["blocked_by"] = meta.BlockedBy
	}
	if len(explanation.Dependencies) > 0 {
		out["dependency_details"] = dependencyDetails(explanation.Dependencies)
	}
	evidence := map[string]any{
		"source":      source,
		"recorded_at": explanation.RecordedAt.Unix(),
		"run_id":      nullableRunID(explanation.RunID),
	}
	if explanation.At != nil {
		evidence["at"] = explanation.At.Unix()
	}
	for _, ref := range explanation.Evidence {
		evidence["event_id"] = ref.ID
		evidence["witness_source"] = ref.SourceInstance
		break
	}
	if meta.AuthenticationWitness != "" {
		evidence["witness"] = meta.AuthenticationWitness
	}
	out["evidence"] = evidence
	return out
}

func dependencyDetails(deps []ports.DependencyExplanation) []map[string]any {
	out := make([]map[string]any, 0, len(deps))
	for _, dep := range deps {
		out = append(out, map[string]any{
			"task_id": string(dep.TaskID),
			"state":   dep.State,
			"reason":  dep.Reason,
		})
	}
	return out
}

func inputProgress(p ports.InputProgress) map[string]any {
	out := map[string]any{"stored_revision": int64(p.Stored)}
	if p.Selected != nil {
		out["selected_revision"] = int64(*p.Selected)
	}
	if p.Prepared != nil {
		out["prepared_revision"] = int64(*p.Prepared)
	}
	if p.DeliveryMode != "" {
		out["delivery_mode"] = p.DeliveryMode
	}
	if p.NativeOffered != nil {
		out["native_offered_revision"] = int64(*p.NativeOffered)
	}
	if p.NativeDelivery != "" {
		out["native_delivery_state"] = p.NativeDelivery
	}
	if p.NativeAck != nil {
		out["native_ack_revision"] = int64(*p.NativeAck)
	}
	if p.Consumed != nil {
		out["consumed_revision"] = int64(*p.Consumed)
	}
	if p.Covered != nil {
		out["covered_revision"] = int64(*p.Covered)
	}
	if p.Pending {
		out["pending"] = true
	}
	return out
}

func nullableRunID(id *ports.RunID) any {
	if id == nil {
		return nil
	}
	return string(*id)
}

func coalesce(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
