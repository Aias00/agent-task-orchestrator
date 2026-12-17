package ports

import "context"

// FrozenCheckFiles retains the original base even when a DAG member receives
// a newer integration base. Its digest is derived from the frozen document.
type FrozenCheckFiles struct {
	Base   GitOID            `json:"base_commit"`
	Files  []FrozenCheckFile `json:"files"`
	Digest SHA256            `json:"-"`
}

type FrozenCheckFile struct {
	Path   string `json:"path"`
	Digest SHA256 `json:"sha256"`
	Mode   string `json:"mode"`
}

type CheckFileViolation struct {
	Path   string
	Reason string
}

type CheckFileObserver interface {
	ObserveCheckFiles(context.Context, Worktree, FrozenSpec) ([]CheckFileViolation, error)
}

func (s FrozenSpec) CheckFilesDigest() SHA256 {
	if s.CheckFiles == nil {
		return ""
	}
	return s.CheckFiles.Digest
}
