package verification

import (
	"slices"
	"strconv"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func canIndexClaims(pkg ports.ReviewPackage, blockers []ports.Finding) bool {
	return len(pkg.RepairItems) > 0 && slices.Equal(pkg.RepairItems, contract.RepairItems(blockers)) &&
		(pkg.Structured || contract.ExactRepairChecklist(blockers, pkg.RepairItems))
}

// Reduce repeated JSON keys and repository paths, never observations. The
// legacy package already contains required_fix, and v2 has typed assignments.
func compactReviewClaims(pkg ports.ReviewPackage, blockers []ports.Finding) (map[string]any, bool) {
	if len(pkg.WorkerChecks) != len(pkg.RepairItems) || !canIndexClaims(pkg, blockers) {
		return nil, false
	}
	index := make(map[string]int)
	var files []string
	rows := make([][6]any, len(pkg.WorkerChecks))
	for i, c := range pkg.WorkerChecks {
		if !c.Verified || c.ItemID != pkg.RepairItems[i].ID {
			return nil, false
		}
		n, ok := index[c.Path]
		if !ok {
			n = len(files)
			index[c.Path] = n
			files = append(files, c.Path)
		}
		rows[i] = [6]any{c.ItemID, c.Verified, n, c.Lines, c.Observation, c.Target}
	}
	return claimTable(files, rows), true
}

func claimTable(files []string, rows [][6]any) map[string]any {
	return map[string]any{
		"columns":    []string{"item_id", "verified", "file_index", "lines", "observation", "target"},
		"file_index": "zero-based index into files", "files": files, "rows": rows,
	}
}

// Size both encodings with the same JSON, redaction and envelope as dispatch.
// Blanks reserve the shortest possible path, line reference and nonempty
// observation. These are byte slots only, never worker checks or receipts.
type frozenClaims struct {
	full    []map[string]any
	compact map[string]any
}

func minimumReviewClaims(pkg ports.ReviewPackage, structuredWorker bool) *frozenClaims {
	var shape frozenClaims
	assignments := contract.RepairAssignments(pkg.RepairItems)
	files := []string{" "}
	indices := make(map[string]int)
	if !structuredWorker {
		files, indices = minimumLegacyFiles(assignments)
	}
	rows := make([][6]any, len(assignments))
	for i, assignment := range assignments {
		id := pkg.RepairItems[i].ID
		target, _ := assignment["target"].(*ports.RepairTarget)
		path, observation := " ", " "
		index := 0
		compactObservation := observation
		if !structuredWorker && target != nil {
			// RepairCoverage allows the short operation only when the
			// evidence path names the target. Full rows pay for that path
			// individually. Indexed rows may instead repeat file# in the prefix.
			path = target.File
			observation = target.Operation + " | " + observation
			compactObservation = observation
			if n, ok := indices[path]; ok {
				index = n
			} else {
				compactObservation = path + "#" + observation
			}
			target = nil
		}
		row := map[string]any{"item_id": id, "verified": true, "path": path, "lines": "  ", "observation": observation}
		if target != nil {
			row["target"] = target
		}
		shape.full = append(shape.full, row)
		rows[i] = [6]any{id, true, index, "  ", compactObservation, target}
	}
	blockers, _ := contract.PartitionFindings(pkg.Previous)
	if canIndexClaims(pkg, blockers) {
		shape.compact = claimTable(files, rows)
	}
	return &shape
}

// Each additional file in a compact table costs its JSON content plus two
// quotes and a comma. A reference to a different file costs the same content
// plus '#' per observation. For single-digit indices, sharing wins from two
// uses on. If every file occurs once, one must occupy the first slot.
func minimumLegacyFiles(assignments []map[string]any) ([]string, map[string]int) {
	counts := make(map[string]int)
	var order []string
	for _, assignment := range assignments {
		if target, _ := assignment["target"].(*ports.RepairTarget); target != nil {
			if counts[target.File] == 0 {
				order = append(order, target.File)
			}
			counts[target.File]++
		}
	}
	indices := make(map[string]int)
	var files []string
	for _, file := range order {
		if counts[file] > 1 {
			files = append(files, file)
		}
	}
	if len(files) == 0 {
		if len(order) == 0 {
			return []string{" "}, indices
		}
		files = append(files, order[0])
	} else if len(files) > 10 && len(assignments) <= reviewPromptLimit/len(`["",true,0,"  "," ",null]`) {
		// Skip quadratic work when even empty rows alone exceed the limit.
		files = cheapestClaimFiles(files, counts)
	}
	for i, file := range files {
		indices[file] = i
	}
	return files, indices
}

// For any chosen subset, assigning the shortest indices to the most
// frequent files minimizes the size. The worker can supply evidence in a
// different order, so use this lower bound and recheck the actual package.
func cheapestClaimFiles(files []string, counts map[string]int) []string {
	slices.SortStableFunc(files, func(a, b string) int { return counts[b] - counts[a] })
	// cost[k] is the least extra cost for the processed files with k slots.
	// Every row already reserves one index digit. A skipped file instead
	// uses a one-digit slot and spells out file# in each observation.
	cost := make([]int, len(files)+1)
	take := make([][]bool, len(files))
	extraDigits := make([]int, len(files))
	for i := range extraDigits {
		extraDigits[i] = len(strconv.Itoa(i)) - 1
	}
	for i, file := range files {
		width := len(wireJSON(file)) - 2
		prefix := counts[file] * (width + 1)
		take[i] = make([]bool, i+2)
		for k := i + 1; k > 0; k-- {
			indexed := cost[k-1] + width + 3 + counts[file]*extraDigits[k-1]
			if k > i || indexed < cost[k]+prefix {
				cost[k] = indexed
				take[i][k] = true
			} else {
				cost[k] += prefix
			}
		}
		cost[0] += prefix
	}
	k := 1 + slices.Index(cost[1:], slices.Min(cost[1:]))
	chosen := make([]string, k)
	for i := len(files) - 1; k > 0; i-- {
		if take[i][k] {
			k--
			chosen[k] = files[i]
		}
	}
	return chosen
}

// A failed first-pass case repeats the condition and operation already
// present in the frozen assignment. Use the same typed reference as the
// first-pass wire receipt, but only for a uniquely reversible match.
func compactReviewPlan(checks []string, refs []map[string]any) []any {
	type key struct{ condition, path string }
	index := map[key]string{}
	for _, f := range refs {
		items, _ := f["items"].([]map[string]any)
		for _, item := range items {
			target, _ := item["target"].(*ports.RepairTarget)
			condition, ok := item["condition"].(string)
			id, _ := item["item_id"].(string)
			if target == nil || !ok || id == "" {
				continue
			}
			k := key{condition, target.File + "#" + target.Operation}
			if _, exists := index[k]; exists {
				index[k] = "" // ambiguous even if a later row happens to match
			} else {
				index[k] = id
			}
		}
	}
	plan := contract.ReviewPlan(checks)
	for _, row := range plan {
		entry, _ := row.(map[string]any)
		for _, name := range []string{"original", "variants"} {
			cases, _ := entry[name].([]map[string]any)
			for _, c := range cases {
				if c["outcome"] != "fail" {
					continue
				}
				condition, _ := c["condition"].(string)
				path, _ := c["path"].(string)
				id := index[key{condition, path}]
				if id != "" {
					c["item_id"] = id
					delete(c, "condition")
					delete(c, "path")
				}
			}
		}
	}
	return plan
}
