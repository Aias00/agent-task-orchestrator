package ports

import "time"

const (
	WorkerVersionProbeTimeout     = 2 * time.Minute
	WorkerVersionPreviewTimeout   = 45 * time.Second
	WorkerVersionWorkTimeout      = 125 * time.Second
	WorkerVersionOperationTimeout = 175 * time.Second

	OpWorkerVersions       Operation = "worker_versions"
	OpWorkerVersionPreview Operation = "worker_version_preview"
	OpWorkerVersionUpgrade Operation = "worker_version_upgrade"
	OpWorkerVersionStatus  Operation = "worker_version_status"
)

type WorkerVersionRequest struct {
	Provider ProviderKind `json:"provider,omitempty"`
	Version  string       `json:"version,omitempty"`
	Confirm  bool         `json:"confirm,omitempty"`
	Key      RequestKey   `json:"request_id,omitempty"`
	// Owner is set by the authenticated controller, or left empty for local CLI.
	Owner PrincipalID `json:"owner,omitempty"`
}

type WorkerVersionInventory struct {
	Node    NodeBinding        `json:"node"`
	Current bool               `json:"current"`
	Workers []WorkerDiagnostic `json:"workers"`
}

type WorkerVersionReceipt struct {
	Node     NodeBinding  `json:"node"`
	Provider ProviderKind `json:"provider"`
	Target   string       `json:"target"`
	Before   string       `json:"before,omitempty"`
	After    string       `json:"after,omitempty"`
	Result   string       `json:"result"`
	Stage    string       `json:"stage,omitempty"`
	Rollback string       `json:"rollback,omitempty"`
	At       time.Time    `json:"at"`
}
