package contract_test

import (
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestBlindParallelIsolationAndJudgeVerdict(t *testing.T) {
	group := ports.BlindParallelGroup{
		GroupID:            "bp-auth-design",
		OriginalPrompt:     "Design session token rotation without breaking existing CLI clients.",
		BaseCommit:         ports.GitOID(strings.Repeat("a", 40)),
		BackgroundFacts:    []string{"Local SQLite and cluster PostgreSQL both exist."},
		RequireHeteroModel: true,
		Members: []ports.BlindParallelMember{
			{MemberID: "claude-plan", Agent: ports.AgentSelection{Kind: ports.ProviderClaude}, Worktree: "/wt/claude"},
			{MemberID: "codex-plan", Agent: ports.AgentSelection{Kind: ports.ProviderCodex}, Worktree: "/wt/codex"},
		},
	}

	envelopes, err := contract.PrepareBlindParallelDispatches(group)
	if err != nil {
		t.Fatalf("PrepareBlindParallelDispatches failed: %v", err)
	}
	if len(envelopes) != 2 {
		t.Fatalf("len(envelopes) = %d, want 2", len(envelopes))
	}
	for _, env := range envelopes {
		if !env.IsolatedFromSiblings || !env.CoordinatorDraftExcluded {
			t.Fatalf("blind envelope violated isolation flags: %+v", env)
		}
		if env.OriginalPrompt != group.OriginalPrompt {
			t.Fatalf("blind envelope altered original prompt: %+v", env)
		}
	}

	// Shared worktree or homogeneous providers when RequireHeteroModel=true must fail.
	badSharedWT := group
	badSharedWT.Members = []ports.BlindParallelMember{
		{MemberID: "m1", Agent: ports.AgentSelection{Kind: ports.ProviderClaude}, Worktree: "/wt/same"},
		{MemberID: "m2", Agent: ports.AgentSelection{Kind: ports.ProviderCodex}, Worktree: "/wt/same"},
	}
	if _, err := contract.PrepareBlindParallelDispatches(badSharedWT); err == nil {
		t.Fatal("expected shared worktree across blind siblings to be rejected")
	}

	// Judge compares settled proposals against host evidence.
	verdict := contract.JudgeBlindParallelGroup(group.GroupID, []ports.BlindParallelProposal{
		{
			MemberID:         "claude-plan",
			Provider:         ports.ProviderClaude,
			HostChecksPassed: true,
			Claims: []ports.BlindClaim{
				{Topic: "schema_compat", Position: "Keep additive columns only", Verified: true},
				{Topic: "token_ttl", Position: "Use 24h TTL", Verified: true},
				{Topic: "cache_layer", Position: "Add Redis cluster", Speculative: true, Verified: false},
			},
		},
		{
			MemberID:         "codex-plan",
			Provider:         ports.ProviderCodex,
			HostChecksPassed: true,
			Claims: []ports.BlindClaim{
				{Topic: "schema_compat", Position: "keep additive columns only", Verified: true},
				{Topic: "token_ttl", Position: "Use 1h TTL with refresh", Verified: true},
				{Topic: "audit_index", Position: "Index token_hash on sqlite+pg", Verified: true, EvidenceRef: "rcpt-sql-1"},
			},
		},
	})
	if !verdict.ReadOnlyJudge {
		t.Fatal("judge verdict must be read-only")
	}
	if len(verdict.AgreedItems) != 1 || verdict.AgreedItems[0].Topic != "schema_compat" {
		t.Fatalf("expected 1 agreed item on schema_compat, got %+v", verdict.AgreedItems)
	}
	if len(verdict.AdoptedItems) != 1 || verdict.AdoptedItems[0].Topic != "audit_index" {
		t.Fatalf("expected 1 adopted verified insight on audit_index, got %+v", verdict.AdoptedItems)
	}
	if len(verdict.RejectedItems) != 1 || verdict.RejectedItems[0].Topic != "cache_layer" {
		t.Fatalf("expected unverified speculative claim rejected, got %+v", verdict.RejectedItems)
	}
	if len(verdict.EscalatedDisagreements) != 1 || verdict.EscalatedDisagreements[0].Topic != "token_ttl" {
		t.Fatalf("expected verified disagreement on token_ttl escalated to human, got %+v", verdict.EscalatedDisagreements)
	}
}

func TestReadOnlyAdvisorBoundariesAndVerificationGate(t *testing.T) {
	netFalse := false
	req := ports.ReadOnlyAdvisorRequest{
		Purpose:         "copy_ux",
		Goal:            "Improve empty-state copy on task surface",
		CurrentMaterial: "No items found.",
		Agent:           ports.AgentSelection{Kind: ports.ProviderAGY},
		Sandbox:         ports.SandboxPolicy{Mode: ports.SandboxReadOnly, NetworkAccess: &netFalse},
	}
	if err := contract.ValidateReadOnlyAdvisorRequest(req); err != nil {
		t.Fatalf("valid read-only advisor request rejected: %v", err)
	}

	// Any write or push capability must be forbidden.
	writeReq := req
	writeReq.Sandbox.Mode = ports.SandboxWorkspaceWrite
	if err := contract.ValidateReadOnlyAdvisorRequest(writeReq); err == nil {
		t.Fatal("expected workspace-write advisor request to be forbidden")
	}

	gated := contract.GateAdvisorSuggestions(
		[]ports.AdvisorSuggestion{
			{ID: "s1", Summary: "Shorten button label to 'Retry check'"},
			{ID: "s2", Summary: "Promise automatic remote push on click", Speculative: true},
			{ID: "s3", Summary: "Reorder secondary badge"},
		},
		map[string]bool{"s1": true, "s2": false},
		map[string]string{"s1": "Matches actual button behavior", "s2": "False promise: ATO never auto-pushes"},
	)
	if gated[0].VerificationStatus != "verified_adopted" || gated[1].VerificationStatus != "rejected_inaccurate" || gated[2].VerificationStatus != "unverified" {
		t.Fatalf("unexpected verification gating: %+v", gated)
	}
}
