package contract

import (
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestPartitionFindingsAndAdvisoryRisks(t *testing.T) {
	findings := []ports.Finding{
		{ID: "f1", Severity: "blocker", File: "internal/auth/token.go", Lines: "L10-L20", Title: "Missing signature check"},
		{ID: "f2", Severity: "minor", File: "docs/readme.md", Lines: "L5", Title: "Clarify wording"},
		{ID: "f3", Severity: "nit", File: "internal/task/util.go", Lines: "L12", Title: "Prefer shorter var name"},
	}
	blocking, advisory := PartitionFindings(findings)
	if len(blocking) != 1 || blocking[0].ID != "f1" {
		t.Fatalf("blocking = %+v, want [f1]", blocking)
	}
	if len(advisory) != 2 || advisory[0].ID != "f2" || advisory[1].ID != "f3" {
		t.Fatalf("advisory = %+v, want [f2 f3]", advisory)
	}
	risk := AdvisoryFindingRisk(advisory[0])
	if !strings.Contains(risk, "[advisory/minor]") || !strings.Contains(risk, "docs/readme.md:L5") {
		t.Fatalf("advisory risk = %q", risk)
	}
}

func TestEffectiveAutoReviewRoundsAndAutoReworkLimitConfig(t *testing.T) {
	if got := EffectiveAutoReviewRounds(10, 0, 0); got != 10 {
		t.Fatalf("legacy unset auto_rework_limit = %d, want 10", got)
	}
	if got := EffectiveAutoReviewRounds(10, DefaultAutoReviewReworkCap, 0); got != 2 {
		t.Fatalf("2-round auto_rework_limit = %d, want 2", got)
	}
	if got := EffectiveAutoReviewRounds(10, DefaultAutoReviewReworkCap, 4); got != 4 {
		t.Fatalf("explicit human review_budget = %d, want 4", got)
	}

	// Omitting auto_rework_limit keeps normalized JSON identical to legacy specs.
	legacyDoc := ports.JSONDocument(`{"agent":{"kind":"codex"},"allowed_kinds":["codex"],"checklist":[],"design_docs":[],"max_review_rounds":10,"session_mode":"fresh_only"}`)
	legacyCfg, err := ReadFrozenReviewer(legacyDoc, SHA256(legacyDoc))
	if err != nil || legacyCfg.AutoReworkLimit != 0 {
		t.Fatalf("legacy frozen reviewer = %+v, err=%v", legacyCfg, err)
	}

	// Setting auto_rework_limit: 2 normalizes cleanly and round-trips through ReadFrozenReviewer.
	cappedCfg, doc, err := normalizeReviewer(object{
		"agent":             object{"kind": "codex"},
		"max_review_rounds": 10,
		"auto_rework_limit": 2,
	}, false, nil)
	if err != nil {
		t.Fatalf("normalize capped reviewer failed: %v", err)
	}
	if cappedCfg.AutoReworkLimit != 2 || doc["auto_rework_limit"] != 2 {
		t.Fatalf("capped reviewer = %+v, doc=%+v", cappedCfg, doc)
	}
	reloaded, err := ReadFrozenReviewer(cappedCfg.Document, cappedCfg.Digest)
	if err != nil || reloaded.AutoReworkLimit != 2 {
		t.Fatalf("reloaded capped reviewer = %+v, err=%v", reloaded, err)
	}
}

func TestSelectReviewDepthRiskTieringAndProviderConstraints(t *testing.T) {
	smallSafeDiff := ports.DiffView{
		Files: []ports.DiffFile{{Path: "web/workbench/src/components/button.tsx", Status: "M"}},
		Summary: ports.JSONDocument(`{"lines_added":12,"lines_deleted":4}`),
	}
	sensitiveDiff := ports.DiffView{
		Files: []ports.DiffFile{
			{Path: "internal/transport/auth/auth.go", Status: "M"},
			{Path: "internal/webhook/feishu.go", Status: "M"},
		},
		Summary: ports.JSONDocument(`{"lines_added":20,"lines_deleted":5}`),
	}
	largeDiff := ports.DiffView{
		Files:   []ports.DiffFile{{Path: "internal/presentation/status.go", Status: "M"}},
		Summary: ports.JSONDocument(`{"lines_added":350,"lines_deleted":90}`),
	}

	// Standard safe diff uses "high".
	std := SelectReviewDepth(ports.AgentSelection{Kind: ports.ProviderCodex}, smallSafeDiff)
	if std.Tier != "standard" || std.Effort != "high" {
		t.Fatalf("standard codex depth = %+v", std)
	}

	// Sensitive path escalates Codex to "xhigh" and Claude to "max".
	deepCodex := SelectReviewDepth(ports.AgentSelection{Kind: ports.ProviderCodex}, sensitiveDiff)
	if deepCodex.Tier != "deep" || deepCodex.Effort != "xhigh" || !slices.Contains(deepCodex.Reasons, "sensitive_path") || len(deepCodex.SensitivePaths) != 2 {
		t.Fatalf("deep codex depth = %+v", deepCodex)
	}
	deepClaude := SelectReviewDepth(ports.AgentSelection{Kind: ports.ProviderClaude}, sensitiveDiff)
	if deepClaude.Tier != "deep" || deepClaude.Effort != "max" {
		t.Fatalf("deep claude depth = %+v", deepClaude)
	}

	// Large diff escalates to deep even on non-sensitive paths.
	deepLarge := SelectReviewDepth(ports.AgentSelection{Kind: ports.ProviderCodex}, largeDiff)
	if deepLarge.Tier != "deep" || deepLarge.Effort != "xhigh" || !slices.Contains(deepLarge.Reasons, "large_diff_lines") {
		t.Fatalf("large diff depth = %+v", deepLarge)
	}

	// Explicit effort override is preserved verbatim.
	explicit := "low"
	overridden := SelectReviewDepth(ports.AgentSelection{Kind: ports.ProviderCodex, Effort: &explicit}, sensitiveDiff)
	if !overridden.Overridden || overridden.Effort != "low" {
		t.Fatalf("override depth = %+v", overridden)
	}

	// codex_acpx MUST NOT receive an effort flag.
	acpx := SelectReviewDepth(ports.AgentSelection{Kind: ports.ProviderACPX}, sensitiveDiff)
	if acpx.Effort != "" {
		t.Fatalf("acpx must not set effort, got %+v", acpx)
	}
}
