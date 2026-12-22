package runtime

import (
	"context"
	"encoding/json"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

type dependencyReceipt struct {
	Ref    ports.EventRef
	Digest ports.SHA256
	Doc    ports.JSONDocument
}

type dependencyAdmission struct {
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

// dependencyEvidence selects a task-scoped admission receipt. Generation
// summaries and legacy events without the complete receipt remain history.
func dependencyEvidence(ctx context.Context, rows ports.TaskRows, task ports.TaskRecord, b ports.TaskBinding) (*dependencyReceipt, string, error) {
	if b.Kind != ports.ChildTask && b.Kind != ports.FinalTask {
		return nil, "", nil
	}
	if b.ParentID == nil || *b.ParentID == "" || b.ChildName == "" || b.Generation == nil || *b.Generation < 0 ||
		task.Worktree == nil || task.Worktree.Path == "" || task.Worktree.Base != task.Spec.Base ||
		!contract.ValidSHA(task.Spec.Digest) || !contract.ValidOID(task.Spec.Base) {
		return nil, "dependency_binding_unavailable", nil
	}
	var receipt *dependencyReceipt
	var conflict bool
	err := readEvents(ctx, rows, b.ID, func(e ports.Event) {
		if conflict || e.Kind != "dependency_manifest" {
			return
		}
		var d dependencyAdmission
		if json.Unmarshal(e.Detail, &d) != nil || d.Version != 1 ||
			(d.Producer != "parent_admission" && d.Producer != "parent_readmission") ||
			d.Generation == nil || *d.Generation != *b.Generation {
			return
		}
		if receipt != nil || e.Ref.RunID != nil || d.Task != b.ID || d.Parent != *b.ParentID || d.Child != b.ChildName ||
			d.SpecSHA != task.Spec.Digest || d.Base != task.Spec.Base || d.Repo != b.Repository.Key ||
			d.Root != b.Repository.Root || d.Worktree != task.Worktree.Path ||
			(b.Kind != ports.FinalTask && d.Base != d.IntegratedBase) {
			conflict = true
			return
		}
		if _, err := (contract.Codec{}).StrictObject(e.Detail, ports.ErrInvalidEvidence); err != nil {
			conflict = true
			return
		}
		canonical, ok := d.verifiedManifest()
		if !ok {
			conflict = true
			return
		}
		receipt = &dependencyReceipt{Ref: e.Ref, Digest: d.Digest, Doc: canonical}
	})
	if err != nil {
		return nil, "", err
	}
	if conflict {
		return nil, "dependency_manifest_invalid", nil
	}
	if receipt == nil {
		return nil, "dependency_manifest_missing_or_legacy", nil
	}
	return receipt, "", nil
}

func (d dependencyAdmission) verifiedManifest() (ports.JSONDocument, bool) {
	var fields struct {
		Base         ports.GitOID      `json:"base_commit"`
		InputTree    *ports.GitOID     `json:"input_tree"`
		Dependencies []json.RawMessage `json:"dependencies"`
	}
	canonical, err := contract.CanonicalJSON(d.Manifest)
	if err != nil || contract.SHA256(canonical) != d.Digest ||
		json.Unmarshal(canonical, &fields) != nil || fields.Dependencies == nil ||
		!contract.ValidOID(d.IntegratedBase) || fields.Base != d.IntegratedBase ||
		(d.InputTree != nil && !contract.ValidOID(*d.InputTree)) || !record.Equal(fields.InputTree, d.InputTree) {
		return nil, false
	}
	return canonical, true
}
