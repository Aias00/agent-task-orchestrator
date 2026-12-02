package ports

const ForegroundClosedEvent = "foreground_closed"

// ForegroundDelivery is the local operator's declaration about a separate delivery.
type ForegroundDelivery struct {
	Operator       string `json:"operator"`
	DeliveryRepo   string `json:"delivery_repo"`
	DeliveryCommit GitOID `json:"delivery_commit"`
	StaticReview   string `json:"static_review"`
	ProductTests   string `json:"product_tests"`
}

// ForegroundClosure binds that declaration to the stopped run observed by ATO.
type ForegroundClosure struct {
	Version         int         `json:"version"`
	ReceiptID       string      `json:"receipt_id"`
	Source          string      `json:"source"`
	Actor           PrincipalID `json:"actor"`
	TaskID          TaskID      `json:"task_id"`
	RunID           RunID       `json:"run_id"`
	RunOutcome      string      `json:"run_outcome"`
	InputRevision   Revision    `json:"input_revision,omitempty"`
	SpecDigest      SHA256      `json:"spec_sha256,omitempty"`
	ObservedProduct ProductID   `json:"observed_product_id,omitempty"`
	RecordedAt      float64     `json:"recorded_at"`
	ForegroundDelivery
}
