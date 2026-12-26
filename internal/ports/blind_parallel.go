package ports

// BlindParallelMember declares one isolated participant in a blind_parallel group.
type BlindParallelMember struct {
	MemberID string         `json:"member_id"`
	Agent    AgentSelection `json:"agent"`
	Worktree string         `json:"worktree,omitempty"`
}

// BlindParallelGroup configures a sibling group sharing the same original prompt
// and base commit while keeping each member's drafts, worktree, trace, and review
// strictly invisible to other members.
type BlindParallelGroup struct {
	GroupID            string                `json:"group_id"`
	OriginalPrompt     string                `json:"original_prompt"`
	BaseCommit         GitOID                `json:"base_commit"`
	BackgroundFacts    []string              `json:"background_facts,omitempty"`
	Members            []BlindParallelMember `json:"members"`
	RequireHeteroModel bool                  `json:"require_hetero_model,omitempty"`
}

// BlindParallelDispatchEnvelope is the isolated input handed to one blind sibling.
// It explicitly excludes coordinator drafts and sibling artifacts.
type BlindParallelDispatchEnvelope struct {
	GroupID                  string   `json:"group_id"`
	MemberID                 string   `json:"member_id"`
	OriginalPrompt           string   `json:"original_prompt"`
	BaseCommit               GitOID   `json:"base_commit"`
	BackgroundFacts          []string `json:"background_facts,omitempty"`
	IsolatedFromSiblings     bool     `json:"isolated_from_siblings"`
	CoordinatorDraftExcluded bool     `json:"coordinator_draft_excluded"`
}

// BlindParallelProposal represents one settled member's candidate conclusions
// paired with verifiable host check evidence.
type BlindParallelProposal struct {
	MemberID            string         `json:"member_id"`
	Provider            ProviderKind   `json:"provider"`
	HostChecksPassed    bool           `json:"host_checks_passed"`
	CheckReceiptIDs     []string       `json:"check_receipt_ids,omitempty"`
	Claims              []BlindClaim   `json:"claims"`
}

// BlindClaim is one discrete recommendation or design claim from a member.
type BlindClaim struct {
	Topic       string `json:"topic"`
	Position    string `json:"position"`
	Speculative bool   `json:"speculative,omitempty"`
	EvidenceRef string `json:"evidence_ref,omitempty"`
	Verified    bool   `json:"verified,omitempty"`
}

// BlindVerdictItem records one judged decision with its supporting evidence or reason.
type BlindVerdictItem struct {
	Topic       string   `json:"topic"`
	Position    string   `json:"position,omitempty"`
	Members     []string `json:"members,omitempty"`
	EvidenceRef string   `json:"evidence_ref,omitempty"`
	Reason      string   `json:"reason"`
}

// BlindParallelVerdict is produced by a read-only judge node comparing settled
// blind_parallel proposals against host evidence.
type BlindParallelVerdict struct {
	GroupID                string             `json:"group_id"`
	ReadOnlyJudge          bool               `json:"read_only_judge"`
	AgreedItems            []BlindVerdictItem `json:"agreed_items,omitempty"`
	AdoptedItems           []BlindVerdictItem `json:"adopted_items,omitempty"`
	RejectedItems          []BlindVerdictItem `json:"rejected_items,omitempty"`
	EscalatedDisagreements []BlindVerdictItem `json:"escalated_disagreements,omitempty"`
}

// ReadOnlyAdvisorRequest invokes a zero-write advisor (e.g. copy/UX review or
// architecture blind-spot review) whose suggestions must be verified against
// live code/facts before adoption.
type ReadOnlyAdvisorRequest struct {
	Purpose         string         `json:"purpose"` // "copy_ux" | "architecture_blindspot"
	TargetAudience  string         `json:"target_audience,omitempty"`
	Goal            string         `json:"goal"`
	CurrentMaterial string         `json:"current_material"`
	Agent           AgentSelection `json:"agent"`
	Sandbox         SandboxPolicy  `json:"sandbox"`
	CommitRequested bool           `json:"commit_requested,omitempty"`
	PushRequested   bool           `json:"push_requested,omitempty"`
}

// AdvisorSuggestion represents one recommendation returned by a read-only advisor.
type AdvisorSuggestion struct {
	ID                       string `json:"id"`
	Summary                  string `json:"summary"`
	Speculative              bool   `json:"speculative,omitempty"`
	RequiresHostVerification bool   `json:"requires_host_verification"`
	VerificationStatus       string `json:"verification_status"` // "unverified" | "verified_adopted" | "rejected_inaccurate"
	VerificationNote         string `json:"verification_note,omitempty"`
}
