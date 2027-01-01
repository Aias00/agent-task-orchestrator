package task

import (
	"encoding/json"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

const occurrencePrefix = "occurrence-"

func ValidOccurrence(id string) bool {
	digest, ok := strings.CutPrefix(id, occurrencePrefix)
	return ok && contract.ValidSHA(ports.SHA256(digest))
}

func BindDecision(o ports.DecisionOccurrence) ports.DecisionOccurrence {
	o.Version, o.ID = 1, ""
	doc, _ := json.Marshal(o)
	o.ID = occurrencePrefix + string(contract.SHA256(doc))
	return o
}

func ProductDecision(t ports.TaskRecord, active *ports.RunID) *ports.DecisionOccurrence {
	if active == nil || t.Product == nil || t.Product.ID == "" || t.Summary.State != "completed" || t.Summary.Blocker != nil || t.Stop {
		return nil
	}
	if t.Summary.Task.Kind == ports.StandaloneTask && !StandaloneDecisionRunMatches(t, *active) {
		return nil
	}
	var input ports.SHA256
	if t.Product.InputSHA256 != nil {
		input = *t.Product.InputSHA256
	}
	o := BindDecision(ports.DecisionOccurrence{Kind: ports.CommandAccept, TaskID: t.Summary.Task.ID,
		RunID: active, ProductID: t.Product.ID, Generation: t.Summary.Task.Generation, InputSHA256: input})
	return &o
}

func MemberAcceptance(ch ports.ChildSnapshot) *ports.AcceptanceBinding {
	if ch.Artifact == nil || ch.Manifest == nil || ch.RunID == nil || ch.Artifact.RunID != *ch.RunID ||
		ch.Artifact.TaskID != ch.Task.ID || ch.Artifact.Generation != ch.Generation {
		return nil
	}
	return &ports.AcceptanceBinding{ProductID: ch.Artifact.ProductID, RunID: ch.Artifact.RunID,
		Generation: ch.Generation, InputSHA256: ch.Manifest.Digest}
}

func MemberDecision(id ports.TaskID, b ports.AcceptanceBinding) ports.DecisionOccurrence {
	return BindDecision(ports.DecisionOccurrence{Kind: ports.CommandAccept, TaskID: id,
		RunID: &b.RunID, ProductID: b.ProductID, Generation: &b.Generation, InputSHA256: b.InputSHA256})
}

func NewDecision(o ports.DecisionOccurrence, actor ports.Caller, at float64) *ports.DecisionReceipt {
	if actor.Principal == "" {
		return nil
	}
	return &ports.DecisionReceipt{Version: 1, ID: "decision-" + strings.TrimPrefix(o.ID, occurrencePrefix),
		State: "recorded", Occurrence: o, Actor: actor.Principal, Origin: actor.Origin, RecordedAt: at}
}

// AnswerRecordedBy distinguishes the original writer from an identical answer replay.
func AnswerRecordedBy(q ports.Question, actor ports.PrincipalID, key *ports.RequestKey) bool {
	return q.Decision != nil && q.Decision.Actor == actor && key != nil &&
		q.AnswerRequestSHA256 == contract.RequestKeyDigest(*key)
}

func DecisionRejection(err error) bool {
	switch contract.PublicError(err).Code {
	case ports.ErrDecisionConflict, ports.ErrStaleRequest, ports.ErrProductChanged, ports.ErrNotFound, ports.ErrStopped:
		return true
	}
	return false
}

func PendingMemberDecision(stopped bool, ch ports.ChildSnapshot) *ports.DecisionOccurrence {
	if stopped || (ch.State != "awaiting_acceptance" && ch.Approval == nil) {
		return nil
	}
	if b := MemberAcceptance(ch); b != nil {
		o := MemberDecision(ch.Task.ID, *b)
		return &o
	}
	return nil
}
