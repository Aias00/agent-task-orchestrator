package ports

// WorkerProtocol identifies the adapter protocol independently of the
// transport selected in a task specification.
type WorkerProtocol string

const (
	WorkerProtocolBatch     WorkerProtocol = "batch"
	WorkerProtocolAppServer WorkerProtocol = "app_server"
	WorkerProtocolNDJSON    WorkerProtocol = "headless_ndjson"
)

// WorkerCapability describes implemented adapter behavior. Installation and
// availability are reported separately by discovery.
type WorkerCapability struct {
	Provider      ProviderKind    `json:"provider"`
	Transport     WorkerTransport `json:"transport"`
	Protocol      WorkerProtocol  `json:"protocol"`
	LiveInput     bool            `json:"live_input"`
	QuotaRecovery bool            `json:"quota_recovery"`
}
