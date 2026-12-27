package execution

import (
	"bytes"
	"slices"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestBoardTemporalOrderingAndCursorDigest(t *testing.T) {
	at := func(n int64) *time.Time { return new(time.Unix(n, 0).UTC()) }
	rows := []ports.ExecutionPhaseFacts{
		{TaskID: "missing"},
		{TaskID: "b", CreatedAt: at(100), UpdatedAt: at(100)},
		{TaskID: "c", CreatedAt: at(200), UpdatedAt: at(200)},
		{TaskID: "a", CreatedAt: at(100), UpdatedAt: at(300)},
	}
	facts := func(row ports.ExecutionPhaseFacts) ports.ExecutionPhaseFacts { return row }
	for _, tc := range []struct {
		sort ports.ExecutionBoardSort
		want []ports.TaskID
	}{
		{ports.BoardCreatedNewest, []ports.TaskID{"c", "a", "b", "missing"}},
		{ports.BoardCreatedOldest, []ports.TaskID{"a", "b", "c", "missing"}},
		{ports.BoardUpdatedNewest, []ports.TaskID{"a", "c", "b", "missing"}},
		{ports.BoardUpdatedOldest, []ports.TaskID{"b", "c", "a", "missing"}},
	} {
		t.Run(string(tc.sort), func(t *testing.T) {
			ordered := slices.Clone(rows)
			slices.SortFunc(ordered, func(a, b ports.ExecutionPhaseFacts) int {
				return CompareBoardTasks(tc.sort, a, b)
			})
			for i, id := range tc.want {
				if ordered[i].TaskID != id {
					t.Fatalf("position %d = %s, want %s", i, ordered[i].TaskID, id)
				}
			}
			digest := BoardOrderDigest(tc.sort, ordered, facts)
			switch tc.sort {
			case ports.BoardCreatedNewest, ports.BoardCreatedOldest:
				ordered[0].UpdatedAt = at(500)
			default:
				ordered[0].CreatedAt = at(500)
			}
			if !bytes.Equal(digest, BoardOrderDigest(tc.sort, ordered, facts)) {
				t.Fatal("changing the other timestamp invalidated continuation")
			}
			ordered[0].CreatedAt, ordered[0].UpdatedAt = at(501), at(501)
			if bytes.Equal(digest, BoardOrderDigest(tc.sort, ordered, facts)) {
				t.Fatal("changing the sort timestamp preserved continuation")
			}
		})
	}
}
