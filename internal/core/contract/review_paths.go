package contract

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// A finding groups failures by cause. The unit of repair is a specific
// transition at a concrete entry point, even when two paths share a cause.
type repairPath struct {
	condition, target string
}

func parseRepairPath(requirement string) (repairPath, bool) {
	fields := strings.Split(requirement, " | ")
	if len(fields) != 3 {
		return repairPath{}, false
	}
	for _, s := range fields {
		if s == "" || strings.TrimSpace(s) != s || strings.Contains(s, "|") {
			return repairPath{}, false
		}
	}
	file, op, ok := strings.Cut(fields[1], "#")
	if !ok || !ValidRepositoryFile(file, true) || !ValidRelativePath(file, true, PublicEvidencePathComponent) ||
		!validChars(op, 1, blockerTextMax-len(" | x")) || strings.ContainsAny(op, "#*,|") || strings.ContainsFunc(op, unicode.IsSpace) {
		return repairPath{}, false
	}
	return repairPath{fields[0], fields[1]}, true
}

func newRepairPaths(f ports.Finding) ([]repairPath, error) {
	if _, _, ok := repairCases(f); !ok {
		return nil, fmt.Errorf("new blocker %s requires two distinct final original and variant lines", f.ID)
	}
	if strings.HasPrefix(strings.TrimSpace(f.Evidence), "remaining ") {
		return nil, fmt.Errorf("remaining is reserved for a repeated blocker, got %s", f.ID)
	}
	lines := strings.Split(strings.TrimSpace(f.RequiredFix), "\n")
	var paths []repairPath
	seen := map[repairPath]bool{}
	for i, line := range lines[:len(lines)-2] {
		p, ok := parseRepairPath(coverageLine(line, "item "))
		if !ok || seen[p] {
			return nil, fmt.Errorf("blocker %s:%d requires a distinct item <condition> | <repo-file>#<operation> | <observable outcome> for each failing path", f.ID, i+1)
		}
		seen[p] = true
		paths = append(paths, p)
	}
	return paths, nil
}

// A mixed rejection can also document observations on optional findings.
// Only exact, structured items can account for a case. They never become
// repair obligations and cannot justify an approval with a failed case.
func advisoryPaths(findings []ports.Finding) map[repairPath]int {
	paths := make(map[repairPath]int)
	for _, f := range findings {
		switch f.Severity {
		case "major", "minor", "nit":
			items, err := newRepairPaths(f)
			if err != nil {
				continue // Free-form advice is still allowed.
			}
			for _, p := range items {
				paths[p]++
			}
		}
	}
	return paths
}

func matchRepairPaths(v *ports.ReviewVerdict, pending map[repairPath]string, exists func(string) bool) error {
	strict := len(pending) > 0
	var optional map[repairPath]int
	if strict && v.Verdict == "request_changes" {
		optional = advisoryPaths(v.Findings)
	}
	var problems []string
	for _, text := range v.CheckedItems {
		c, _ := ParseReviewCheck(text)
		for _, line := range []string{c.Original, c.Variant} {
			for _, row := range strings.Split(line, " || ") {
				fields := strings.Split(row, " | ")
				if strict && (len(fields) != 4 || !slices.Contains([]string{"case pass", "case fail", "case unverified", "case not_applicable"}, fields[0]) || slices.ContainsFunc(fields[1:], func(s string) bool { return strings.TrimSpace(s) == "" })) {
					return fmt.Errorf("criterion %s needs case <outcome> | condition | affected path | evidence for every original and variant", c.CriterionID)
				}
				if fields[0] != "case fail" {
					continue
				}
				if len(fields) != 4 || strings.TrimSpace(fields[3]) == "" {
					return fmt.Errorf("criterion %s requires case fail | condition | file#operation | observation", c.CriterionID)
				}
				p := repairPath{fields[1], fields[2]}
				switch {
				case pending[p] != "":
					// A suggestion can mention a mandatory path. The blocker
					// owns it, and a second failed row is still a duplicate.
				case optional[p] > 1:
					problems = append(problems, fmt.Sprintf("%s: multiple findings for %s | %s", c.CriterionID, p.condition, p.target))
				case optional[p] == 1:
					file, _, _ := strings.Cut(p.target, "#")
					if exists != nil && !exists(file) {
						problems = append(problems, fmt.Sprintf("%s: missing file %s", c.CriterionID, file))
					}
				default:
					problems = append(problems, fmt.Sprintf("%s: unmatched or duplicate failed case at %s | %s", c.CriterionID, p.condition, p.target))
				}
				delete(optional, p)
				delete(pending, p)
			}
		}
	}
	if len(pending) > 0 {
		ids := make([]string, 0, len(pending))
		for _, id := range pending {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		problems = append(problems, "missing case fail for "+strings.Join(ids, ", "))
	}
	if len(problems) > 0 {
		return fmt.Errorf("match each failed case to exactly one item, copying condition and file#operation exactly. %s", strings.Join(problems, "; "))
	}
	return nil
}

// The previous finding survives process changes, budget grants and panel
// aggregation. Keep the remaining ordinals there, never in session state.
// Pre-upgrade findings have no such header. Do not guess from their prose.
func remainingOrdinals(f ports.Finding) []string {
	header, _, ok := strings.Cut(strings.TrimSpace(f.Evidence), "\n")
	list, marked := strings.CutPrefix(header, "remaining ")
	if !marked || !ok || strings.Trim(list, "0123456789,") != "" {
		return nil
	}
	return strings.Split(list, ",")
}

func recheckFailures(f ports.Finding, c ReviewCheck, exceptions map[string][]repairPath) ([]string, error) {
	items := RepairItems([]ports.Finding{f})
	if _, _, fixed := repairCases(f); fixed {
		items = items[:len(items)-2]
	}
	rows := strings.Split(c.Rule, " || ")
	if len(rows) != len(items) {
		return nil, fmt.Errorf("recheck %s needs exactly %d numbered results on rule, in item order, separated by ' || '", f.ID, len(items))
	}
	prior := remainingOrdinals(f)
	var failures []string
	gap := false
	for i, item := range items {
		ordinal := strconv.Itoa(i + 1)
		target := "legacy"
		path, scoped := parseRepairPath(item.Requirement)
		if scoped {
			target = path.condition + " | " + path.target
		}
		status, body, _ := strings.Cut(rows[i], " | ")
		observation, matched := strings.CutPrefix(body, target+" | ")
		head := strings.Fields(status)
		if !matched || strings.TrimSpace(observation) == "" || len(head) != 2 || head[0] != ordinal ||
			!slices.Contains([]string{"pass", "fail", "gap"}, head[1]) {
			return nil, fmt.Errorf("recheck %s expects %s <pass|fail|gap> | %s | <current observation>. Keep the frozen operation", item.ID, ordinal, target)
		}
		switch head[1] {
		case "gap":
			gap = true
		case "fail":
			if prior != nil && !slices.Contains(prior, ordinal) {
				link, detail, _ := strings.Cut(observation, " | ")
				id, named := strings.CutPrefix(link, "exception ")
				targets := exceptions[id]
				if !named || len(targets) == 0 || strings.TrimSpace(detail) == "" || scoped && !slices.Contains(targets, path) {
					return nil, fmt.Errorf("recheck %s was already closed. For a verified regression or safety exception use 'exception <fresh ID> | observation' and a separate blocker for this path", item.ID)
				}
				continue // This failure belongs to the new, independently validated blocker.
			}
			failures = append(failures, ordinal)
		}
	}
	wantsFailure := c.Disposition == "unresolved" || c.Disposition == "variant"
	if c.Disposition != "unverified" && (gap || wantsFailure != (len(failures) > 0)) {
		return nil, fmt.Errorf("recheck %s disposition conflicts with per-item results. Use resolved for all pass, unresolved or variant for failures, unverified for evidence gaps", f.ID)
	}
	return failures, nil
}
