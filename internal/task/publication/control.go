package publication

import "github.com/Aias00/agent-task-orchestrator/internal/ports"

type StopRequest struct {
	ID          RequestID
	ExpectedRun ports.RunID
}

type StopRecord struct {
	StopRequest
	Proof Quality
	Row   Cursor
	Busy  bool
}

type StopAction string

const (
	StopDenied       StopAction = "deny_stop"
	StopRetrySameKey StopAction = "busy_retry_same_key"
	StopRecordBusy   StopAction = "record_busy"
	StopReplayBusy   StopAction = "replay_busy"
	StopUseTaskRules StopAction = "use_task_rules"
)

type StopDecision struct {
	Action   StopAction
	Reason   Reason
	Original StopRequest
	Row      uint64
	Versions Versions
}

// DecideStop derives protection from the current authorized sample. The
// authority owns normal stop admission and the durable keyed response.
func DecideStop(f Facts, expected Versions, q StopRequest, row StopRecord) StopDecision {
	a, c := f.Access, f.Current
	result := StopDecision{Action: StopDenied, Reason: Unauthorized}
	if !a.ControlTask || !canReadBinding(a, q.ID) || !q.ID.valid() || !validRun(q.ExpectedRun) {
		return result
	}
	result.Reason = RequestConflict
	if row != (StopRecord{}) {
		id := row.ID
		if id.Scope != q.ID.Scope || id.Actor != q.ID.Actor || id.Key != q.ID.Key ||
			id.Digest != q.ID.Digest || row.ExpectedRun != q.ExpectedRun || q.ID.Key == "" {
			return result
		}
		result.Reason = EvidenceUnknown
		if row.Proof != Verified || !id.valid() || !row.Row.valid() {
			return result
		}
		result.Original = row.StopRequest
		if row.Busy {
			result.Action, result.Reason = StopReplayBusy, ArchivedResult
			return result
		}
	}
	if expected != c.Versions || !currentVersions(c) || q.ExpectedRun != c.Run {
		result.Reason = CurrentAuthority
		return result
	}
	if !sample(f, Request{Intent: Observe, Request: q.ID}).protection.TaskBusy {
		result.Action, result.Reason = StopUseTaskRules, ""
		return result
	}
	result.Reason = ReconcileOriginal
	if row == (StopRecord{}) {
		result.Action = StopRetrySameKey
		return result
	}
	if row.Row.Owner != c.Holder ||
		row.Row.Next != ControlCommand || !a.Settle {
		result.Reason = CurrentAuthority
		return result
	}
	result.Action, result.Row, result.Versions = StopRecordBusy, row.Row.Version, c.Versions
	return result
}
