package ports

import "context"

const (
	WorktreeArchiveIntentEvent = "worktree_archive_intent"
	WorktreeArchivedEvent      = "worktree_archived"
	WorktreeRestoreIntentEvent = "worktree_restore_intent"
	WorktreeRestoredEvent      = "worktree_restored"
)

type WorktreeArchiveRequest struct {
	TaskID         TaskID
	Child          *TaskID
	Restore        bool
	Confirm        bool
	ExecutionEnded *ArchiveExecutionEnd
}

type ArchiveExecutionEnd struct {
	TaskID TaskID `json:"task_id"`
	RunID  RunID  `json:"run_id"`
	// Reference identifies the external execution and its terminal evidence.
	Reference string `json:"reference"`
	State     string `json:"state"`
	Digest    SHA256 `json:"-"`
}

type FileIdentity struct {
	Device uint64 `json:"device"`
	Inode  uint64 `json:"inode"`
}

type ArchiveLocation struct {
	Name         string       `json:"name"`
	Head         GitOID       `json:"head"`
	Checkout     FileIdentity `json:"checkout"`
	Source       FileIdentity `json:"source_directory"`
	Vault        FileIdentity `json:"archive_directory"`
	GitDir       string       `json:"git_directory"`
	Admin        FileIdentity `json:"git_directory_identity"`
	Index        SHA256       `json:"index_sha256,omitempty"`
	ExistingLock SHA256       `json:"existing_lock_sha256,omitempty"`
}

type ArchiveReceipt struct {
	TaskID      TaskID      `json:"task_id"`
	ParentID    *TaskID     `json:"parent_task_id,omitempty"`
	Generation  *Generation `json:"generation,omitempty"`
	RunID       *RunID      `json:"run_id,omitempty"`
	State       string      `json:"worktree_state"`
	Path        string      `json:"worktree_path"`
	ArchivePath string      `json:"archive_path"`
	Head        GitOID      `json:"head"`
	Ref         string      `json:"ref"`
}

type ArchiveWorktrees interface {
	Prepare(context.Context, Worktree) (ArchiveLocation, error)
	Archive(context.Context, Worktree, ArchiveLocation, bool) error
	Restore(context.Context, Worktree, ArchiveLocation) error
	Path(Worktree, ArchiveLocation) string
}
