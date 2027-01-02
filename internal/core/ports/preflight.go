package ports

// PreflightTarget identifies the execution node, service runtime identity, and
// repository binding evaluated for a task validation preview.
type PreflightTarget struct {
	Topology        string `json:"topology"`
	NodeID          NodeID `json:"node_id,omitempty"`
	ServiceIdentity string `json:"service_identity,omitempty"`
	SnapshotCurrent *bool  `json:"snapshot_current,omitempty"`
	SnapshotReady   *bool  `json:"snapshot_ready,omitempty"`
	Repository      string `json:"repository,omitempty"`
	BaseCommit      GitOID `json:"base_commit,omitempty"`
	Workspace       bool   `json:"workspace,omitempty"`
}

// PreflightReceiptRef references a run-bound failure or runtime receipt that
// supports a preflight diagnostic fact. Oversized previews may omit repeated
// facts after the first full copy of the same receipt in a reviewer list.
// Kind, TaskID, RunID and EventID always identify the original evidence.
type PreflightReceiptRef struct {
	Kind    string               `json:"kind"`
	Fact    WorkerDiagnosticFact `json:"fact,omitzero"`
	TaskID  TaskID               `json:"task_id"`
	RunID   RunID                `json:"run_id"`
	EventID EventID              `json:"event_id"`
}

// PreflightAgentCheck summarizes read-only pre-dispatch evidence for a
// selected worker or reviewer role.
type PreflightAgentCheck struct {
	Role            ProcessRole           `json:"role"`
	Member          string                `json:"member,omitempty"`
	Provider        ProviderKind          `json:"provider"`
	Protocol        string                `json:"protocol"`
	SandboxMode     SandboxMode           `json:"sandbox_mode,omitempty"`
	Selection       string                `json:"selection,omitempty"`
	SelectionReason string                `json:"selection_reason,omitempty"`
	SelectedVersion string                `json:"selected_version,omitempty"`
	Installation    WorkerDiagnosticFact  `json:"installation"`
	Preflight       WorkerDiagnosticFact  `json:"preflight"`
	Sandbox         WorkerDiagnosticFact  `json:"sandbox"`
	CLILogin        WorkerDiagnosticFact  `json:"cli_login"`
	Model           WorkerDiagnosticFact  `json:"model"`
	Quota           WorkerDiagnosticFact  `json:"quota"`
	FailureReceipts []PreflightReceiptRef `json:"failure_receipts,omitempty"`
}

// PreflightToolDependency reports read-only availability for a recognizable
// command binary referenced by acceptance checks.
type PreflightToolDependency struct {
	Tool string               `json:"tool"`
	Fact WorkerDiagnosticFact `json:"fact"`
}

// PreflightRepositoryCheck summarizes repository access, baseline availability,
// worktree storage health, and recognizable acceptance check tool dependencies.
type PreflightRepositoryCheck struct {
	Access          WorkerDiagnosticFact      `json:"access"`
	Baseline        WorkerDiagnosticFact      `json:"baseline"`
	WorktreeStorage WorkerDiagnosticFact      `json:"worktree_storage"`
	CheckTools      []PreflightToolDependency `json:"check_tools,omitempty"`
}

// PreflightProtectedWrite compares a normalized write declaration with a
// guardrail. A directory containing a protected entry is only a possible hit.
type PreflightProtectedWrite struct {
	WritePath     string `json:"write_path"`
	ProtectedPath string `json:"protected_path"`
	DirectoryOnly bool   `json:"directory_only,omitempty"`
}

// PreflightHostChecks describes the frozen verification plan. Validation has
// no candidate or execution receipt and cannot certify a command result.
type PreflightHostChecks struct {
	State                 string                `json:"state"`
	Authority             string                `json:"authority,omitempty"`
	Criteria              []string              `json:"criteria,omitempty"`
	RequiresLoopback      []string              `json:"requires_loopback,omitempty"`
	PostgresIPC           []string              `json:"postgres_ipc,omitempty"`
	CandidateVerification WorkerDiagnosticState `json:"candidate_verification"`
	NextStep              string                `json:"next_step"`
}

// PreflightExecutionBoundary keeps each task's declarations and target
// sandbox evidence together even when siblings select the same provider.
type PreflightExecutionBoundary struct {
	ChildKey               string                    `json:"child_key,omitempty"`
	VerificationOnly       bool                      `json:"verification_only,omitempty"`
	WriteScope             string                    `json:"write_scope"`
	ProtectedWrites        []PreflightProtectedWrite `json:"protected_writes,omitempty"`
	OmittedProtectedWrites int                       `json:"omitted_protected_writes,omitempty"`
	WriteNextStep          string                    `json:"write_next_step,omitempty"`
	SandboxMode            SandboxMode               `json:"sandbox_mode,omitempty"`
	WorkerSandbox          WorkerDiagnosticFact      `json:"worker_sandbox"`
	HostChecks             PreflightHostChecks       `json:"host_checks"`
}

// PreflightSiteSummary captures pre-dispatch evidence for one target node in a
// multi-site parent validation preview.
type PreflightSiteSummary struct {
	ExecutionBoundaries []PreflightExecutionBoundary `json:"execution_boundaries,omitempty"`
	Target              PreflightTarget              `json:"target"`
	Workers             []PreflightAgentCheck        `json:"workers,omitempty"`
	Reviewers           []PreflightAgentCheck        `json:"reviewers,omitempty"`
	Repository          PreflightRepositoryCheck     `json:"repository"`
}

// PreflightSummary is the unified read-only pre-dispatch preflight embedded in
// validation previews across local and cluster topologies.
type PreflightSummary struct {
	ExecutionBoundaries []PreflightExecutionBoundary `json:"execution_boundaries,omitempty"`
	Target              PreflightTarget              `json:"target"`
	Workers             []PreflightAgentCheck        `json:"workers,omitempty"`
	Reviewers           []PreflightAgentCheck        `json:"reviewers,omitempty"`
	Repository          PreflightRepositoryCheck     `json:"repository"`
	Sites               []PreflightSiteSummary       `json:"sites,omitempty"`
}

// PreflightPreviewRequest carries normalized validation context into a
// read-only host preflight collector.
type PreflightPreviewRequest struct {
	Spec      *FrozenSpec
	Parent    *ParentDefinition
	Repo      Repository
	Workspace bool
}
