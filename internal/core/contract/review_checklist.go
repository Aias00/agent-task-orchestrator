package contract

import (
	"strconv"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// ExactRepairChecklist permits omitting one duplicate representation only
// when the remaining one recovers every line, ID and scenario in order.
// Free-form historical feedback must keep its original text.
func ExactRepairChecklist(blockers []ports.Finding, items []ports.RepairItem) bool {
	if len(blockers) == 0 {
		return false
	}
	seen := make(map[string]bool, len(blockers))
	for _, f := range blockers {
		if f.ID == "" || seen[f.ID] || !IsBlockingFinding(f) {
			return false
		}
		seen[f.ID] = true
		lines := strings.Split(f.RequiredFix, "\n")
		if len(lines) < 3 || len(items) < len(lines) {
			return false
		}
		for i, line := range lines {
			label, suffix := "item", strconv.Itoa(i+1)
			switch i {
			case len(lines) - 2:
				label, suffix = "original", "original"
			case len(lines) - 1:
				label, suffix = "variant", "variant"
			}
			if items[i].ID != f.ID+":"+suffix || items[i].Requirement == "" || line != label+" "+items[i].Requirement {
				return false
			}
		}
		items = items[len(lines):]
	}
	return len(items) == 0
}
