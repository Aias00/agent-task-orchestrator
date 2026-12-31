package record

import (
	"encoding/json"
	"regexp"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

var (
	receiptReason  = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)
	receiptOutcome = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
)

func (p Parent) receiptDetail(o receipts, id string, acknowledged int64) (*ports.ParentReceiptDetail, error) {
	cursor, found := o.Keys[id]
	if !found {
		return nil, Error(ports.ErrNotFound)
	}
	if cursor < 1 || cursor > int64(len(o.Events)) {
		return nil, Error(ports.ErrStateCorrupt)
	}
	event, err := Decode[Object](string(o.Events[cursor-1]))
	if err != nil {
		return nil, err
	}
	if Get[string](event, "receipt_id") != id || Get[int64](event, "cursor") != cursor ||
		Get[ports.TaskID](event, "parent_id") != p.Task.ID {
		return nil, Error(ports.ErrStateCorrupt)
	}
	childID := receiptValue(event, "child_id", func(id ports.TaskID) bool { return contract.ValidID(string(id), "task") })
	runID := receiptValue(event, "run_id", func(id ports.RunID) bool { return contract.ValidID(string(id), "run") })
	generation := receiptValue(event, "generation", func(gen ports.Generation) bool { return gen >= 0 })
	inputRevision := receiptValue(event, "input_revision", func(rev ports.Revision) bool { return rev >= 0 })
	name, role, kind := Get[string](event, "child_key"), Get[string](event, "role"), Get[string](event, "type")
	if name != Final && !contract.ValidToken(name) {
		name = ""
	}
	if role != "child" && role != "final_acceptance" {
		role = ""
	}
	if !receiptOutcome.MatchString(kind) {
		kind = ""
	}
	detail := &ports.ParentReceiptDetail{
		ID: id, Cursor: cursor, Kind: kind,
		ChildID: childID, ChildKey: name, Role: role, Generation: generation, RunID: runID, InputRevision: inputRevision,
		RunOutcome:          receiptValue(event, "run_outcome", receiptOutcome.MatchString),
		RunError:            receiptErrorCode(event, "run_error"),
		ProductID:           receiptValue(event, "product_id", contract.ValidProduct),
		InputMaterialSHA256: receiptValue(event, "input_material_sha256", contract.ValidSHA),
		InputSHA256:         receiptValue(event, "input_sha256", contract.ValidSHA),
		Reason:              receiptErrorCode(event, "reason"),
		Acknowledged:        cursor <= acknowledged,
	}
	if at := receiptField[float64](event, "created_at"); at != nil {
		seconds := Time(*at).Unix()
		detail.At = &seconds
	}
	if node := p.Nodes[name]; node != nil && childID != nil && *childID == Get[ports.TaskID](node, "task_id") {
		detail.CurrentGeneration = generation != nil && Equal(generation, receiptField[ports.Generation](node, "generation"))
		detail.CurrentRun = detail.CurrentGeneration && runID != nil && Equal(runID, receiptField[ports.RunID](node, "run_id"))
		detail.Evidence = receiptEvidence(Get[Object](event, "evidence"), node, detail)
	}
	return detail, nil
}

func receiptField[T any](event Object, key string) *T {
	var value *T
	if json.Unmarshal(event[key], &value) != nil {
		return nil
	}
	return value
}

func receiptValue[T any](event Object, key string, valid func(T) bool) *T {
	if value := receiptField[T](event, key); value != nil && valid(*value) {
		return value
	}
	return nil
}

func receiptErrorCode(event Object, key string) *ports.ErrorCode {
	return receiptValue(event, key, func(code ports.ErrorCode) bool { return receiptReason.MatchString(string(code)) })
}

func receiptEvidence(locator, node Object, detail *ports.ParentReceiptDetail) *ports.ReceiptEvidence {
	if detail.RunID == nil || detail.Generation == nil ||
		Get[ports.Operation](locator, "operation") != ports.OpEvidence || Get[ports.TaskID](locator, "task_id") != *detail.ChildID ||
		!Equal(detail.RunID, receiptField[ports.RunID](locator, "run_id")) || !Equal(detail.Generation, receiptField[ports.Generation](locator, "generation")) {
		return nil
	}
	evidence := &ports.ReceiptEvidence{Operation: ports.OpEvidence}
	if Get[ports.EvidenceSection](locator, "section") == ports.EvidenceExecution {
		evidence.Execution = &ports.ReceiptEvidenceQuery{TaskID: *detail.ChildID, Section: ports.EvidenceExecution, RunID: detail.RunID}
	}
	if Get[ports.EvidenceSection](locator, "historical_section") == ports.EvidenceHistory {
		for i, entry := range Get[[]Object](node, "history") {
			if Equal(detail.Generation, receiptField[ports.Generation](entry, "generation")) && Equal(detail.RunID, receiptField[ports.RunID](entry, "run_id")) {
				evidence.History = &ports.ReceiptEvidenceQuery{TaskID: *detail.ChildID, Section: ports.EvidenceHistory, Cursor: &i, Limit: 1}
				break
			}
		}
	}
	if evidence.Execution == nil && evidence.History == nil {
		return nil
	}
	return evidence
}

// RegisteredProductReceipt finds a passed receipt for the member's current
// artifact. The caller has already authorized the member evidence read.
func RegisteredProductReceipt(parent ports.ParentSnapshot, child ports.ChildSnapshot) *ports.ParentReceiptDetail {
	return RegisteredProductReceipts(parent, []ports.ChildSnapshot{child})[child.Task.ID]
}

// RegisteredProductReceipts reads a single checkpoint and scans its outbox
// once for the already authorized members. It never acknowledges receipts.
func RegisteredProductReceipts(parent ports.ParentSnapshot, members []ports.ChildSnapshot) map[ports.TaskID]*ports.ParentReceiptDetail {
	pending := make(map[ports.TaskID]ports.ChildSnapshot, len(members))
	for _, child := range members {
		artifact := child.Artifact
		if child.State == "passed" && child.RunID != nil && artifact != nil &&
			artifact.TaskID == child.Task.ID && artifact.RunID == *child.RunID && artifact.Generation == child.Generation {
			pending[child.Task.ID] = child
		}
	}
	if len(pending) == 0 {
		return nil
	}
	state := Get[Object](Object{"parent": parent.Document}, "parent")
	p := Parent{ParentSnapshot: parent, State: state, Nodes: Get[map[string]Object](state, "nodes")}
	outbox, err := p.outbox()
	if err != nil {
		return nil
	}
	out := make(map[ports.TaskID]*ports.ParentReceiptDetail, len(pending))
	for i := len(outbox.Events) - 1; i >= 0 && len(pending) > 0; i-- {
		event := Get[Object](Object{"event": outbox.Events[i]}, "event")
		kind := Get[string](event, "type")
		child, ok := pending[Get[ports.TaskID](event, "child_id")]
		if !ok || kind != "passed" && kind != "final_acceptance_passed" ||
			Get[string](event, "child_key") != child.Task.ChildName ||
			!Equal(receiptField[ports.RunID](event, "run_id"), child.RunID) ||
			!Equal(receiptField[ports.Generation](event, "generation"), &child.Generation) ||
			Get[ports.ProductID](event, "product_id") != child.Artifact.ProductID {
			continue
		}
		detail, err := p.receiptDetail(outbox, Get[string](event, "receipt_id"), 0)
		if err == nil && detail.Cursor == int64(i+1) && detail.CurrentRun && detail.ProductID != nil {
			out[child.Task.ID] = detail
			delete(pending, child.Task.ID)
		}
	}
	return out
}
