package ports

import "context"

// WorkerLaunchEnvironment contains only the settings chosen by the launching
// adapter. It carries no command line, paths, credentials or native identifiers.
type WorkerLaunchEnvironment struct {
	Sandbox           SandboxMode `json:"sandbox,omitempty"`
	Platform          string      `json:"platform"`
	SandboxBackend    string      `json:"sandbox_backend,omitempty"`
	LocalSocketSource string      `json:"local_socket_source,omitempty"`
	LocalSocketPolicy string      `json:"local_socket_policy,omitempty"`
	BasicMemory       string      `json:"basic_memory,omitempty"`
	AgentVersion      string      `json:"agent_version,omitempty"`
	VersionSource     string      `json:"version_source,omitempty"`
}

type WorkerEnvironmentWitness struct {
	Source       string      `json:"source"`
	Sandbox      SandboxMode `json:"sandbox,omitempty"`
	AgentVersion string      `json:"agent_version,omitempty"`
}

// RunProcessEvidenceTx is an additive extension of the existing ownership
// ledger. The receipt and the child mutation commit together.
type RunProcessEvidenceTx interface {
	RecordRunChild(context.Context, RunBinding, ProcessIdentity, *WorkerLaunchEnvironment) error
	RecordRunChildCleanup(context.Context, RunBinding, ProcessIdentity, ProcessDisposition) error
	SettleStopWithChild(context.Context, StopRequest, ProcessDisposition, *ProcessIdentity, ProcessDisposition) error
}

const (
	RunEnvironmentSnapshotEvent = "run_environment_snapshot"
	RunEnvironmentSamplingEvent = "run_environment_sampling"
	RunChildStartedEvent        = "run_process_started"
	RunChildCleanupEvent        = "run_process_cleanup"
	RunChildRecoveryEvent       = "run_process_recovery_observation"
	WorkerEnvironmentEvent      = "worker_environment_witnessed"
)

// RunProcessEvent is a private ledger payload. Projection emits event IDs as
// references instead of the process fingerprint or the execution scope.
type RunProcessEvent struct {
	Version     int                       `json:"version"`
	Scope       SHA256                    `json:"scope_sha256,omitempty"`
	Attempt     Attempt                   `json:"attempt,omitempty"`
	Fingerprint SHA256                    `json:"process_sha256,omitempty"`
	Start       EventID                   `json:"start_event_id,omitempty"`
	Launch      *WorkerLaunchEnvironment  `json:"launch,omitempty"`
	Witness     *WorkerEnvironmentWitness `json:"witness,omitempty"`
	Declared    *RunEnvironmentPolicy     `json:"declared,omitempty"`
	Disposition ProcessDisposition        `json:"disposition,omitempty"`
	Source      string                    `json:"source,omitempty"`
}

type RunEnvironmentSelector struct {
	RunID          RunID
	SourceInstance *InstanceID
}

type RunEnvironmentRef struct {
	TaskID         TaskID          `json:"task_id"`
	Section        EvidenceSection `json:"section"`
	RunID          RunID           `json:"run_id"`
	SourceInstance InstanceID      `json:"source_instance"`
}

// RunEnvironment is an internal read DTO. Scope binds the expected
// task/run/node/generation association for projection through the cluster.
type RunEnvironment struct {
	Scope    SHA256
	Evidence RunEnvironmentEvidence
}

type RunEnvironmentEvidence struct {
	Version        int                     `json:"version"`
	RunID          RunID                   `json:"run_id"`
	Declared       RunEnvironmentPolicy    `json:"declared"`
	PolicySHA256   SHA256                  `json:"policy_sha256"`
	Snapshot       *RunEnvironmentSnapshot `json:"snapshot,omitempty"`
	SnapshotSHA256 SHA256                  `json:"snapshot_sha256,omitempty"`
	SamplingStatus string                  `json:"sampling_status"`
	ObservedScope  string                  `json:"observed_scope"`
	Attempts       []WorkerEnvironment     `json:"worker_attempts"`
	Cleanup        string                  `json:"cleanup"`
	CleanupGroups  []ProcessCleanup        `json:"process_groups"`
}

// RunEnvironmentSnapshot captures the frozen execution contract and the host
// platform at run preparation. Actual process observations are separate.
type RunEnvironmentSnapshot struct {
	Version          int                  `json:"version"`
	RunID            RunID                `json:"run_id"`
	Kind             RunKind              `json:"run_kind"`
	SpecSHA256       SHA256               `json:"spec_sha256"`
	ExecutionPolicy  string               `json:"execution_policy"`
	Platform         string               `json:"platform"`
	Architecture     string               `json:"architecture"`
	ChecksOnly       bool                 `json:"checks_only"`
	VerificationOnly bool                 `json:"verification_only"`
	Declared         RunEnvironmentPolicy `json:"declared"`
}

type RunEnvironmentSnapshotReceipt struct {
	Scope    SHA256                 `json:"scope_sha256"`
	Digest   SHA256                 `json:"snapshot_sha256"`
	Snapshot RunEnvironmentSnapshot `json:"snapshot"`
}

type RunEnvironmentPolicy struct {
	Agent         ProviderKind    `json:"agent"`
	Transport     WorkerTransport `json:"transport"`
	Sandbox       SandboxMode     `json:"sandbox"`
	NetworkAccess *bool           `json:"network_access,omitempty"`
	WritableRoots int             `json:"additional_writable_root_count"`
}

type WorkerEnvironment struct {
	Attempt            Attempt                   `json:"attempt"`
	ProcessIdentityRef EventID                   `json:"process_identity_ref"`
	Launch             WorkerLaunchEnvironment   `json:"launch"`
	Witness            *WorkerEnvironmentWitness `json:"witness,omitempty"`
	WitnessRef         EventID                   `json:"witness_event_id,omitempty"`
}

type ProcessCleanup struct {
	ProcessIdentityRef  EventID                     `json:"process_identity_ref"`
	Disposition         ProcessDisposition          `json:"disposition"`
	Source              string                      `json:"source,omitempty"`
	RecoveryObservation *ProcessRecoveryObservation `json:"recovery_observation,omitempty"`
	EvidenceRef         EventID                     `json:"evidence_event_id,omitempty"`
}

type ProcessRecoveryObservation struct {
	Disposition ProcessDisposition `json:"disposition"`
	Source      string             `json:"source"`
	EvidenceRef EventID            `json:"evidence_event_id"`
}
