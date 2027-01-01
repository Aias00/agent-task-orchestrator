package contract

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// Coverage is carried in the existing checked_items strings. Keep the parser
// tolerant for historical pages, and enforce completeness only on new turns.
type ReviewCheck struct {
	CriterionID       string `json:"criterion_id,omitempty"`
	PreviousFindingID string `json:"previous_finding_id,omitempty"`
	Disposition       string `json:"disposition,omitempty"`
	Rule              string `json:"rule"`
	Original          string `json:"original"`
	Variant           string `json:"variant"`
}

func ParseReviewCheck(text string) (ReviewCheck, bool) {
	var c ReviewCheck
	lines := strings.Split(strings.TrimSpace(text), "\n")
	if len(lines) != 4 {
		return c, false
	}
	h := strings.Fields(lines[0])
	switch {
	case len(h) == 2 && h[0] == "criterion" && ValidToken(h[1]):
		c.CriterionID = h[1]
	case len(h) == 3 && h[0] == "recheck" && ValidToken(h[1]) && slices.Contains([]string{"resolved", "unresolved", "variant", "unverified"}, h[2]):
		c.PreviousFindingID, c.Disposition = h[1], h[2]
	default:
		return c, false
	}
	c.Rule = coverageLine(lines[1], "rule ")
	c.Original = coverageLine(lines[2], "original ")
	c.Variant = coverageLine(lines[3], "variant ")
	return c, c.Rule != "" && c.Original != "" && c.Variant != ""
}

func coverageLine(line, prefix string) string {
	text, ok := strings.CutPrefix(strings.TrimSpace(line), prefix)
	if !ok {
		return ""
	}
	return strings.TrimSpace(text)
}

// The two final lines of a blocker define repeatable cases. Historical
// findings can lack these labels and must keep their original required_fix.
func repairCases(f ports.Finding) (string, string, bool) {
	lines := strings.Split(strings.TrimSpace(f.RequiredFix), "\n")
	n := len(lines)
	if n < 3 || strings.TrimSpace(strings.Join(lines[:n-2], "\n")) == "" {
		return "", "", false
	}
	a, b := coverageLine(lines[n-2], "original "), coverageLine(lines[n-1], "variant ")
	return a, b, a != "" && b != "" && a != b && !strings.Contains(a, " | ") && !strings.Contains(b, " | ")
}

func validCaseReport(text, scenario string) bool {
	actual, evidence, ok := strings.Cut(text, " | ")
	return ok && actual == scenario && strings.TrimSpace(evidence) != ""
}

// ValidateReviewScope runs before either a single or member verdict is saved.
// A malformed report is rejected, never rewritten into an approval.
func ValidateReviewScope(v *ports.ReviewVerdict, criteria []ports.Criterion, previous []ports.Finding, paths []string) error {
	return ValidateReviewScopeWithFiles(v, criteria, previous, paths, nil)
}

// ValidateReviewScopeWithFiles also checks new targets against the reviewed
// worktree. A later repair can intentionally remove a previously frozen file.
func ValidateReviewScopeWithFiles(v *ports.ReviewVerdict, criteria []ports.Criterion, previous []ports.Finding, paths []string, exists func(string) bool) error {
	required := make(map[string]bool)
	for _, c := range criteria {
		required[c.ID] = true
	}
	old := map[string]ports.Finding{}
	for _, f := range previous {
		if IsBlockingFinding(f) {
			old[f.ID] = f
		}
	}
	pending := map[repairPath]string{}
	exceptions := map[string][]repairPath{}
	for _, f := range v.Findings {
		if _, known := old[f.ID]; known || !IsBlockingFinding(f) {
			continue
		}
		targets, err := newRepairPaths(f)
		if err != nil {
			return err
		}
		if len(old) > 0 {
			if err := reviewException(f, required, paths); err != nil {
				return err
			}
			exceptions[f.ID] = targets
		}
		for i, path := range targets {
			file, _, _ := strings.Cut(path.target, "#")
			if exists != nil && !exists(file) {
				return fmt.Errorf("blocker %s:%d must name an existing source, test or caller file in this product", f.ID, i+1)
			}
			if prior := pending[path]; prior != "" {
				return fmt.Errorf("duplicate failure path in %s and %s", prior, f.ID)
			}
			pending[path] = fmt.Sprintf("%s:%d", f.ID, i+1)
		}
	}
	if len(old) == 0 {
		if v.Verdict == "blocked" {
			return nil
		}
		for _, text := range v.CheckedItems {
			c, ok := ParseReviewCheck(text)
			if !ok || !required[c.CriterionID] {
				return fmt.Errorf("expected one four-line criterion entry per frozen criterion, with no duplicates")
			}
			delete(required, c.CriterionID)
		}
		for _, c := range criteria {
			if required[c.ID] {
				return fmt.Errorf("missing criterion %s", c.ID)
			}
		}
		return matchRepairPaths(v, pending, exists)
	}
	failures := map[string][]string{}
	checks := map[string]ReviewCheck{}
	hasGap := false
	for _, text := range v.CheckedItems {
		c, ok := ParseReviewCheck(text)
		id := c.PreviousFindingID
		if !ok || old[id].ID == "" || checks[id].Disposition != "" {
			return fmt.Errorf("expected a four-line recheck for each previous blocker exactly once, no extra checks")
		}
		if c.Disposition == "unverified" {
			if v.Verdict != "blocked" || v.Assessments == nil || len(v.Assessments.MissingEvidence) == 0 {
				return fmt.Errorf("unverified recheck %s requires a blocked verdict and assessments.missing_evidence", id)
			}
			hasGap = true
		}
		a, b, fixed := repairCases(old[id])
		if !fixed && c.Disposition == "variant" {
			return fmt.Errorf("legacy recheck %s has no fixed variant. Report only remaining failures of the original required_fix as unresolved", id)
		}
		if fixed && (!validCaseReport(c.Original, a) || !validCaseReport(c.Variant, b)) {
			return fmt.Errorf("recheck %s must copy both case names exactly from required_fix, followed by ' | ' and the observed evidence", id)
		}
		remaining, err := recheckFailures(old[id], c, exceptions)
		if err != nil {
			return err
		}
		failures[id] = remaining
		checks[id] = c
	}
	for _, f := range previous {
		if !IsBlockingFinding(f) {
			continue
		}
		if _, ok := checks[f.ID]; !ok {
			return fmt.Errorf("missing recheck %s", f.ID)
		}
	}
	if v.Verdict == "blocked" && !hasGap && !slices.ContainsFunc(v.Findings, IsBlockingFinding) {
		return fmt.Errorf("blocked recheck requires an unverified case or a substantiated blocker")
	}
	for _, f := range v.Findings {
		if !IsBlockingFinding(f) {
			continue
		}
		if prev, ok := old[f.ID]; ok {
			if len(failures[f.ID]) == 0 {
				return fmt.Errorf("blocker %s conflicts with its recheck disposition", f.ID)
			}
			if prev.File != f.File || prev.Category != f.Category || prev.Title != f.Title || prev.RequiredFix != f.RequiredFix {
				return fmt.Errorf("blocker %s must retain file, category, title and required_fix. Report a different issue separately", f.ID)
			}
			header, detail, ok := strings.Cut(strings.TrimSpace(f.Evidence), "\n")
			want := "remaining " + strings.Join(failures[f.ID], ",")
			if !ok || header != want || strings.TrimSpace(detail) == "" {
				return fmt.Errorf("blocker %s evidence must start with %q on its own line followed by failure evidence", f.ID, want)
			}
			delete(checks, f.ID)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(checks)) {
		if len(failures[id]) > 0 {
			return fmt.Errorf("recheck %s requires a matching blocker with the same ID", id)
		}
	}
	return nil
}

func reviewException(f ports.Finding, criteria map[string]bool, paths []string) error {
	lines := strings.Split(strings.TrimSpace(f.Evidence), "\n")
	h := strings.Fields(lines[0])
	if len(h) != 3 || h[0] != "exception" || !criteria[h[2]] || len(lines) != 4 ||
		coverageLine(lines[1], "cause ") == "" || coverageLine(lines[2], "reproduction ") == "" || coverageLine(lines[3], "impact ") == "" {
		return fmt.Errorf("new blocker %s requires four evidence lines: exception <kind> <criterion_id>, cause, reproduction, impact. Record ordinary omissions separately as advisory", f.ID)
	}
	switch h[1] {
	case "regression":
		if !slices.Contains(paths, f.File) {
			return fmt.Errorf("regression %s must identify the causal file in the verified repair diff", f.ID)
		}
	case "authorization", "security":
		if f.Category != "security" {
			return fmt.Errorf("security or authorization exception %s requires security category", f.ID)
		}
	case "data_integrity":
		if f.Category != "correctness" && f.Category != "security" {
			return fmt.Errorf("data integrity exception %s requires correctness or security category", f.ID)
		}
	default:
		return fmt.Errorf("invalid exception kind for %s", f.ID)
	}
	return nil
}
