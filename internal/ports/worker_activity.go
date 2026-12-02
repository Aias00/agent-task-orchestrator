package ports

import "time"

const WorkerActivityTTL = 90 * time.Second

// WorkerActivity is a bounded host observation transported by the DAG report.
type WorkerActivity struct {
	Task             TaskID      `json:"task_id"`
	Run              RunID       `json:"run_id"`
	Generation       *Generation `json:"generation"`
	At               time.Time   `json:"sampled_at"`
	WorktreeChangeAt *time.Time  `json:"worktree_change_at,omitempty"`
	FullRace         *int        `json:"full_race_commands,omitempty"`
}

func (a WorkerActivity) Binds(task TaskID, run RunID, generation Generation, now time.Time) bool {
	return a.Task != "" && a.Task == task && a.Run != "" && a.Run == run &&
		a.Generation != nil && *a.Generation == generation && !a.At.IsZero() &&
		!a.At.After(now) && now.Sub(a.At) <= WorkerActivityTTL &&
		(a.WorktreeChangeAt == nil || !a.WorktreeChangeAt.After(a.At)) &&
		(a.FullRace == nil || *a.FullRace >= 0 && *a.FullRace <= 256)
}
