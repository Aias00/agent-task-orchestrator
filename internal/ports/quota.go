package ports

import "time"

const ErrProviderQuota ErrorCode = "PROVIDER_QUOTA_EXHAUSTED"
const ErrProviderBindingChanged ErrorCode = "PROVIDER_BINDING_CHANGED"

// ProviderQuota is produced by the adapter from structured provider data. The
// binding is private and pins the witnessed account, provider and model.
type ProviderQuota struct {
	ResetAt time.Time
	Binding SHA256
}

type QuotaStatus struct {
	Provider       ProviderKind `json:"provider"`
	Run            RunID        `json:"run_id"`
	Evidence       EventID      `json:"event_id"`
	SourceInstance InstanceID   `json:"source_instance"`
	Code           ErrorCode    `json:"code"`
	Execution      string       `json:"execution"`
	SideEffects    string       `json:"side_effects"`
	EarliestResume *time.Time   `json:"earliest_resume_at,omitempty"`
	Authorization  string       `json:"authorization"`
	Recovery       string       `json:"recovery"`
	ResumedRun     *RunID       `json:"resumed_run_id,omitempty"`
}

type QuotaResumeFence struct {
	Run      RunID
	Evidence EventID
	Now      time.Time
}
