package contract

import (
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// DependencyAdmission binds the parent-issued manifest to a child checkout.
type DependencyAdmission struct {
	Version        int               `json:"version"`
	Producer       string            `json:"producer"`
	Task           ports.TaskID      `json:"task_id"`
	Parent         ports.TaskID      `json:"parent_task_id"`
	Child          string            `json:"child_name"`
	Generation     *ports.Generation `json:"generation"`
	SpecSHA        ports.SHA256      `json:"spec_sha256"`
	Base           ports.GitOID      `json:"base_commit"`
	IntegratedBase ports.GitOID      `json:"integrated_base"`
	InputTree      *ports.GitOID     `json:"input_tree"`
	Digest         ports.SHA256      `json:"input_digest"`
	Manifest       json.RawMessage   `json:"manifest"`
	Repo           ports.RepoKey     `json:"repo_key"`
	Root           string            `json:"repo_root"`
	Worktree       string            `json:"worktree"`
}

// VerifiedManifest checks the outer witnesses against the canonical manifest.
// Final verification can use an integrated base distinct from the task base.
func (d DependencyAdmission) VerifiedManifest(final bool) (ports.JSONDocument, bool) {
	var fields struct {
		Base         ports.GitOID      `json:"base_commit"`
		InputTree    *ports.GitOID     `json:"input_tree"`
		Dependencies []json.RawMessage `json:"dependencies"`
	}
	canonical, err := CanonicalJSON(d.Manifest)
	if err != nil || (!final && d.Base != d.IntegratedBase) || SHA256(canonical) != d.Digest ||
		json.Unmarshal(canonical, &fields) != nil || fields.Dependencies == nil ||
		!ValidOID(d.IntegratedBase) || fields.Base != d.IntegratedBase ||
		(d.InputTree != nil && !ValidOID(*d.InputTree)) || !ports.Equal(fields.InputTree, d.InputTree) {
		return nil, false
	}
	return canonical, true
}
