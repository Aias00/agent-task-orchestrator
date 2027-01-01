package execution

import (
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent/activity"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"slices"
)

// BoardSettledExitActivity carries a run settlement witness in the existing
// board observation activity field. Cards display the activity as "exited".
const BoardSettledExitActivity = "settled_exit"

// StandaloneExecutionPhaseFacts extracts the authority facts common to local
// and cluster standalone rows. Readers add persisted observations and
// caller-authorized action summaries.
func StandaloneExecutionPhaseFacts(t ports.TaskRecord, currentRun *ports.RunID) ports.ExecutionPhaseFacts {
	f := executionFacts(t.Summary.Task, currentRun, t.Summary.State)
	f.StopRequested = t.Stop
	f.StopSettled = terminalExecutionStop(t.Summary.State)
	if t.Summary.Blocker != nil {
		f.RawReason = *t.Summary.Blocker
	}
	if p := t.Product; p != nil && p.ID != "" && (sameExecutionRun(f.ExecutionBinding, executionRunBinding(p.Run)) ||
		currentRun != nil && t.Summary.Task.Kind == ports.StandaloneTask && task.StandaloneDecisionRunMatches(t, *currentRun)) {
		f.ProductID = p.ID
		if p.InputSHA256 != nil {
			f.InputSHA = *p.InputSHA256
		}
		if currentRun != nil && task.ManualDecisionPending(t, *currentRun) {
			pending := f.ExecutionProductBinding
			f.ManualPending = &pending
		}
	}
	if t.Summary.Task.Kind == ports.StandaloneTask && t.Summary.State == "completed" && t.Summary.Blocker == nil &&
		!t.Stop && f.ManualPending == nil && task.HasManualCriteria(t.Spec) {
		f.ManualUnverified = f.ProductID == "" || task.ManualActionPending(t)
	}
	return f
}

// ParentExecutionPhaseFacts uses the parent checkpoint's own status and STOP
// fence. Child completion and parent.Updated do not establish parent phase age.
func ParentExecutionPhaseFacts(p ports.ParentSnapshot) ports.ExecutionPhaseFacts {
	f := executionFacts(p.Task, nil, p.Status)
	f.ControlEpoch = &p.Epoch
	f.Kind = ports.ParentTask
	f.CreatedAt = p.CreatedAt
	f.UpdatedAt = p.LifecycleUpdatedAt()
	f.RawReason = executionReason(p.Document, "reason")
	f.StopRequested = p.Stop
	f.StopSettled = terminalExecutionStop(p.Status)
	// The aggregate checkpoint uses waiting_input for both human gates.
	// Only a current, verified member artifact can indicate acceptance.
	if p.Status == "waiting_input" && !p.Stop {
		for _, member := range append(slices.Clone(p.Children), p.Final) {
			if member.State == "awaiting_acceptance" && member.Artifact != nil && member.RunID != nil &&
				member.Artifact.RunID == *member.RunID && member.Artifact.Generation == member.Generation {
				f.ManualPending = &ports.ExecutionProductBinding{
					ExecutionBinding: ports.ExecutionBinding{TaskID: member.Task.ID, RunID: member.RunID, Generation: &member.Generation},
					ProductID:        member.Artifact.ProductID}
				break
			}
		}
	}
	if p.Status == "blocked" && !p.Stop && f.RawReason != "" {
		// Engine.complete takes the first error in frozen checkpoint order.
		// Select before filtering, then require the bound card to be visible.
		for _, child := range append(append([]ports.ChildSnapshot{}, p.Children...), p.Final) {
			if reason := executionReason(child.Document, "error"); reason != "" {
				if reason == f.RawReason && (child.State == "blocked" || child.State == "failed" || child.State == "integration_conflict") {
					f.BlockingMember = &ports.ExecutionBinding{TaskID: child.Task.ID, RunID: child.RunID, Generation: &child.Generation}
				}
				break
			}
		}
	}
	return f
}

// MemberExecutionPhaseFacts reads current authoritative bindings from the
// checkpoint. The caller validates the repair authorization against current policy;
// the projection consults neither environment nor execution nodes.
func MemberExecutionPhaseFacts(p ports.ParentSnapshot, member ports.ChildSnapshot, repairAuthorized bool) ports.ExecutionPhaseFacts {
	f := executionFacts(member.Task, member.RunID, ports.TaskState(member.State))
	f.ControlEpoch = &p.Epoch
	f.TaskLifecycleTimes = p.TaskTimes[member.Task.ID]
	f.Generation = &member.Generation
	f.RawReason = executionReason(member.Document, "error")
	if observed := member.Observation; observed != nil && f.RawStatus == "blocked" && observed.Run != nil &&
		member.RunID != nil && observed.Run.Binding.RunID == *member.RunID &&
		observed.Run.Binding.Task.ID == member.Task.ID && record.Equal(observed.Run.Binding.Task.Generation, f.Generation) {
		if ledger := observed.Execution.Verification; ledger != nil && ledger.Policy == ports.VerificationFingerprintV1 &&
			ledger.Latest != nil && ledger.Latest.Run == *member.RunID {
			f.Responsible = ports.ExecutionResponsible(ledger.Latest.Responsible)
		}
	}
	class := parentactivity.Classify(member)
	switch {
	case class.Revalidating || member.State == "invalidating" || member.State == "resetting":
		f.NoticeEvidence = record.CheckpointFacts(executionObject(member.Document), member.State, f.RawReason)
	case member.State == "blocked":
		f.NoticeEvidence = record.MemberNoticeEvidence(executionObject(member.Document), member.RunID, member.Generation, f.RawReason)
	}
	f.ParentCheckpoint = &ports.ExecutionParentCheckpoint{
		WaitingDependency: class.Category == "waiting_dependencies", RecheckPending: class.RetryAt != nil,
		CleanupBlocked: class.Category == "blocked" && (member.State == "invalidating" || member.State == "resetting"),
		NeedsRecovery:  class.NeedsRecovery,
	}
	parentStopSettled := terminalExecutionStop(p.Status)
	// Only a draining parent can resume waiting for a member's active run.
	f.StopRequested = p.Stop && !parentStopSettled
	fields := executionObject(member.Document)
	cleanup := record.Get[*ports.DescendantCleanup](fields, "descendant_cleanup")
	if cleanup != nil && (member.RunID == nil || cleanup.Run != *member.RunID || cleanup.Generation != member.Generation) {
		cleanup = nil
	}
	f.StopSettled = parentStopSettled || terminalExecutionStop(f.RawStatus) &&
		(member.RunID == nil || cleanup != nil && cleanup.IsSettled())
	if f.StopRequested {
		switch f.RawStatus {
		case "passed", "completed", "failed", "blocked":
			f.StopSettled = cleanup == nil || cleanup.IsSettled()
		}
	}
	a := member.Artifact
	if a != nil && a.ProductID != "" && member.RunID != nil && a.TaskID == member.Task.ID &&
		a.Generation == member.Generation && a.RunID == *member.RunID {
		f.ProductID = member.Artifact.ProductID
		if member.Manifest != nil {
			f.InputSHA = member.Manifest.Digest
		}
		product := f.ExecutionProductBinding
		if member.State == "passed" {
			f.ParentCheckpoint.Passed = &product
		}
		if f.InputSHA != "" && task.ParentAwaitingAcceptance(member) {
			f.ManualPending = &product
		}
	}
	f.ConflictRepair = executionConflictRepair(p, member, repairAuthorized)
	if repair := f.ConflictRepair; repair != nil && repair.Reason != "" && member.State == "integration_conflict" {
		f.NoticeEvidence = ports.NoticeEvidence{Reason: repair.Reason}
	}
	return f
}

func executionFacts(task ports.TaskBinding, run *ports.RunID, state ports.TaskState) ports.ExecutionPhaseFacts {
	f := ports.ExecutionPhaseFacts{
		ExecutionProductBinding: ports.ExecutionProductBinding{
			ExecutionBinding: ports.ExecutionBinding{TaskID: task.ID, RunID: run, Generation: task.Generation},
		},
		ControlEpoch: task.ControlEpoch, Kind: task.Kind, ChildKey: task.ChildName, RawStatus: state,
	}
	if task.Node != nil {
		f.Node = &task.Node.Node
	}
	return f
}

func executionConflictRepair(p ports.ParentSnapshot, member ports.ChildSnapshot, authorized bool) *ports.ExecutionConflictRepair {
	key := record.ConflictKey(p.Task.ID, member)
	if key == "" {
		return nil
	}
	r := record.CurrentConflictRepair(p.Task.ID, member, executionObject(member.Document))
	if r.State == "" || r.Key != key || r.Epoch != p.Epoch || member.Manifest.Digest == "" || r.Manifest != member.Manifest.Digest ||
		r.Owner != p.Task.Owner || r.Spec != p.Definition.Digest {
		return nil
	}
	if (r.State == "running" || r.State == "ready") && (!authorized || r.Authorization == "") {
		return &ports.ExecutionConflictRepair{State: "unavailable", Reason: "REPAIR_NOT_AUTHORIZED"}
	}
	return &ports.ExecutionConflictRepair{State: r.State, Reason: r.Reason}
}

// ObserveExecutionRun retains the original public run binding. Current is
// supplied by the host observation reader after checking its source freshness.
func ObserveExecutionRun(run ports.RunRecord, current bool) *ports.ExecutionRunObservation {
	return &ports.ExecutionRunObservation{
		ExecutionBinding: executionRunBinding(run.Binding), Current: current,
		Active:     run.State == ports.RunRunning && run.FinishedAt == nil && !run.Stop,
		Stage:      record.Get[string](executionObject(run.Stage), "stage_id"),
		ChecksOnly: run.Kind == ports.RunRecheck || run.Preparation != nil && (run.Preparation.ChecksOnly || run.Preparation.VerificationOnly),
	}
}

func executionRunBinding(run ports.RunBinding) ports.ExecutionBinding {
	return ports.ExecutionBinding{TaskID: run.Task.ID, RunID: &run.RunID, Generation: run.Task.Generation}
}

func executionObject(doc ports.JSONDocument) record.Object {
	return record.Get[record.Object](record.Object{"doc": doc}, "doc")
}

func executionReason(doc ports.JSONDocument, field string) ports.ErrorCode {
	code := record.Get[string](executionObject(doc), field)
	if contract.ValidToken(code) {
		return ports.ErrorCode(code)
	}
	return ""
}
