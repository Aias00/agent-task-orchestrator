package presentation

import (
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

// ParentSnapshot projects parent/final collaboration receipts with shared progress binding.
func (p *Projector) ParentSnapshot(snap *ports.ParentSnapshot) map[string]any {
	return p.parentSnapshot(snap, false)
}

func (p *Projector) parentSnapshot(snap *ports.ParentSnapshot, hideAnswers bool) map[string]any {
	if snap == nil {
		return nil
	}
	children := make([]map[string]any, 0, len(snap.Children))
	members := make([]MemberRuntimeEvidence, 0, len(snap.Children)+1)
	for _, c := range snap.Children {
		child, runtime := childSnapshot(p, snap, c, hideAnswers)
		children = append(children, child)
		members = append(members, runtime)
	}
	final, runtime := childSnapshot(p, snap, snap.Final, hideAnswers)
	runtime.Final = true
	members = append(members, runtime)
	out := map[string]any{
		"task_id": string(snap.Task.ID), "repo": snap.Task.Repository.Alias,
		"status": string(snap.Status), "stop_requested": snap.Stop, "control_epoch": snap.Epoch,
		"updated_at": publicTime(&snap.Updated), "graph_revision": len(snap.Graph), "children": children, "final_acceptance": final,
		"runtime_evidence": ParentRuntimeEvidence(snap.Task.ID, members),
		"execution_policy": ports.ObserverOnly, "execution_deadline": nil,
	}
	if snap.Activity != nil {
		out["activity"] = snap.Activity
	}
	applyPublicIdentity(out, snap.Task)
	if snap.Definition.Integration != nil {
		out["integration_node_id"], out["backend"] = *snap.Definition.Integration, "cluster"
	}
	if snap.Definition.FinalExecution != nil {
		out["final_node_id"], out["backend"] = *snap.Definition.FinalExecution, "cluster"
	}
	return out
}

func childSnapshot(p *Projector, parent *ports.ParentSnapshot, c ports.ChildSnapshot, hideAnswers bool) (map[string]any, MemberRuntimeEvidence) {
	binding := c.Task
	binding.ParentID, binding.Generation = &parent.Task.ID, &c.Generation
	view := ports.StatusView{
		Task:      ports.TaskSummary{Task: binding, State: ports.TaskState(c.State), Updated: parent.Updated},
		Execution: ports.ExecutionView{Source: "parent_checkpoint", Inputs: c.Input, Policy: ports.ObserverOnly},
	}
	runtime := MemberRuntimeEvidence{Task: binding.ID}
	if observed := c.Observation; observed != nil && observed.Task.Task.ID == binding.ID &&
		sameGeneration(observed.Task.Task.Generation, binding.Generation) &&
		observed.Run != nil && c.RunID != nil && observed.Run.Binding.RunID == *c.RunID {
		view.Run, view.Checks, view.Criteria, view.Review = observed.Run, observed.Checks, observed.Criteria, observed.Review
		view.CheckFiles = observed.CheckFiles
		view.Execution = observed.Execution
		view.Document = observed.Document
		runtime.Document = publicObject(observed.Document)["runtime_evidence"]
	}
	view.AcceptanceOccurrence = task.PendingMemberDecision(parent.Stop, c)
	out := p.status(view, hideAnswers)
	out["run_id"], out["parent_status"] = nullableRunID(c.RunID), parent.Status
	out["stop_requested"] = parent.Stop
	if cleanup := descendantCleanup(c); cleanup != nil {
		out["descendant_cleanup"] = cleanup
	}
	if repair := c.ConflictRepair; repair != nil {
		out["conflict_repair"] = repair
		if repair.Reason == "REPAIR_CLEANUP_UNVERIFIED" {
			out["next_step"] = "Inspect the unverified repair process before resolving the conflict."
		} else if repair.State == "running" || repair.State == "ready" {
			out["next_step"] = "The host is processing this conflict."
		}
	}
	return out, runtime
}

func descendantCleanup(c ports.ChildSnapshot) *ports.DescendantCleanup {
	var fields struct {
		Cleanup *ports.DescendantCleanup `json:"descendant_cleanup"`
	}
	if c.RunID == nil || json.Unmarshal(c.Document, &fields) != nil || fields.Cleanup == nil ||
		fields.Cleanup.Run != *c.RunID || fields.Cleanup.Generation != c.Generation {
		return nil
	}
	return fields.Cleanup
}

// ReceiptDetail projects one authorized receipt binding.
func ReceiptDetail(view ports.ReceiptsView) map[string]any {
	return map[string]any{"parent_id": view.ParentID, "consumer": view.Consumer, "receipt": view.Detail}
}

// ReceiptsPage projects parent collaboration cursors.
func (p *Projector) ReceiptsPage(view ports.ReceiptsView) map[string]any {
	items := make([]map[string]any, 0, len(view.Receipts))
	for _, r := range view.Receipts {
		row := map[string]any{
			"receipt_id": r.ID,
			"kind":       r.Kind,
			"cursor":     r.Cursor,
			"generation": int64(r.Generation),
			"at":         r.At.Unix(),
		}
		if r.ChildID != nil {
			row["child_task_id"] = string(*r.ChildID)
		}
		items = append(items, row)
	}
	out := map[string]any{
		"parent_id": string(view.ParentID),
		"consumer":  view.Consumer,
		"receipts":  items,
	}
	if view.HasMore {
		out["next_cursor"] = view.NextCursor
	}
	if view.HasMore {
		out["has_more"] = true
	}
	return out
}
