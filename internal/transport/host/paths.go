package host

import (
	"os"
	"path/filepath"
)

// Layout mirrors v2.4.0 ATO_HOME: tasks.db at the home root and sibling files.
type Layout struct {
	Home          string
	TasksDB       string
	RequestsDB    string
	WorktreesDir  string
	ArtifactsDir  string
	RuntimeRoot   string
	NodeJournalDB string
}

func LayoutFromEnv() Layout {
	home := os.Getenv("ATO_HOME")
	if home == "" {
		home = os.Getenv("HOME")
		if xdg := os.Getenv("XDG_STATE_HOME"); xdg != "" {
			home = filepath.Join(xdg, "ato")
		} else if home != "" {
			home = filepath.Join(home, ".ato")
		}
	}
	home = filepath.Clean(home)
	tasks := filepath.Join(home, "tasks.db")
	return Layout{
		Home:          home,
		TasksDB:       tasks,
		RequestsDB:    filepath.Join(home, "transport-requests.db"),
		WorktreesDir:  filepath.Join(home, "worktrees"),
		ArtifactsDir:  filepath.Join(home, "artifacts"),
		RuntimeRoot:   filepath.Join(home, "runtime"),
		NodeJournalDB: filepath.Join(home, "cluster-node", "node-journal.db"),
	}
}
