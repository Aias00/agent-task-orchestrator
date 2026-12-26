package ports

// RuleEnforcementLevel orders deterministic rule compilation from strongest to weakest.
type RuleEnforcementLevel string

const (
	RuleMechanicalCheck      RuleEnforcementLevel = "mechanical_check"
	RuleStructuralConstraint RuleEnforcementLevel = "structural_constraint"
	RuleSystemPolicy         RuleEnforcementLevel = "system_policy"
	RuleTextGuidance         RuleEnforcementLevel = "text_rule"
)

// CompiledRule represents one organizational rule distilled from human
// rejections, rework, or verified fix drafts.
type CompiledRule struct {
	RuleID                string               `json:"rule_id"`
	Title                 string               `json:"title"`
	Level                 RuleEnforcementLevel `json:"level"`
	EnforcerRef           string               `json:"enforcer_ref,omitempty"`          // test/check/policy symbol
	WhyNotHigherLevel     string               `json:"why_not_higher_level,omitempty"`  // required for text_rule
	TextBody              string               `json:"text_body,omitempty"`             // thinned or omitted when mechanically guarded
	ThinnedToPointer      bool                 `json:"thinned_to_pointer,omitempty"`
	TargetModels          []string             `json:"target_models,omitempty"`         // empty => shared across CLAUDE/CODEX/GEMINI
	PassedOfflineReplay   bool                 `json:"passed_offline_replay"`
}

// DebtRatchetCheck enforces that existing violations may only stay flat or
// decrease while new code has zero tolerance.
type DebtRatchetCheck struct {
	RuleID             string `json:"rule_id"`
	BaselineViolations int    `json:"baseline_violations"`
	CurrentViolations  int    `json:"current_violations"`
	NewCodeViolations  int    `json:"new_code_violations"`
	Passed             bool   `json:"passed"`
	UpdatedBaseline    int    `json:"updated_baseline"`
	FailureReason      string `json:"failure_reason,omitempty"`
}

// MultiModelRuleProjection renders one authoritative rule source into
// model-specific rule files without semantic drift.
type MultiModelRuleProjection struct {
	ClaudeMD string `json:"claude_md"`
	CodexMD  string `json:"codex_md"`
	GeminiMD string `json:"gemini_md"`
}

// RuleHealthReport monitors hit counts vs human overrides so stale or noisy
// rules can be revised or retired (falsifiable governance).
type RuleHealthReport struct {
	RuleID         string  `json:"rule_id"`
	TotalHits      int     `json:"total_hits"`
	HumanOverrides int     `json:"human_overrides"`
	OverrideRate   float64 `json:"override_rate"`
	Action         string  `json:"action"` // "keep" | "review_or_retire"
}
