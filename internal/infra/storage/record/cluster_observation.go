package record

import (
	"encoding/json"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type ClusterObservation struct {
	Status    ports.TaskState  `json:"status"`
	Reason    *ports.ErrorCode `json:"reason"`
	Pending   json.RawMessage  `json:"pending"`
	Execution struct {
		State    string       `json:"state"`
		Verified bool         `json:"verified"`
		Stop     bool         `json:"stop_requested"`
		Run      *ports.RunID `json:"run_id"`
	} `json:"execution"`
	Input struct {
		Covered ports.Revision `json:"covered_revision"`
	} `json:"input"`
	Product struct {
		ID    ports.ProductID `json:"product_id"`
		Input *struct {
			Revision ports.Revision `json:"revision"`
			Digest   ports.SHA256   `json:"sha256"`
		} `json:"task_input"`
	} `json:"product"`
}

// ClusterCheckpoint contains the controller-side projection of a node
// observation after applying the input, command and publication fences.
type ClusterCheckpoint struct {
	Document           ports.JSONDocument
	Status             ports.TaskState
	ReleaseReservation bool
	ClearPublication   bool
	QueueLandingRepair bool
}

// CompletedRun is the verified terminal observation for which a STOP has
// no remaining process effect. The input fence still applies to this run.
func (o ClusterObservation) CompletedRun() bool {
	return o.Status == "completed" && o.Execution.State == "idle" &&
		o.Execution.Verified && o.Execution.Run != nil && !o.Execution.Stop
}

func ProjectClusterCheckpoint(t ports.ClusterTask, doc ports.JSONDocument, snapshot ClusterObservation,
	command *ports.CommandState, revision ports.Revision, settlingCommand bool) (out ClusterCheckpoint, err error) {
	idle := snapshot.Execution.State == "idle" && snapshot.Execution.Verified
	if idle && snapshot.Status == "completed" && revision > snapshot.Input.Covered {
		fields, e := Decode[map[string]json.RawMessage](string(doc))
		if e != nil {
			return out, e
		}
		reason := ports.ErrInputPending
		snapshot.Status = "blocked"
		if t.Desired == "stop" && snapshot.Execution.Stop {
			reason, snapshot.Status = ports.ErrStopped, "stopped"
		}
		snapshot.Reason = &reason
		state, _ := JSON(snapshot.Status)
		why, _ := JSON(reason)
		fields["node_reported_status"] = json.RawMessage(`"completed"`)
		fields["status"], fields["reason"] = Document(state), Document(why)
		delete(fields, "explanation")
		delete(fields, "acceptance_occurrence")
		// The node computed manual_pending against its older input prefix.
		// Project action items from the fenced status and reason instead.
		delete(fields, "action_item_details")
		value, e := JSON(fields)
		if e != nil {
			return out, e
		}
		doc = Document(value)
	}
	gitPending := t.Desired == "run" && snapshot.Reason != nil && *snapshot.Reason == ports.ErrHostFinalizationPending
	clear := t.PublishRun != nil && idle && Equal(t.PublishRun, snapshot.Execution.Run) &&
		(snapshot.Reason == nil || *snapshot.Reason != ports.ErrHostFinalizationPending)
	handoffPending := t.Desired == "run" && snapshot.Reason != nil && *snapshot.Reason == ports.ErrHostCheckHandoffPending
	release := idle && command == nil && !gitPending && !handoffPending && (t.PublishRun == nil || clear) && (t.Desired != "stop" || snapshot.Execution.Stop)
	repair := t.Placement.Reserved && release && clear && t.Desired == "run" && snapshot.Status == "blocked" &&
		snapshot.Reason != nil && *snapshot.Reason == ports.ErrLandingRepairRequired && t.Spec.Contract.CommitOnCompletion
	if repair && settlingCommand {
		// A node may settle the launch command. Keep the publishing run and
		// reservation available for the scheduler to authorize the repair.
		clear, release = false, false
	}
	status := snapshot.Status
	if gitPending || (t.PublishRun != nil && !clear) || snapshot.Execution.State == "unknown" {
		status = "reconciling"
	}
	if command != nil && t.Desired == "run" {
		status = "queued"
		if *command == ports.CommandUnknown {
			status = "dispatch_unknown"
		}
	}
	if t.Desired == "stop" && (!idle || !snapshot.Execution.Stop) {
		status = "stop_requested"
	}

	return ClusterCheckpoint{Document: doc, Status: status, ReleaseReservation: release, ClearPublication: clear, QueueLandingRepair: repair && !settlingCommand}, nil
}
