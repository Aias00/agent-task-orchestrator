package application

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestLandingRepairContinuationAdmission(t *testing.T) {
	tests := []struct {
		name     string
		reason   ports.ErrorCode
		category string
		want     bool
	}{
		{name: "landing repair required", reason: ports.ErrLandingRepairRequired, want: true},
		{name: "text merge conflict", reason: ports.ErrHostGitConflict, category: "text_merge_conflict", want: true},
		{name: "target moved", reason: ports.ErrHostGitConflict, category: "target_moved"},
		{name: "dirty worktree", reason: ports.ErrHostGitConflict, category: "dirty_worktree"},
		{name: "stale candidate", reason: ports.ErrHostGitConflict, category: "stale_candidate"},
		{name: "invalid candidate", reason: ports.ErrHostGitConflict, category: "invalid_candidate"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reason := test.reason
			host := &ports.GitPublication{Reason: &reason}
			if test.category != "" {
				host.Conflict = &ports.LandingConflict{Category: test.category}
			}
			if got := landingRepairContinuation(host); got != test.want {
				t.Fatalf("landingRepairContinuation = %t, want %t", got, test.want)
			}
		})
	}
}
