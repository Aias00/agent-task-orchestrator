package ports

import "context"

const OpDecisionReceipt Operation = "decision_receipt"

// DecisionOccurrence identifies the immutable question or product displayed to
// an operator. ID is an opaque versioned binding, scoped to its task authority.
type DecisionOccurrence struct {
	Version     int         `json:"version"`
	ID          string      `json:"occurrence_id"`
	Kind        CommandKind `json:"kind"`
	TaskID      TaskID      `json:"task_id"`
	QuestionID  RequestID   `json:"question_id,omitempty"`
	ProductID   ProductID   `json:"product_id,omitempty"`
	RunID       *RunID      `json:"run_id"`
	Generation  *Generation `json:"generation"`
	InputSHA256 SHA256      `json:"input_sha256,omitempty"`
}

type DecisionReceipt struct {
	Version    int                `json:"version"`
	ID         string             `json:"receipt_id"`
	State      string             `json:"state"`
	Occurrence DecisionOccurrence `json:"occurrence"`
	Actor      PrincipalID        `json:"actor_ref"`
	Origin     Origin             `json:"origin,omitempty"`
	RecordedAt float64            `json:"recorded_at"`
}

type DecisionRequest struct {
	Target       TaskTarget
	OccurrenceID string
}

// DecisionRows reads committed SQLite business facts independently of the
// transport request journal.
type DecisionRows interface {
	ReadDecision(context.Context, TaskID, string) (DecisionReceipt, error)
	ReplayAcceptance(context.Context, TaskID, AcceptRequest) (*ControlReceipt, error)
}
