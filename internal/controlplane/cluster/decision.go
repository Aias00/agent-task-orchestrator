package cluster

import (
	"context"
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func (s Service) DecisionReceipt(ctx context.Context, c ports.Caller, req ports.DecisionRequest) (ports.DecisionReceipt, error) {
	var empty ports.DecisionReceipt
	b, workflow, child, err := s.target(ctx, c, ports.OpDecisionReceipt, req.Target, "")
	if err != nil {
		return empty, err
	}
	var parentID *ports.TaskID
	if workflow != nil {
		parentID = &workflow.Task.ID
		if saved, ok := parent.ReadMemberDecision(*child, req.OccurrenceID); ok {
			return saved, nil
		}
	}
	if ledger, ok := s.Authority.(interface {
		ReadSettledDecision(context.Context, ports.TaskID, *ports.TaskID, string) (*ports.DecisionReceipt, error)
	}); ok {
		saved, err := ledger.ReadSettledDecision(ctx, b.ID, parentID, req.OccurrenceID)
		if err != nil {
			return empty, err
		}
		if saved != nil {
			if !boundDecision(saved, b, req.OccurrenceID) {
				return empty, contract.Error(ports.ErrInvalidEvidence, &b.ID)
			}
			saved.Occurrence.TaskID = b.ID
			return *saved, nil
		}
	}
	// The node can witness a committed answer after a lost response and
	// before the controller has settled its retained transport command.
	data, err := s.readBound(ctx, b, workflow, child, ports.NodeEvidenceRequest{Operation: ports.OpDecisionReceipt, DecisionOccurrence: req.OccurrenceID})
	if err != nil {
		return empty, err
	}
	if !boundDecision(data.Decision, b, req.OccurrenceID) {
		return empty, contract.Error(ports.ErrNodeProtocolError, &b.ID)
	}
	data.Decision.Occurrence.TaskID = b.ID
	return *data.Decision, nil
}

func appliedDecisionAdmission(r ports.AdmissionReceipt) (ports.ControlReceipt, bool, error) {
	var out ports.ControlReceipt
	if r.Command.State != ports.CommandAcknowledged && r.Command.State != ports.CommandFailed {
		return out, false, nil
	}
	var wire ports.Envelope[ports.JSONDocument]
	if json.Unmarshal(r.Command.Result, &wire) != nil {
		return out, false, nil
	}
	if !wire.OK && wire.Error != nil {
		return out, true, contract.Error(wire.Error.Code, &r.Task.ID)
	}
	if wire.Data == nil {
		return out, false, nil
	}
	if json.Unmarshal(*wire.Data, &out) != nil || out.Detail == nil {
		out.Detail = *wire.Data
	}
	var data struct {
		Decision *ports.DecisionReceipt `json:"decision"`
	}
	if json.Unmarshal(out.Detail, &data) != nil || data.Decision == nil {
		return out, false, nil
	}
	data.Decision.Occurrence.TaskID = r.Task.ID
	detail := map[string]json.RawMessage{}
	if json.Unmarshal(publicDocument(out.Detail), &detail) != nil {
		return out, false, nil
	}
	detail["decision"], _ = json.Marshal(data.Decision)
	if detail["task_id"] != nil {
		detail["task_id"], _ = json.Marshal(r.Task.ID)
	}
	out.Detail, _ = json.Marshal(detail)
	out.Task, out.RunID, out.Command, out.State = publicTask(r.Task), data.Decision.Occurrence.RunID, &r.Command.ID, ports.EffectApplied
	return out, true, nil
}

func commandResult(raw ports.JSONDocument, human bool) ports.JSONDocument {
	result := publicDocument(raw)
	if human {
		return result
	}
	var wire map[string]json.RawMessage
	var data map[string]json.RawMessage
	if json.Unmarshal(result, &wire) != nil || json.Unmarshal(wire["data"], &data) != nil || data == nil {
		return result
	}
	delete(data, "decision")
	var detail map[string]json.RawMessage
	if json.Unmarshal(data["Detail"], &detail) == nil && detail != nil {
		delete(detail, "decision")
		data["Detail"], _ = json.Marshal(detail)
	}
	wire["data"], _ = json.Marshal(data)
	redacted, _ := json.Marshal(wire)
	return redacted
}

func decisionMemberByName(p ports.ParentSnapshot, name string) ports.ChildSnapshot {
	if p.Final.Task.ChildName == name {
		return p.Final
	}
	for _, ch := range p.Children {
		if ch.Task.ChildName == name {
			return ch
		}
	}
	return ports.ChildSnapshot{}
}

func boundDecision(receipt *ports.DecisionReceipt, b ports.TaskBinding, occurrence string) bool {
	if receipt == nil || receipt.Version != 1 || receipt.State != "recorded" || receipt.Occurrence.ID != occurrence {
		return false
	}
	id := receipt.Occurrence.TaskID
	return id == b.ID || b.LocalTaskID != nil && id == *b.LocalTaskID
}

// An explicit replay may return an earlier run's already-recorded answer
// even while the command itself is fenced to the current member generation.
func matchesMemberControlRun(r ports.ControlReceipt, f ports.ParentFence, op ports.CommandKind, arguments ports.JSONDocument) bool {
	if record.Equal(r.RunID, f.RunID) {
		return true
	}
	if op != ports.CommandAnswer || r.State != ports.EffectApplied {
		return false
	}
	var args struct {
		Occurrence string          `json:"occurrence_id"`
		Question   ports.RequestID `json:"question_id"`
	}
	var detail struct {
		Decision *ports.DecisionReceipt `json:"decision"`
	}
	return json.Unmarshal(arguments, &args) == nil && args.Occurrence != "" && json.Unmarshal(r.Detail, &detail) == nil &&
		boundDecision(detail.Decision, r.Task, args.Occurrence) && detail.Decision.Occurrence.Kind == ports.CommandAnswer &&
		detail.Decision.Occurrence.QuestionID == args.Question && record.Equal(r.RunID, detail.Decision.Occurrence.RunID)
}
