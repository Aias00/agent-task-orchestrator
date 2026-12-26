package contract_test

import (
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func TestRuleCompilerHierarchyDebtRatchetAndMultiModelProjection(t *testing.T) {
	// Mechanical check thins verbose prose to a one-line pointer.
	mech, err := contract.CompileDecisionToRule(ports.CompiledRule{
		RuleID:              "R-001",
		Title:               "No unredacted host paths in public surfaces",
		Level:               ports.RuleMechanicalCheck,
		EnforcerRef:         "TestPublicSurfaceRedactsHostPaths",
		TextBody:            "Long prose that should be thinned automatically...",
		PassedOfflineReplay: true,
	})
	if err != nil {
		t.Fatalf("CompileDecisionToRule(mechanical) failed: %v", err)
	}
	if !mech.ThinnedToPointer || !strings.Contains(mech.TextBody, "TestPublicSurfaceRedactsHostPaths") {
		t.Fatalf("expected mechanical rule to thin to pointer, got %+v", mech)
	}

	// Text rule without justification why higher enforcement cannot work must be rejected.
	if _, err := contract.CompileDecisionToRule(ports.CompiledRule{
		RuleID:   "R-002",
		Title:    "Keep PR titles concise",
		Level:    ports.RuleTextGuidance,
		TextBody: "Write clear titles.",
	}); err == nil {
		t.Fatal("expected text rule without WhyNotHigherLevel to be rejected")
	}

	textRule, err := contract.CompileDecisionToRule(ports.CompiledRule{
		RuleID:            "R-002",
		Title:             "Natural UI copy tone",
		Level:             ports.RuleTextGuidance,
		WhyNotHigherLevel: "Tone clarity cannot be mechanically judged by static analysis.",
		TextBody:          "Keep empty-state copy short and jargon-free.",
		TargetModels:      []string{"claude", "gemini"},
	})
	if err != nil {
		t.Fatalf("valid text rule rejected: %v", err)
	}

	// Debt ratchet: shrinking debt updates baseline; any new-code violation fails immediately.
	ratchetOK := contract.EvaluateDebtRatchet("R-001", 10, 7, 0)
	if !ratchetOK.Passed || ratchetOK.UpdatedBaseline != 7 {
		t.Fatalf("ratchet should tighten baseline to 7: %+v", ratchetOK)
	}
	ratchetNewFail := contract.EvaluateDebtRatchet("R-001", 10, 8, 1)
	if ratchetNewFail.Passed {
		t.Fatalf("new code violation must fail zero-tolerance ratchet: %+v", ratchetNewFail)
	}
	ratchetGrowFail := contract.EvaluateDebtRatchet("R-001", 7, 8, 0)
	if ratchetGrowFail.Passed {
		t.Fatalf("growing existing debt must fail ratchet: %+v", ratchetGrowFail)
	}

	// Single source projects cleanly to CLAUDE.md / CODEX.md / GEMINI.md.
	proj := contract.ProjectMultiModelRules([]ports.CompiledRule{mech, textRule})
	if !strings.Contains(proj.ClaudeMD, "R-001") || !strings.Contains(proj.ClaudeMD, "R-002") {
		t.Fatalf("CLAUDE.md projection missing expected rules: %s", proj.ClaudeMD)
	}
	if !strings.Contains(proj.CodexMD, "R-001") || strings.Contains(proj.CodexMD, "R-002") {
		t.Fatalf("CODEX.md should include shared R-001 only: %s", proj.CodexMD)
	}
	if !strings.Contains(proj.GeminiMD, "R-001") || !strings.Contains(proj.GeminiMD, "R-002") {
		t.Fatalf("GEMINI.md projection missing expected rules: %s", proj.GeminiMD)
	}

	// Falsifiable rule health flags high human override rate for revision/retirement.
	noisy := contract.EvaluateRuleHealth("R-002", 20, 9, 5, 0.30)
	if noisy.Action != "review_or_retire" {
		t.Fatalf("expected review_or_retire for 45%% override rate, got %+v", noisy)
	}
}
