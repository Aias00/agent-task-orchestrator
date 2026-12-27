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
// supports a preflight diagnostic fact.
type PreflightReceiptRef struct {
	Kind    string               `json:"kind"`
	Fact    WorkerDiagnosticFact `json:"fact"`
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

// PreflightSiteSummary captures pre-dispatch evidence for one target node in a
// multi-site parent validation preview.
type PreflightSiteSummary struct {
	Target     PreflightTarget          `json:"target"`
	Workers    []PreflightAgentCheck    `json:"workers,omitempty"`
	Reviewers  []PreflightAgentCheck    `json:"reviewers,omitempty"`
	Repository PreflightRepositoryCheck `json:"repository"`
}

// PreflightSummary is the unified read-only pre-dispatch preflight embedded in
// validation previews across local and cluster topologies.
type PreflightSummary struct {
	Target     PreflightTarget          `json:"target"`
	Workers    []PreflightAgentCheck    `json:"workers,omitempty"`
	Reviewers  []PreflightAgentCheck    `json:"reviewers,omitempty"`
	Repository PreflightRepositoryCheck `json:"repository"`
	Sites      []PreflightSiteSummary   `json:"sites,omitempty"`
}

// PreflightPreviewRequest carries normalized validation context into a
// read-only host preflight collector.
type PreflightPreviewRequest struct {
	Spec      *FrozenSpec
	Parent    *ParentDefinition
	Repo      Repository
	Workspace bool
}
