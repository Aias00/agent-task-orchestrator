package ports

import "time"

const (
	WorkerCandidateLimit = 16
	WorkerReceiptLimit   = 64
	WorkerDiagnosticTTL  = 15 * time.Minute
)

type WorkerDiagnosticState string

const (
	WorkerUnknown     WorkerDiagnosticState = "unknown"
	WorkerNotChecked  WorkerDiagnosticState = "not_checked"
	WorkerUnsupported WorkerDiagnosticState = "unsupported"
	WorkerPassed      WorkerDiagnosticState = "passed"
	WorkerFailedState WorkerDiagnosticState = "failed"
	WorkerExpired     WorkerDiagnosticState = "expired"
)

type WorkerEvidenceSource string

const (
	WorkerDiscoverySource  WorkerEvidenceSource = "discovery"
	WorkerPreflightSource  WorkerEvidenceSource = "worker_preflight"
	WorkerSandboxSource    WorkerEvidenceSource = "sandbox_probe"
	WorkerConfigSource     WorkerEvidenceSource = "configuration"
	WorkerRepositorySource WorkerEvidenceSource = "local_repository"
	WorkerStorageSource    WorkerEvidenceSource = "worktree_storage"
	WorkerFailureSource    WorkerEvidenceSource = "worker_failure_receipt"
	WorkerRuntimeSource    WorkerEvidenceSource = "worker_runtime_receipt"
)

type WorkerDiagnosticFact struct {
	State      WorkerDiagnosticState `json:"state"`
	Source     WorkerEvidenceSource  `json:"source,omitempty"`
	ObservedAt *time.Time            `json:"observed_at,omitempty"`
	ExpiresAt  *time.Time            `json:"expires_at,omitempty"`
	NextStep   string                `json:"next_step"`
}

type WorkerCandidate struct {
	Source        string `json:"source"`
	State         string `json:"state"`
	Reason        string `json:"reason"`
	LayoutVersion string `json:"layout_version,omitempty"`
}

type WorkerSandboxDiagnostic struct {
	Mode SandboxMode          `json:"mode"`
	Fact WorkerDiagnosticFact `json:"fact"`
}

type WorkerDiagnostic struct {
	Provider            ProviderKind              `json:"provider"`
	Protocol            string                    `json:"protocol"`
	Declared            bool                      `json:"declared"`
	Management          string                    `json:"management,omitempty"`
	VersionProbe        string                    `json:"version_probe,omitempty"`
	Freshness           string                    `json:"freshness,omitempty"`
	AvailableVersions   []string                  `json:"available_versions,omitempty"`
	Pinned              bool                      `json:"pinned"`
	Selection           string                    `json:"selection"`
	SelectionReason     string                    `json:"selection_reason"`
	Candidates          []WorkerCandidate         `json:"candidates,omitempty"`
	CandidatesTruncated bool                      `json:"candidates_truncated,omitempty"`
	SelectedVersion     string                    `json:"selected_version,omitempty"`
	VersionSource       string                    `json:"selected_version_source,omitempty"`
	MinimumVersion      string                    `json:"minimum_version,omitempty"`
	RequiredVersion     string                    `json:"required_version,omitempty"`
	MeasuredVersion     string                    `json:"measured_version,omitempty"`
	MinimumNode         string                    `json:"minimum_node_version,omitempty"`
	MeasuredNode        string                    `json:"measured_node_version,omitempty"`
	Installation        WorkerDiagnosticFact      `json:"installation"`
	Preflight           WorkerDiagnosticFact      `json:"preflight"`
	CLILogin            WorkerDiagnosticFact      `json:"cli_login"`
	Model               WorkerDiagnosticFact      `json:"model"`
	Quota               WorkerDiagnosticFact      `json:"quota"`
	Sandbox             []WorkerSandboxDiagnostic `json:"sandbox,omitempty"`
}

// WorkerDiagnosticReceipt is carried by the existing capability report. The
// binding fields are used by the controller to authorize the public projection.
type WorkerDiagnosticReceipt struct {
	Provider        ProviderKind         `json:"provider"`
	Protocol        string               `json:"protocol"`
	Kind            string               `json:"kind"`
	Fact            WorkerDiagnosticFact `json:"fact"`
	MeasuredVersion string               `json:"measured_version,omitempty"`
	EventID         EventID              `json:"event_id"`
	Task            TaskID               `json:"task_id"`
	Run             RunID                `json:"run_id"`
	Node            *NodeBinding         `json:"node,omitempty"`
	Repository      RepoAlias            `json:"repository,omitempty"`
	Generation      *Generation          `json:"generation,omitempty"`
}

func (r DoctorReport) HasWorkerDiagnostics() bool {
	return len(r.WorkerDiagnostics) != 0 || len(r.WorkerReceipts) != 0 || r.WorktreeStorage != nil || r.RepositoryAccess != nil
}

func (r DoctorReport) WithoutWorkerDiagnostics() DoctorReport {
	r.WorkerDiagnostics, r.WorkerReceipts, r.WorktreeStorage, r.RepositoryAccess = nil, nil, nil, nil
	return r
}
