package host

import (
	"os"
	"path/filepath"

	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
)

// Layout uses the v2 state path and recognizes the earlier Go layout when
// that layout already has an initialized store.
type Layout struct {
	Home          string
	StateRoot     string
	TasksDB       string
	RequestsDB    string
	WorktreesDir  string
	ArtifactsDir  string
	RuntimeRoot   string
	NodeJournalDB string
	executionRoot string
}

func LayoutFromEnv() Layout {
	home := os.Getenv("ATO_HOME")
	if home == "" {
		user, _ := os.UserHomeDir()
		home = filepath.Join(user, ".local", "share", "ato")
	}
	if user, ok := os.UserHomeDir(); ok == nil {
		if home == "~" {
			home = user
		} else if len(home) > 2 && home[:2] == "~/" {
			home = filepath.Join(user, home[2:])
		}
	}
	if abs, err := filepath.Abs(home); err == nil {
		home = abs
	}
	return layoutForHome(home)
}

func layoutForHome(home string) Layout {
	state := filepath.Join(home, "v2")
	tasks := filepath.Join(state, "ato.db")
	if _, err := os.Stat(tasks); os.IsNotExist(err) {
		legacy := filepath.Join(home, "tasks.db")
		if _, err := os.Stat(legacy); err == nil {
			state, tasks = home, legacy
		}
	}
	return Layout{
		Home:          home,
		StateRoot:     state,
		TasksDB:       tasks,
		RequestsDB:    sqlite.RequestPath(tasks),
		WorktreesDir:  filepath.Join(state, "worktrees"),
		ArtifactsDir:  filepath.Join(state, "artifacts"),
		RuntimeRoot:   filepath.Join(state, "runtime"),
		NodeJournalDB: filepath.Join(state, "cluster-node", "node-journal.db"),
	}
}
