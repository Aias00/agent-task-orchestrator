package contract

import (
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

const (
	// DefaultAutoReviewReworkCap bounds automatic review-rework rounds before
	// escalating to a human review_budget decision card.
	DefaultAutoReviewReworkCap = 2

	LargeDiffLineThreshold = 400
	LargeDiffFileThreshold = 15
)

var sensitivePathTokens = []string{
	// Authentication, permissions, credentials, and policy gates.
	"auth", "login", "permission", "rbac", "grant", "token", "secret", "credential", "oauth", "session", "policy",
	// Money, billing, pricing, and quota accounting.
	"billing", "payment", "invoice", "price", "pricing", "money", "ledger", "wallet", "quota",
	// Outbound messaging, webhooks, and external writes.
	"webhook", "feishu", "notify", "notification", "email", "sms", "outbound",
	// Core persistence and schema migrations.
	"migration", "schema", "sqlite", "postgres",
	// Git publication, landing, and release automation.
	"land", "publish", "release", "deploy",
}

// IsBlockingFinding reports whether a review finding blocks acceptance/shipping.
// Only "blocker" findings block; "major", "minor", and "nit" are advisory.
func IsBlockingFinding(f ports.Finding) bool {
	return f.Severity == "blocker"
}

// PartitionFindings separates blocking findings from advisory/nit findings
// while preserving original order.
func PartitionFindings(findings []ports.Finding) (blocking []ports.Finding, advisory []ports.Finding) {
	for _, f := range findings {
		if IsBlockingFinding(f) {
			blocking = append(blocking, f)
		} else {
			advisory = append(advisory, f)
		}
	}
	return blocking, advisory
}

// AdvisoryFindingRisk formats a non-blocking review finding as a concise
// ExecutionResult risk entry so advisory feedback is retained without blocking.
func AdvisoryFindingRisk(f ports.Finding) string {
	sev := f.Severity
	if sev == "" {
		sev = "advisory"
	}
	loc := f.File
	if f.Lines != "" {
		loc += ":" + f.Lines
	}
	if loc != "" {
		return fmt.Sprintf("[advisory/%s] %s %s", sev, loc, strings.TrimSpace(f.Title))
	}
	return fmt.Sprintf("[advisory/%s] %s", sev, strings.TrimSpace(f.Title))
}

// EffectiveAutoReviewRounds computes the review round limit for a run. An
// explicit review_budget granted by a human overrides the auto rework cap;
// otherwise an optional auto_rework_limit caps automatic rounds below MaxRounds.
func EffectiveAutoReviewRounds(maxRounds, autoReworkLimit, reviewBudget int) int {
	if reviewBudget > 0 {
		return reviewBudget
	}
	limit := max(1, maxRounds)
	if autoReworkLimit > 0 && autoReworkLimit < limit {
		return autoReworkLimit
	}
	return limit
}

// SelectReviewDepth chooses the risk-tiered reasoning depth for a review turn.
// Explicit agent.Effort overrides are preserved, and codex_acpx never receives
// an effort flag because ACPX rejects custom effort configuration.
func SelectReviewDepth(agent ports.AgentSelection, diff ports.DiffView) ports.ReviewDepthDecision {
	if agent.Effort != nil && *agent.Effort != "" {
		return ports.ReviewDepthDecision{
			Tier:       "override",
			Effort:     *agent.Effort,
			Overridden: true,
		}
	}
	if agent.Kind == ports.ProviderACPX {
		return ports.ReviewDepthDecision{Tier: "standard"}
	}
	sensitive := matchedSensitivePaths(diff.Files)
	lines := totalDiffLines(diff)
	var reasons []string
	if len(sensitive) > 0 {
		reasons = append(reasons, "sensitive_path")
	}
	if lines >= LargeDiffLineThreshold {
		reasons = append(reasons, "large_diff_lines")
	}
	if len(diff.Files) >= LargeDiffFileThreshold || diff.Truncated {
		reasons = append(reasons, "large_diff_files")
	}
	if len(reasons) == 0 {
		return ports.ReviewDepthDecision{
			Tier:   "standard",
			Effort: "high",
		}
	}
	effort := "xhigh"
	if agent.Kind == ports.ProviderClaude {
		effort = "max"
	}
	return ports.ReviewDepthDecision{
		Tier:           "deep",
		Effort:         effort,
		Reasons:        reasons,
		SensitivePaths: sensitive,
	}
}

func matchedSensitivePaths(files []ports.DiffFile) []string {
	var out []string
	for _, f := range files {
		if isSensitiveDiffPath(f.Path) {
			out = append(out, f.Path)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func isSensitiveDiffPath(p string) bool {
	clean := strings.ToLower(path.Clean(strings.TrimSpace(p)))
	if clean == "" || clean == "." {
		return false
	}
	parts := strings.FieldsFunc(clean, func(r rune) bool {
		return r == '/' || r == '_' || r == '-' || r == '.'
	})
	for _, part := range parts {
		if slices.Contains(sensitivePathTokens, part) {
			return true
		}
	}
	return false
}

func totalDiffLines(diff ports.DiffView) int {
	if len(diff.Summary) > 0 {
		var s struct {
			LinesAdded   int `json:"lines_added"`
			LinesDeleted int `json:"lines_deleted"`
		}
		if json.Unmarshal(diff.Summary, &s) == nil && (s.LinesAdded > 0 || s.LinesDeleted > 0) {
			return s.LinesAdded + s.LinesDeleted
		}
	}
	total := 0
	for _, f := range diff.Files {
		if f.Added != nil {
			total += *f.Added
		}
		if f.Deleted != nil {
			total += *f.Deleted
		}
	}
	return total
}
