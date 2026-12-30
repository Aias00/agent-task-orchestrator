package parentactivity

import (
	"encoding/json"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// Classification uses only the authorized checkpoint. A reserved slot is
// not an active worker. The final verifier never enters the child counts.
type Classification struct {
	Category      string
	RetryAt       *time.Time
	NeedsRecovery bool
	Revalidating  bool
}

func Classify(child ports.ChildSnapshot) Classification {
	var f struct {
		Error          ports.ErrorCode `json:"error"`
		DependencyHold bool            `json:"dependency_hold"`
		InvalidatedBy  string          `json:"invalidated_by"`
		Recovery       bool            `json:"stop_recovery_pending"`
		Revalidation   *struct {
			Next *time.Time `json:"next"`
		} `json:"revalidation"`
	}
	var result Classification
	switch child.State {
	case "passed", "completed":
		result.Category = "completed"
	case "running":
		result.Category = "running"
	case "stopped":
		result.Category = "stopped"
	case "failed", "integration_conflict":
		result.Category = "blocked"
	case "waiting_input", "awaiting_acceptance":
		result.Category = "waiting_human"
	case "pending", "queued", "retry_pending", "reserved":
		result.Category = "queued"
	case "launching", "preparing", "integrating", "resuming", "stopping", "stop_requested":
		result.Category = "transitioning"
	case "invalidating", "invalidated", "resetting", "blocked":
		result.Category = "blocked"
		if len(child.Document) != 0 && json.Unmarshal(child.Document, &f) != nil {
			return result
		}
		switch child.State {
		case "invalidating", "resetting":
			result.NeedsRecovery = f.Recovery
			if !f.Recovery && (f.Error == "" || f.Error == ports.ErrProductChanged) {
				result.Category = "transitioning"
			}
		case "invalidated":
			// Legacy cascades lack the root name. A node that never ran has
			// no product of its own to reconcile.
			if f.InvalidatedBy != "" && f.InvalidatedBy != child.Task.ChildName || f.InvalidatedBy == "" && child.RunID == nil && child.Artifact == nil {
				result.Category = "waiting_dependencies"
			}
		case "blocked":
			if f.DependencyHold {
				result.Category = "waiting_dependencies"
			}
			if f.Revalidation != nil {
				result.Revalidating = true
				result.RetryAt = f.Revalidation.Next
				if result.RetryAt != nil {
					result.Category = "queued"
				}
			}
		}
	default:
		result.Category = "unknown"
	}
	return result
}
