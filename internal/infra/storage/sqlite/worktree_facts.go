package sqlite

import (
	"context"
	"database/sql"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// WorktreeCleanupLedger checks the local bookkeeping gates used by cleanup.
// Git and product checks remain the responsibility of an actual cleanup.
func (s *Local) WorktreeCleanupLedger(ctx context.Context, repo ports.Repository, id ports.TaskID, path string) (state, cleanup string) {
	cleanup = "unknown"
	err := s.read(ctx, func(tx *sql.Tx) error {
		t, err := s.task(ctx, tx, id)
		if err != nil || t.Worktree == nil || t.Worktree.Path != path || t.Worktree.Ref != "refs/heads/ato/"+string(id) ||
			t.Summary.Task.Repository.Key != repo.Key || t.Summary.Task.Kind != ports.StandaloneTask ||
			t.Origin.Kind == "cluster" || t.Origin.Kind == "cluster_host_git" {
			return err
		}
		switch t.Summary.State {
		case "queued", "running", "completed", "stopped", "blocked", "waiting_input", "awaiting_acceptance":
			state = string(t.Summary.State)
		}
		cleanup = "blocked"
		if s.removable(ctx, tx, t, t.TaskRecord) == nil {
			cleanup = "eligible"
		}
		return nil
	})
	if err != nil {
		return "", "unknown"
	}
	return state, cleanup
}
