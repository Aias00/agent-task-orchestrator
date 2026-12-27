package ports

import "time"

// The selected run and task-level disposition deliberately have separate
// bindings. In particular, archiving an old checkout does not settle a run.
type StandaloneDelivery struct {
	TraceSource InstanceID          `json:"trace_source_instance,omitempty"`
	Instance    InstanceID          `json:"source_instance"`
	Run         *DeliveryRun        `json:"run,omitempty"`
	Offline     bool                `json:"offline,omitempty"`
	ObservedAt  *time.Time          `json:"observed_at,omitempty"`
	Disposition       WorktreeDisposition      `json:"disposition"`
	DeliveryReminders []RemoteDeliveryReminder `json:"delivery_reminders,omitempty"`
}

type DeliveryRun struct {
	ID            RunID               `json:"run_id"`
	Criteria      []DeliveryCriterion `json:"criteria,omitempty"`
	Checks        []DeliveryCheck     `json:"checks"`
	Passed        *bool               `json:"checks_passed,omitempty"`
	Failure       *ErrorCode          `json:"checks_failure,omitempty"`
	ChecksEvent   *EventID            `json:"checks_event_id,omitempty"`
	ChecksAt      *float64            `json:"checks_at,omitempty"`
	Product       *ProductID          `json:"product_id"`
	Commit        *GitOID             `json:"commit"`
	ProductSource string              `json:"product_source"`
	ProductEvent  *EventID            `json:"product_event_id,omitempty"`
	ProductAt     *float64            `json:"product_at,omitempty"`
}

type DeliveryCriterion struct {
	ID          string `json:"criterion_id"`
	Description string `json:"description"`
}

type DeliveryCheck struct {
	Criterion string     `json:"criterion_id"`
	State     string     `json:"state"`
	Receipt   string     `json:"receipt_id"`
	Instance  InstanceID `json:"source_instance"`
	Row       *int64     `json:"check_row_id,omitempty"`
	Product   *ProductID `json:"product_id,omitempty"`
	Event     *EventID   `json:"dispatch_event_id,omitempty"`
	Attempt   *Attempt   `json:"attempt,omitempty"`
	At        *float64   `json:"recorded_at"`
}

type WorktreeDisposition struct {
	State  string                    `json:"state"`
	Intent *WorktreeDispositionEvent `json:"pending_intent,omitempty"`
	Event  *WorktreeDispositionEvent `json:"last_completion,omitempty"`
}

type WorktreeDispositionEvent struct {
	Run  *RunID   `json:"run_id,omitempty"`
	ID   EventID  `json:"event_id"`
	Kind string   `json:"kind"`
	At   *float64 `json:"at"`
}
