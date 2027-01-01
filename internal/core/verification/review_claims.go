package verification

import (
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// Reduce repeated JSON keys and repository paths, never observations. The
// legacy package already contains required_fix, and v2 has typed assignments.
func compactReviewClaims(pkg ports.ReviewPackage, blockers []ports.Finding) (map[string]any, bool) {
	if len(pkg.RepairItems) == 0 || len(pkg.WorkerChecks) != len(pkg.RepairItems) ||
		!slices.Equal(pkg.RepairItems, contract.RepairItems(blockers)) ||
		!pkg.Structured && !contract.ExactRepairChecklist(blockers, pkg.RepairItems) {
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
	return map[string]any{
		"columns":    []string{"item_id", "verified", "file_index", "lines", "observation", "target"},
		"file_index": "zero-based index into files", "files": files, "rows": rows,
	}, true
}
