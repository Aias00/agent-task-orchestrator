package contract

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// Keep the stored required_fix intact. New findings use one item per line.
// Older receipts can have free-form prose, with or without frozen cases.
var legacyClause = regexp.MustCompile(`[\n；;。，]+|\.\s+`)

func RepairItems(findings []ports.Finding) []ports.RepairItem {
	var items []ports.RepairItem
	for _, f := range findings {
		if !IsBlockingFinding(f) {
			continue
		}
		a, b, fixed := repairCases(f)
		lines := strings.Split(strings.TrimSpace(f.RequiredFix), "\n")
		if fixed {
			lines = lines[:len(lines)-2]
		}
		index := 0
		for _, line := range lines {
			clauses := legacyClause.Split(line, -1)
			if item := coverageLine(line, "item "); item != "" {
				clauses = []string{item}
			}
			for _, clause := range clauses {
				if text := strings.TrimSpace(clause); text != "" {
					index++
					items = append(items, ports.RepairItem{ID: fmt.Sprintf("%s:%d", f.ID, index), Requirement: text})
				}
			}
		}
		if index == 0 {
			items = append(items, ports.RepairItem{ID: f.ID + ":1", Requirement: f.RequiredFix})
		}
		if fixed {
			items = append(items, ports.RepairItem{ID: f.ID + ":original", Requirement: a}, ports.RepairItem{ID: f.ID + ":variant", Requirement: b})
		}
	}
	return items
}

var repairCheckFields = []string{"item_id", "verified", "path", "lines", "observation"}

// A malformed checklist on an otherwise valid worker report is an incomplete
// repair, not an unknown process outcome. Never drop just the invalid entries.
func workerRepairChecks(value any) []ports.WorkerRepairCheck {
	rows, _ := value.([]any)
	var checks []ports.WorkerRepairCheck
	for _, row := range rows {
		obj, _ := row.(object)
		if !hasFields(obj, repairCheckFields, nil) {
			return nil
		}
		var c ports.WorkerRepairCheck
		c.ItemID, _ = obj["item_id"].(string)
		c.Verified, _ = obj["verified"].(bool)
		c.Path, _ = obj["path"].(string)
		c.Lines, _ = obj["lines"].(string)
		c.Observation, _ = obj["observation"].(string)
		checks = append(checks, c)
	}
	return checks
}

// RepairEvidenceComplete checks one claim. It cannot establish whether the
// observed behavior is correct. That remains the independent reviewer's job.
func RepairEvidenceComplete(c ports.WorkerRepairCheck) bool {
	if !c.Verified || !ValidRepositoryFile(c.Path, true) || !ValidRelativePath(c.Path, true, PublicEvidencePathComponent) ||
		len(c.Lines) > 32 || !lineRE.MatchString(c.Lines) || !blockerTextOK(c.Observation) ||
		sensitiveWorkerCredential(c.Path) || sensitiveWorkerCredential(c.Observation) || privateHomePath.MatchString(c.Observation) {
		return false
	}
	first, last, span := strings.Cut(c.Lines[1:], "-L")
	start, err := strconv.Atoi(first)
	if err != nil || !span {
		return err == nil
	}
	end, err := strconv.Atoi(last)
	return err == nil && end >= start
}

// RepairCoverage retains valid observations on partial attempts. Identify
// all gaps together. Never quote arbitrary worker-supplied IDs in feedback.
func RepairCoverage(items []ports.RepairItem, checks []ports.WorkerRepairCheck, valid func(ports.WorkerRepairCheck) bool) ([]ports.WorkerRepairCheck, string) {
	counts := make(map[string]int, len(items))
	claims := make(map[string]ports.WorkerRepairCheck, len(items))
	for _, c := range checks {
		counts[c.ItemID]++
		claims[c.ItemID] = c
	}
	seen := map[[3]string]bool{}
	var accepted []ports.WorkerRepairCheck
	var missing, duplicate, invalid []string
	for _, item := range items {
		id := item.ID
		c := claims[id]
		path, scoped := parseRepairPath(item.Requirement)
		file, operation, _ := strings.Cut(path.target, "#")
		if file != c.Path {
			operation = path.target
		}
		prefix, fact, marked := strings.Cut(c.Observation, " | ")
		key := [3]string{c.Path, c.Lines, strings.TrimSpace(fact)}
		switch {
		case counts[id] == 0:
			missing = append(missing, id)
		case counts[id] > 1:
			duplicate = append(duplicate, id)
		case scoped && (!marked || prefix != operation || strings.TrimSpace(fact) == "" || seen[key]):
			invalid = append(invalid, id)
		case !RepairEvidenceComplete(c) || !valid(c):
			invalid = append(invalid, id)
		default:
			if scoped {
				seen[key] = true
			}
			accepted = append(accepted, c)
		}
		delete(counts, id)
	}
	var problems []string
	if len(missing) > 0 {
		problems = append(problems, "missing repair items: "+strings.Join(missing, ", "))
	}
	if len(duplicate) > 0 {
		problems = append(problems, "duplicate repair items: "+strings.Join(duplicate, ", "))
	}
	if len(invalid) > 0 {
		problems = append(problems, "unverified or invalid evidence (check current file, line range and distinct operation | observation): "+strings.Join(invalid, ", "))
	}
	if len(counts) > 0 {
		problems = append(problems, "unexpected item IDs outside the current checklist")
	}
	return accepted, strings.Join(problems, ". ")
}
