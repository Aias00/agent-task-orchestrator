package parent

import (
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

type memberDecisionRecord struct {
	Decision ports.DecisionReceipt `json:"decision"`
	Digest   ports.SHA256          `json:"evidence_sha256"`
}

func memberDecisionHistory(ch ports.ChildSnapshot) map[string]memberDecisionRecord {
	n := record.Get[record.Object](record.Object{"child": ch.Document}, "child")
	return record.Get[map[string]memberDecisionRecord](n, "decision_receipts")
}

func ReadMemberDecision(ch ports.ChildSnapshot, occurrence string) (ports.DecisionReceipt, bool) {
	saved, ok := memberDecisionHistory(ch)[occurrence]
	return saved.Decision, ok
}

func replayMemberAcceptance(ch ports.ChildSnapshot, occurrence string, digest ports.SHA256) (bool, error) {
	saved, ok := memberDecisionHistory(ch)[occurrence]
	if ok && saved.Digest != digest {
		return false, contract.Error(ports.ErrDecisionConflict, &ch.Task.ID)
	}
	return ok, nil
}

func rememberMemberAcceptance(node record.Object, id ports.TaskID, binding ports.AcceptanceBinding, actor ports.Caller, at float64, digest ports.SHA256) error {
	rows := record.Get[map[string]memberDecisionRecord](node, "decision_receipts")
	if rows == nil {
		rows = make(map[string]memberDecisionRecord)
	}
	occurrence := task.MemberDecision(id, binding)
	rows[occurrence.ID] = memberDecisionRecord{Decision: *task.NewDecision(occurrence, actor, at), Digest: digest}
	return node.Set("decision_receipts", rows)
}

// ResolveMemberAcceptance keeps the existing explicit binding available to old
// callers. An occurrence-only request can also refer to an already recorded
// decision after that run or generation has been replaced.
func ResolveMemberAcceptance(ch ports.ChildSnapshot, req ports.AcceptRequest) (*ports.AcceptanceBinding, error) {
	if req.Binding != nil || req.OccurrenceID == "" {
		return req.Binding, nil
	}
	if saved, ok := ReadMemberDecision(ch, req.OccurrenceID); ok {
		o := saved.Occurrence
		return &ports.AcceptanceBinding{ProductID: o.ProductID, RunID: *o.RunID, Generation: *o.Generation, InputSHA256: o.InputSHA256}, nil
	}
	b := task.MemberAcceptance(ch)
	if b == nil || task.MemberDecision(ch.Task.ID, *b).ID != req.OccurrenceID {
		return nil, contract.Error(ports.ErrProductChanged, &ch.Task.ID)
	}
	return b, nil
}

func ReplayMemberDecision(ch ports.ChildSnapshot, occurrence string, note []byte) (ports.DecisionReceipt, bool, error) {
	found, err := replayMemberAcceptance(ch, occurrence, contract.SHA256(note))
	if err != nil || !found {
		return ports.DecisionReceipt{}, false, err
	}
	receipt, _ := ReadMemberDecision(ch, occurrence)
	return receipt, true, nil
}
