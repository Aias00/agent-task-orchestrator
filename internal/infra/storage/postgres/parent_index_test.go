package postgres

import (
	"fmt"
	"slices"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

var _ cluster.ParentIndex = (*Store)(nil)

func TestParentIDsIncludesTerminalHistory(t *testing.T) {
	s, ctx := testAuthority(t)
	if ids, err := s.ParentIDs(ctx, nil, 2); err != nil || len(ids) != 0 {
		t.Fatalf("empty index %v, %v", ids, err)
	}
	var want []ports.TaskID
	for i, state := range []string{"completed", "stopped", "running", "blocked", "waiting_input"} {
		id := ports.TaskID(fmt.Sprintf("task-%032x", i+1))
		want = append(want, id)
		_, err := s.Pool.Exec(ctx, `INSERT INTO ato_cluster.workflows(id,owner,request_key,request_digest,spec,spec_digest,state,created_at,updated_at)
			VALUES($1,'fixture',$1,'fixture','{}','fixture',jsonb_build_object('status',$2::text),$3,$3)`, id, state, float64(100-i))
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Pool.Exec(ctx, `INSERT INTO ato_cluster.workflows(id,owner,request_key,request_digest,spec,spec_digest,state,created_at,updated_at)
		VALUES('workflow-legacy','fixture','legacy','fixture','{}','fixture','{}',0,0)`); err != nil {
		t.Fatal(err)
	}
	var cursor *ports.TaskID
	for start := 0; start <= len(want); start = min(start+2, len(want)) {
		ids, err := s.ParentIDs(ctx, cursor, 2)
		if err != nil || !slices.Equal(ids, want[start:min(start+2, len(want))]) {
			t.Fatalf("page after %v returned %v, %v", cursor, ids, err)
		}
		if start == len(want) {
			break
		}
		cursor = &ids[len(ids)-1]
	}
}

func TestParentIDsRejectsInvalidPage(t *testing.T) {
	s := &Store{}
	for _, limit := range []int{-1, 0, 101} {
		if _, err := s.ParentIDs(t.Context(), nil, limit); !record.Is(err, ports.ErrUsage) {
			t.Fatalf("limit %d returned %v", limit, err)
		}
	}
	for _, cursor := range []ports.TaskID{"", "workflow-legacy", "task-z"} {
		if _, err := s.ParentIDs(t.Context(), &cursor, 1); !record.Is(err, ports.ErrInvalidID) {
			t.Fatalf("cursor %q returned %v", cursor, err)
		}
	}
}
