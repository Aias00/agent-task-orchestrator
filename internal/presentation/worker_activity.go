package presentation

import (
	"encoding/json"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/task"
)

// Recheck the optional activity fields in status documents returned by nodes.
func publicWatchdogWorkerActivity(raw json.RawMessage, run *ports.RunRecord) json.RawMessage {
	watchdog := publicObject(raw)
	observation := publicObject(watchdog["observation"])
	activity := observation["worker_activity"]
	if activity == nil {
		return raw
	}
	delete(observation, "worker_activity")
	var sampled float64
	if run != nil && json.Unmarshal(observation["sampled_at"], &sampled) == nil && sampled > 0 {
		at := record.Time(sampled).Add(time.Microsecond) // The wire timestamp is fractional Unix time.
		if safe := publicWorkerActivity(activity, run.Binding.RunID, at); safe != nil {
			observation["worker_activity"], _ = json.Marshal(safe)
		}
	}
	watchdog["observation"], _ = json.Marshal(observation)
	out, _ := json.Marshal(watchdog)
	return out
}

func publicWorkerActivity(raw json.RawMessage, run ports.RunID, at time.Time) *ports.WorkerActivitySummary {
	var a ports.WorkerActivitySummary
	if len(raw) > 3072 || json.Unmarshal(raw, &a) != nil || a.Run != run || run == "" || a.Attempt < 0 ||
		!slices.Contains([]string{"unavailable", "partial", "open", "complete"}, a.Coverage) ||
		!validWorkerActivityState(a) {
		return nil
	}
	for _, evidence := range []*ports.WorkerActivityEvidence{a.Recent, a.Waiting} {
		if evidence == nil {
			continue
		}
		if evidence.At.IsZero() || evidence.At.After(at) || !evidence.Fact.Valid() ||
			evidence.Fact.Call == "" || evidence.Fact.Dispatch >= evidence.Event || evidence.Fact.Attempt != a.Attempt {
			return nil
		}
	}
	if a.Pending != nil && (*a.Pending < 0 || *a.Pending >= ports.WorkerProtocolActivityLimit || a.Coverage != "open") {
		return nil
	}
	if a.Waiting != nil && (a.State != "waiting_tool" || a.Pending == nil || *a.Pending == 0 || a.Recent == nil ||
		a.Waiting.Event > a.Recent.Event || a.Waiting.Fact.Stream != a.Recent.Fact.Stream ||
		a.Waiting.Fact.Dispatch != a.Recent.Fact.Dispatch ||
		(a.Waiting.Fact.Phase != "started" && a.Waiting.Fact.Phase != "waiting")) {
		return nil
	}
	return &a
}

// workerActivityFields projects a validated summary for the strict status encoder.
func workerActivityFields(a *ports.WorkerActivitySummary) map[string]any {
	out := map[string]any{
		"run_id": a.Run, "state": a.State, "coverage": a.Coverage, "basis": a.Basis, "next_step": a.Next,
	}
	if a.Attempt != 0 {
		out["attempt"] = a.Attempt
	}
	if a.WaitFor != "" {
		out["waiting_for"] = a.WaitFor
	}
	if a.Pending != nil {
		out["pending_tools"] = *a.Pending
	}
	if a.Reason != "" {
		out["reason"] = a.Reason
	}
	if a.Recent != nil {
		out["recent"] = workerActivityEvidenceFields(a.Recent)
	}
	if a.Waiting != nil {
		out["waiting"] = workerActivityEvidenceFields(a.Waiting)
	}
	return out
}

func workerActivityEvidenceFields(e *ports.WorkerActivityEvidence) map[string]any {
	a := e.Fact
	fact := map[string]any{
		"attempt": a.Attempt, "dispatch_id": a.Dispatch, "sequence": a.Sequence, "transport": a.Transport,
		"stream": a.Stream, "phase": a.Phase, "tool": a.Tool, "call": a.Call,
	}
	if len(a.Children) != 0 {
		fact["native_children"] = a.Children
	}
	return map[string]any{"event_id": e.Event, "at": e.At.Format(time.RFC3339Nano), "fact": fact}
}

func validWorkerActivityState(a ports.WorkerActivitySummary) bool {
	if a.State != "blocked" && a.Reason != "" ||
		a.State != "waiting_human" && a.State != "waiting_tool" && a.WaitFor != "" {
		return false
	}
	switch a.State {
	case "active":
		return (a.Basis == "provider_item" || a.Basis == "worker_output") && a.Next == "observe"
	case "live_quiet":
		return a.Basis == "worker_process" && a.Next == "observe"
	case "waiting_tool":
		return a.Basis == "provider_item" && a.Next == "inspect_trace" && a.WaitFor == "provider_tool" && a.Waiting != nil
	case "waiting_human":
		return a.Basis == "run_settlement" && a.Next == "answer_task_question" && a.WaitFor == "task_question"
	case "blocked":
		return a.Basis == "run_settlement" && (a.Reason == "task_blocked" && a.Next == "inspect_status" ||
			task.WorkerBlockNotice(a.Reason, a.Next) != "")
	case "exited":
		return (a.Basis == "process_exit" || a.Basis == "run_settlement" || a.Basis == "worker_finished") && a.Next == "inspect_status"
	case "unknown":
		return slices.Contains([]string{"insufficient_evidence", "activity_gap", "tool_end_unobserved"}, a.Basis) && a.Next == "inspect_trace"
	default:
		return false
	}
}
