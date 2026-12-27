package ports

type ParentCleanupReport struct {
	Parent    TaskID                  `json:"parent_id"`
	Confirmed bool                    `json:"confirmed"`
	Worktrees []ParentCleanupWorktree `json:"worktrees"`
}

type ParentCleanupWorktree struct {
	HistoryRetirement *TaskRetirementConfirmation `json:"history_retirement,omitempty"`
	ID                TaskID                      `json:"worktree_id"`
	Task              TaskID                      `json:"task_id"`
	Member            string                      `json:"member"`
	Generation        Generation                  `json:"generation"`
	Kind              string                      `json:"kind"`
	Repository        RepoKey                     `json:"repo_key"`
	Path              string                      `json:"path"`
	Branch            string                      `json:"branch"`
	Base              GitOID                      `json:"base"`
	Head              GitOID                      `json:"head,omitempty"`
	Changes           []string                    `json:"changes,omitempty"`
	Committed         []string                    `json:"committed_paths,omitempty"`
	Products          []CleanupProduct            `json:"products,omitempty"`
	Descendants       []ParentDescendantEvidence  `json:"descendant_evidence,omitempty"`
	Action            string                      `json:"action"`
	Reason            string                      `json:"reason,omitempty"`
	Recheck           string                      `json:"recheck,omitempty"`
	RetirementToken   SHA256                      `json:"retirement_token,omitempty"`
	Receipt           *ParentCleanupReceipt       `json:"receipt,omitempty"`
	PriorRetirements  []ParentCleanupRetirement   `json:"prior_retirements,omitempty"`
}

type CleanupProduct struct {
	Task       TaskID     `json:"task_id"`
	Generation Generation `json:"generation"`
	Run        RunID      `json:"run_id,omitempty"`
	Product    ProductID  `json:"product_id,omitempty"`
	Commit     GitOID     `json:"commit,omitempty"`
	Tree       GitOID     `json:"tree,omitempty"`
}

type ParentCleanupReceipt struct {
	Version                 int                  `json:"version"`
	Archive                 string               `json:"archive"`
	Contents                SHA256               `json:"contents_sha256"`
	State                   string               `json:"state"`
	Registration            *CleanupRegistration `json:"registration,omitempty"`
	QuarantinedRegistration string               `json:"quarantined_git_dir,omitempty"`
}

type CleanupRegistration struct {
	Name     string       `json:"name"`
	Admin    FileIdentity `json:"identity"`
	Backlink SHA256       `json:"backlink_sha256"`
}

type ParentCleanupRetirement struct {
	Head    GitOID               `json:"head"`
	Token   SHA256               `json:"retirement_token"`
	Receipt ParentCleanupReceipt `json:"receipt"`
}
