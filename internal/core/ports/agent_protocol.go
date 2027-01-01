package ports

// The host chooses the wire format before dispatch. An unversioned adapter
// retains its original contract. A reply can never renegotiate a dispatch.
const AgentProtocolV2 = 2

type VersionedAgent interface {
	AgentProtocol() int
}

func UsesStructuredMessages(adapter any) bool {
	v, ok := adapter.(VersionedAgent)
	return ok && v.AgentProtocol() == AgentProtocolV2
}

// WorkerGap is a claim. A subject reference does not grant access to a file,
// identify a trusted receipt, or authorize the suggested action.
type WorkerGap struct {
	Evidence        []WorkerBlockerEvidence `json:"evidence"`
	ID              string                  `json:"id"`
	Category        string                  `json:"category"`
	Reason          string                  `json:"reason"`
	Subject         WorkerSubject           `json:"subject"`
	SuggestedAction string                  `json:"suggested_action"`
}

type WorkerSubject struct {
	Kind string `json:"kind"`
	Ref  string `json:"ref"`
}

type WorkerQuestion struct {
	Text   string              `json:"text"`
	GapID  string              `json:"gap_id"`
	Prompt ClarificationPrompt `json:"prompt"`
}

type RepairTarget struct {
	File      string `json:"file"`
	Operation string `json:"operation"`
}

// WorkerSelfCheck records a claim against a frozen criterion. Only the host
// can issue a check receipt for a product or mark a criterion accepted.
type WorkerSelfCheck struct {
	CriterionID string `json:"criterion_id"`
	Outcome     string `json:"outcome"`
}
