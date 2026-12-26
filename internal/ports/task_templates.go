package ports

// TaskTemplateKind enumerates the five reusable task template categories.
type TaskTemplateKind string

const (
	TemplateBugfix   TaskTemplateKind = "bugfix"
	TemplateFeature  TaskTemplateKind = "feature"
	TemplateReview   TaskTemplateKind = "review"
	TemplateRefactor TaskTemplateKind = "refactor"
	TemplateRelease  TaskTemplateKind = "release"
)

// RoleProfile describes an abstract capability profile decoupled from specific
// model vendors so templates remain portable across local subscriptions.
type RoleProfile string

const (
	RoleCoordinatorVisual RoleProfile = "coordinator_visual"
	RoleReadOnlyAdvisor   RoleProfile = "readonly_advisor"
	RoleRigorousBackend   RoleProfile = "rigorous_backend"
	RoleIndependentReview RoleProfile = "independent_review"
	RoleBrowserAutomation RoleProfile = "browser_automation"
)

// TaskTemplateProvenance identifies the immutable source, version, and digest
// of an expanded template contract.
type TaskTemplateProvenance struct {
	TemplateID string           `json:"template_id"`
	Kind       TaskTemplateKind `json:"kind"`
	Version    string           `json:"version"`
	Digest     SHA256           `json:"digest"`
}

// TaskTemplateFieldStatus records one structured input field, distinguishing
// already-known facts from missing or conflicting inputs that need clarification.
type TaskTemplateFieldStatus struct {
	Field   string `json:"field"`
	Status  string `json:"status"` // "resolved" | "missing" | "conflict"
	Source  string `json:"source,omitempty"`
	Value   string `json:"value,omitempty"`
	Message string `json:"message,omitempty"`
}

// TaskTemplateChildInput describes one child node when expanding a parent DAG template.
type TaskTemplateChildInput struct {
	ChildKey   string      `json:"child_key"`
	DependsOn  []string    `json:"depends_on,omitempty"`
	Role       RoleProfile `json:"role,omitempty"`
	Objective  string      `json:"objective"`
	Scope      string      `json:"scope,omitempty"`
	Checks     [][]string  `json:"checks,omitempty"`
	CheckFiles []string    `json:"check_files,omitempty"`
}

// TaskTemplateExpandRequest supplies structured inputs, prefilled repo/task
// facts, and local role-to-agent mappings to preview a standard ATO contract.
type TaskTemplateExpandRequest struct {
	Kind                      TaskTemplateKind               `json:"kind"`
	Version                   string                         `json:"version,omitempty"`
	Repo                      string                         `json:"repo,omitempty"`
	BaseRef                   string                         `json:"base_ref,omitempty"`
	Objective                 string                         `json:"objective,omitempty"`
	Scope                     string                         `json:"scope,omitempty"`
	Authorization             string                         `json:"authorization,omitempty"`
	Checks                    [][]string                     `json:"checks,omitempty"`
	CheckFiles                []string                       `json:"check_files,omitempty"`
	ManualAcceptanceNote      string                         `json:"manual_acceptance_note,omitempty"`
	MaxParallel               int                            `json:"max_parallel,omitempty"`
	Children                  []TaskTemplateChildInput       `json:"children,omitempty"`
	PrefilledFacts            map[string]string              `json:"prefilled_facts,omitempty"`
	RoleBindings              map[RoleProfile]AgentSelection `json:"role_bindings,omitempty"`
	AvailableAdapters         []string                       `json:"available_adapters,omitempty"`
	RequestPushOnCompletion   bool                           `json:"request_push_on_completion,omitempty"`
	RequestCommitOnCompletion bool                           `json:"request_commit_on_completion,omitempty"`
}

// TaskTemplatePermissionSummary explicitly lists what permissions an expanded
// template grants and what high-risk permissions remain denied.
type TaskTemplatePermissionSummary struct {
	NetworkAccess      bool     `json:"network_access"`
	CommitOnCompletion bool     `json:"commit_on_completion"`
	PushOnCompletion   bool     `json:"push_on_completion"`
	DeniedCapabilities []string `json:"denied_capabilities,omitempty"`
}

// TaskTemplateExpandPreview shows the deterministically expanded standard
// contract, resolved role mappings, checks, permissions, and any clarifications
// still required before freezing.
type TaskTemplateExpandPreview struct {
	Provenance            TaskTemplateProvenance        `json:"provenance"`
	ParentDAG             bool                          `json:"parent_dag"`
	SpecDocument          JSONDocument                  `json:"spec_document,omitempty"`
	Fields                []TaskTemplateFieldStatus     `json:"fields"`
	ClarificationsNeeded  []TaskTemplateFieldStatus     `json:"clarifications_needed,omitempty"`
	ResolvedRoles         map[RoleProfile]AgentSelection `json:"resolved_roles"`
	CheckCommands         [][]string                    `json:"check_commands,omitempty"`
	CheckFiles            []string                      `json:"check_files,omitempty"`
	ManualAcceptanceItems []string                      `json:"manual_acceptance_items,omitempty"`
	Permissions           TaskTemplatePermissionSummary `json:"permissions"`
	ChildKeys             []string                      `json:"child_keys,omitempty"`
	Dependencies          map[string][]string           `json:"dependencies,omitempty"`
	ReadyToFreeze         bool                          `json:"ready_to_freeze"`
}

// TaskTemplateVersionDiff highlights structural changes between two template
// previews without mutating any already-frozen tasks.
type TaskTemplateVersionDiff struct {
	FromVersion       string   `json:"from_version"`
	ToVersion         string   `json:"to_version"`
	RolesChanged      []string `json:"roles_changed,omitempty"`
	DependenciesDiff  []string `json:"dependencies_diff,omitempty"`
	ChecksAdded       []string `json:"checks_added,omitempty"`
	ChecksRemoved     []string `json:"checks_removed,omitempty"`
	CheckFilesAdded   []string `json:"check_files_added,omitempty"`
	CheckFilesRemoved []string `json:"check_files_removed,omitempty"`
	PermissionsDiff   []string `json:"permissions_diff,omitempty"`
}
