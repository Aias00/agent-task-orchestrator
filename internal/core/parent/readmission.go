package parent

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

func (b LocalBackend) checkExistingAdmission(ctx context.Context, ex ports.ChildExecution, row ports.TaskRecord) (bool, error) {
	missing, err := b.Store.ChildManifestMissing(ctx, row, ex.Manifest)
	if err != nil || !missing {
		return missing, err
	}
	return true, b.verifyReadmission(ctx, ex, row)
}

// CheckChildReadmission is a read-only preflight for the node before recording
// a launch reservation. The caller rechecks under the launch fence.
func (b LocalBackend) CheckChildReadmission(ctx context.Context, ex ports.ChildExecution) (bool, error) {
	row, err := b.Store.Task(ctx, ex.Child.Task.ID)
	if isAbsent(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if row.Worktree == nil || filepath.Base(row.Worktree.Path) != string(generationCheckout(ex, ex.Child.Generation)) {
		return false, b.checkGenerationReplacement(ctx, ex, row)
	}
	row.Summary.Task = ex.Child.Task
	return b.checkExistingAdmission(ctx, ex, row)
}

func (b LocalBackend) checkGenerationReplacement(ctx context.Context, ex ports.ChildExecution, row ports.TaskRecord) error {
	id := ex.Child.Task.ID
	if row.Origin.Kind != "child_task" || ex.Child.RunID != nil {
		return contract.Error(ports.ErrBindingChanged, &id)
	}
	prior, err := b.legacyQueryBinding(ex, row)
	if err != nil {
		return err
	}
	if !prior {
		return contract.Error(ports.ErrBindingChanged, &id)
	}
	_, idle, err := b.Runtime.Inspect(ctx, ex.Child.Task)
	if err != nil {
		return err
	}
	if !idle {
		return contract.Error(ports.ErrCleanupBlocked, &id)
	}
	return nil
}

func (b LocalBackend) verifyReadmission(ctx context.Context, ex ports.ChildExecution, row ports.TaskRecord) error {
	ch, f, m, p := ex.Child, ex.Control, ex.Manifest, ex.Authority
	bad := contract.Error(ports.ErrInvalidEvidence, &ch.Task.ID)
	unknown := contract.Error(ports.ErrExecutionUnknown, &ch.Task.ID)
	if p == nil || p.Task.ID != ex.Parent || p.Epoch != f.ControlEpoch || p.Stop ||
		p.Status == "stopped" || p.Status == "completed" || p.Status == "notifying" ||
		f.ParentID != ex.Parent || f.ChildName != ch.Task.ChildName || f.Generation != ch.Generation ||
		!ports.Equal(f.RunID, ch.RunID) || f.ManifestSHA == nil || *f.ManifestSHA != m.Digest ||
		row.Origin.Kind != "child_task" || row.Worktree == nil || row.WorktreeState != "present" || row.Spec.Base != ex.Frozen.Base ||
		row.Spec.Digest != ex.Frozen.Digest || row.Spec.Repo.Root != ex.Frozen.Repo.Root || row.Spec.Repo.Key != ex.Frozen.Repo.Key {
		return bad
	}
	if (ch.Task.Node == nil && (f.Owner != "" || f.Fence != 0 || p.Task.Repository.Root != ex.Frozen.Repo.Root ||
		p.Task.Repository.Key != ex.Frozen.Repo.Key)) ||
		(ch.Task.Node != nil && (f.Owner == "" || f.Fence < 1 || p.Definition.NodeRepositories[ch.Task.Node.Node] != ex.Frozen.Repo)) {
		return bad
	}
	authoritative, err := Execution(*p, ch.Task.ChildName, nil)
	if err != nil {
		return err
	}
	fields := record.Get[record.Object](record.Object{"child": authoritative.Child.Document}, "child")
	generation := record.Get[*ports.Generation](fields, "generation")
	if generation == nil || *generation != ch.Generation || authoritative.Child.Task.ID != ch.Task.ID ||
		ch.Task.ID != record.StableTaskID(ex.Parent, ch.Task.ChildName) || authoritative.Child.State != ch.State ||
		!ports.Equal(authoritative.Child.RunID, ch.RunID) || authoritative.Manifest.Digest != m.Digest ||
		authoritative.Frozen.Digest != row.Spec.Digest {
		return bad
	}
	if _, err := contract.VerifyDocument(row.Spec.Document, row.Spec.Digest); err != nil {
		return err
	}
	if !ports.Equal(reviewerDigest(row.Reviewer), reviewerDigest(ex.Frozen.Reviewer)) {
		return bad
	}
	switch ch.State {
	case "reserved", "preparing", "launching", "resuming":
	default:
		return unknown
	}
	if ch.RunID == nil {
		if ch.State == "resuming" || row.Summary.State != "queued" || row.Stop {
			return unknown
		}
	} else if record.Get[ports.RunID](fields, "resume_from") != *ch.RunID || ch.State == "launching" {
		return unknown
	}

	if err := b.verifyReadmissionProducts(ctx, ex); err != nil {
		return err
	}
	wt := childWorktree(ex, row)
	verified, err := b.Git.Verify(ctx, wt)
	if err != nil {
		return err
	}
	headRef, err := localGit(ctx, wt.Path, "symbolic-ref", "HEAD")
	if err != nil || headRef != "refs/heads/"+wt.Ref || verified.Head == nil {
		return bad
	}
	if ch.RunID == nil {
		args := []string{"status", "--porcelain=v1", "--untracked-files=all", "--", ".", ":(exclude,literal).codex/tasks"}
		for _, link := range ex.Frozen.SharedEnvironmentLinks {
			args = append(args, ":(exclude,literal)"+link)
		}
		dirty, err := localGit(ctx, wt.Path, args...)
		if err != nil || dirty != "" || *verified.Head != m.Base {
			return contract.Error(ports.ErrProductChanged, &ch.Task.ID)
		}
	} else if _, err := localGit(ctx, wt.Path, "merge-base", "--is-ancestor", string(m.Base), string(*verified.Head)); err != nil {
		return bad
	}
	status, idle, err := b.Runtime.Inspect(ctx, ch.Task)
	if err != nil {
		return err
	}
	if !idle || (ch.RunID == nil && status.Run != nil) || (ch.RunID != nil && (status.Run == nil ||
		status.Run.Binding.Task.ID != ch.Task.ID || status.Run.Binding.RunID != *ch.RunID || status.Run.State != ports.RunSettled)) {
		return unknown
	}
	return nil
}

func reviewerDigest(reviewer *ports.ReviewerConfig) *ports.SHA256 {
	if reviewer == nil {
		return nil
	}
	return &reviewer.Digest
}

func (b LocalBackend) verifyReadmissionProducts(ctx context.Context, ex ports.ChildExecution) error {
	p, m, ch := ex.Authority, ex.Manifest, ex.Child
	bad := contract.Error(ports.ErrInvalidEvidence, &ch.Task.ID)
	fields := record.Get[record.Object](record.Object{"manifest": m.Document}, "manifest")
	var pins []record.Object
	childFields := record.Get[record.Object](record.Object{"child": ch.Document}, "child")
	if json.Unmarshal(fields["dependencies"], &pins) != nil || pins == nil ||
		record.Get[ports.Revision](fields, "graph_revision") != record.Get[ports.Revision](childFields, "graph_revision") ||
		record.Get[ports.SHA256](fields, "parent_spec_sha256") != p.Definition.Digest ||
		record.Get[ports.GitOID](fields, "initial_base") != p.Definition.Spec.Base ||
		!contract.ValidOID(p.Definition.Spec.Base) || !contract.ValidOID(m.Base) ||
		len(fields["conflict"]) > 0 && string(fields["conflict"]) != "null" {
		return bad
	}
	var depends []string
	if ch.Task.Kind == ports.FinalTask {
		depends = make([]string, 0, len(p.Children))
		for _, upstream := range p.Children {
			depends = append(depends, upstream.Task.ChildName)
		}
	} else {
		for _, d := range p.Definition.Children {
			if d.Name == ch.Task.ChildName {
				depends = d.DependsOn
				break
			}
		}
	}
	if len(pins) != len(depends) || len(m.Dependencies) != len(depends) ||
		(len(pins) == 0 && m.Base != p.Definition.Spec.Base) {
		return bad
	}
	root := ex.Frozen.Repo.Root
	tree, err := localGit(ctx, root, "rev-parse", "--verify", string(m.Base)+"^{tree}")
	if err != nil || !contract.ValidOID(ports.GitOID(tree)) || m.InputTree != nil && tree != string(*m.InputTree) {
		return bad
	}
	if _, err := localGit(ctx, root, "merge-base", "--is-ancestor", string(p.Definition.Spec.Base), string(m.Base)); err != nil {
		return bad
	}
	if m.Resolution != nil {
		if !contract.ValidOID(*m.Resolution) {
			return bad
		}
		if _, err := localGit(ctx, root, "merge-base", "--is-ancestor", string(*m.Resolution), string(m.Base)); err != nil {
			return bad
		}
	}
	for i, dep := range m.Dependencies {
		if dep.ChildName != depends[i] || !contract.ValidOID(dep.Commit) || !contract.ValidOID(dep.Tree) {
			return bad
		}
		var source ports.ChildSnapshot
		for _, candidate := range p.Children {
			if candidate.Task.ChildName == dep.ChildName {
				source = candidate
				break
			}
		}
		if source.State != "passed" || source.Artifact == nil || !artifactMatches(source, *source.Artifact) {
			return bad
		}
		a := source.Artifact
		if dep.TaskID != a.TaskID || dep.RunID != a.RunID || dep.ProductID != a.ProductID || dep.Commit != a.Commit || dep.Tree != a.Tree {
			return bad
		}
		_, hasGeneration := pins[i]["generation"]
		if !dependencyGenerationMatches(pins[i], source) {
			return bad
		}
		commitTree, err := localGit(ctx, root, "rev-parse", "--verify", string(dep.Commit)+"^{tree}")
		if err != nil || commitTree != string(dep.Tree) {
			return bad
		}
		if _, err := localGit(ctx, root, "merge-base", "--is-ancestor", string(dep.Commit), string(m.Base)); err != nil {
			return bad
		}
		if ch.Task.Node == nil {
			checkout := dep.TaskID
			if hasGeneration && source.Generation > 0 {
				checkout = record.StableTaskID(ex.Parent, "execution/"+dep.ChildName+"/"+fmt.Sprint(source.Generation))
			}
			if err := verifyRetainedWorkflowProduct(ctx, root, checkout, dep); err != nil {
				return bad
			}
		}
	}
	return nil
}

func verifyRetainedWorkflowProduct(ctx context.Context, root string, checkout ports.TaskID, dep ports.DependencyProduct) error {
	if !contract.ValidID(string(checkout), "task") || !contract.ValidProduct(dep.ProductID) ||
		!contract.ValidOID(dep.Commit) || !contract.ValidOID(dep.Tree) {
		return contract.Error(ports.ErrInvalidEvidence, &dep.TaskID)
	}
	ref := "refs/ato/workflow-products/" + string(checkout) + "/" + string(dep.ProductID)
	retained, err := localGit(ctx, root, "show-ref", "--verify", "--hash", ref)
	if err != nil || retained != string(dep.Commit) {
		return contract.Error(ports.ErrInvalidEvidence, &dep.TaskID)
	}
	tree, err := localGit(ctx, root, "rev-parse", "--verify", retained+"^{tree}")
	if err != nil || tree != string(dep.Tree) {
		return contract.Error(ports.ErrInvalidEvidence, &dep.TaskID)
	}
	return nil
}
