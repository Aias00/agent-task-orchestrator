package execution

import (
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func boardSortTime(sort ports.ExecutionBoardSort, facts ports.ExecutionPhaseFacts) *time.Time {
	switch sort {
	case ports.BoardCreatedNewest, ports.BoardCreatedOldest:
		return facts.CreatedAt
	case ports.BoardUpdatedNewest, ports.BoardUpdatedOldest:
		return facts.UpdatedAt
	}
	return nil
}

func CompareBoardTasks(sort ports.ExecutionBoardSort, a, b ports.ExecutionPhaseFacts) int {
	left, right := boardSortTime(sort, a), boardSortTime(sort, b)
	switch {
	case left == nil && right != nil:
		return 1
	case left != nil && right == nil:
		return -1
	case left != nil && right != nil:
		order := left.Compare(*right)
		if sort == ports.BoardCreatedNewest || sort == ports.BoardUpdatedNewest {
			order = -order
		}
		return cmp.Or(order, cmp.Compare(a.TaskID, b.TaskID))
	default:
		return cmp.Compare(a.TaskID, b.TaskID)
	}
}

// BoardOrderDigest binds temporal continuations to the visible sort keys.
// Changes elsewhere in a card or in the other timestamp do not invalidate them.
func BoardOrderDigest[T any](sort ports.ExecutionBoardSort, rows []T, facts func(T) ports.ExecutionPhaseFacts) []byte {
	if !sort.Temporal() {
		return nil
	}
	digest := sha256.New()
	enc := json.NewEncoder(digest)
	for _, row := range rows {
		f := facts(row)
		at := boardSortTime(sort, f)
		if at != nil {
			utc := at.UTC()
			at = &utc
		}
		_ = enc.Encode([]any{f.TaskID, at})
	}
	return digest.Sum(nil)
}
