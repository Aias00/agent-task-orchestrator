package parent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
)

type GitIntegration struct {
	Git *gitops.Repository
	// Observe runs outside the ledger and has no integration vote.
	Observe func(ports.TaskID, gitops.MergePreviewResult)
}

// DependencyPreviewInput reconstructs the exact order and initial head from
// the same authorized, frozen material consumed by Integrate. Base may already
// refer to the completed integration and must not seed a replay.
func DependencyPreviewInput(ex ports.ChildExecution) (gitops.MergePreviewInput, error) {
	m, fields, initial, err := integrationInput(ex)
	if err != nil {
		return gitops.MergePreviewInput{}, err
	}
	invalid := contract.Error(ports.ErrInvalidEvidence, &ex.Child.Task.ID)
	if ex.Authority == nil || ex.Authority.Task.ID != ex.Parent || ex.Authority.Stop ||
		!contract.ValidID(string(ex.Parent), "task") || !contract.ValidSHA(ex.Authority.Definition.Digest) || ex.Authority.Definition.Spec.Base != initial ||
		record.Get[ports.SHA256](fields, "parent_spec_sha256") != ex.Authority.Definition.Digest {
		return gitops.MergePreviewInput{}, invalid
	}
	cp := checkpoint{snapshot: *ex.Authority}
	target := cp.child(ex.Child.Task.ChildName)
	if target.Task.ID == "" || target.Task.ID != ex.Child.Task.ID || target.Generation != ex.Child.Generation ||
		target.Task.ChildName != ex.Child.Task.ChildName || target.Manifest == nil || target.Manifest.Digest != m.Digest {
		return gitops.MergePreviewInput{}, invalid
	}
	current, err := ReadManifest(target.Manifest.Document)
	if err != nil || current.Digest != m.Digest {
		return gitops.MergePreviewInput{}, invalid
	}
	definition := task.FinalDefinition(ex.Authority.Definition)
	if target.Task.ChildName != Final {
		definition = ports.ChildDefinition{}
		for _, child := range ex.Authority.Definition.Children {
			if child.Name == target.Task.ChildName {
				definition = child
				break
			}
		}
	}
	repo := definition.Spec.Repo
	if d := ex.Authority.Definition; d.Integration != nil {
		repo = d.NodeRepositories[d.Placement(target.Task.ChildName, true)]
	}
	if repo.Key != ex.Frozen.Repo.Key || repo.Root != ex.Frozen.Repo.Root ||
		len(definition.DependsOn) != len(m.Dependencies) {
		return gitops.MergePreviewInput{}, invalid
	}
	in := gitops.MergePreviewInput{
		Integration: integrationCheckoutID(ex.Parent, ex.Child.Task.ChildName, ex.Child.Generation),
		Repository:  ex.Frozen.Repo.Key, Mode: gitops.PreviewOrdered,
		Algorithm: gitops.PreviewAlgorithm, Base: initial,
	}
	if _, declared := fields["resolution"]; declared {
		// ResolveIntegration records only after checking the bound head,
		// previous integration head and conflicting source. Require that
		// accepted record on the current generation, never a supplied OID.
		saved := record.Get[record.Object](fields, "integration")
		if m.Resolution == nil || !contract.ValidOID(*m.Resolution) ||
			target.Manifest.Resolution == nil || *target.Manifest.Resolution != *m.Resolution ||
			record.Get[float64](record.Get[record.Object](fields, "resolution"), "recorded_at") <= 0 ||
			record.Get[ports.TaskID](saved, "id") != in.Integration ||
			record.Get[ports.GitOID](saved, "base_commit") != initial ||
			record.Get[ports.RepoKey](saved, "repo_key") != in.Repository ||
			record.Get[string](saved, "repo_root") != ex.Frozen.Repo.Root ||
			record.Get[string](saved, "worktree_state") != "present" || record.Get[string](saved, "branch") != ports.TaskBranch(in.Integration) {
			return gitops.MergePreviewInput{}, invalid
		}
		in.Resolution = *m.Resolution
	}
	rows := record.Get[[]record.Object](fields, "dependencies")
	if len(rows) == 0 || len(rows) != len(m.Dependencies) {
		return gitops.MergePreviewInput{}, invalid
	}
	for i, dep := range m.Dependencies {
		up := cp.child(dep.ChildName)
		if definition.DependsOn[i] != dep.ChildName || up.State != "passed" || !matchesDependencyPin(&m, up) {
			return gitops.MergePreviewInput{}, invalid
		}
		var gen *ports.Generation
		if json.Unmarshal(rows[i]["generation"], &gen) != nil || gen == nil || *gen < 0 ||
			!contract.ValidID(string(dep.TaskID), "task") || !contract.ValidProduct(dep.ProductID) {
			return gitops.MergePreviewInput{}, invalid
		}
		in.Candidates = append(in.Candidates, gitops.PreviewCandidate{Source: "product", Child: dep.ChildName,
			TaskID: dep.TaskID, Generation: *gen, ProductID: dep.ProductID, Commit: dep.Commit, Tree: dep.Tree})
	}
	return in, nil
}

// PreviewDependencies derives the plan and registered products from a
// single authorized checkpoint. The per-call adapter avoids sharing a cached
// authority across requests or mutating the live integration repository.
func (g GitIntegration) PreviewDependencies(ctx context.Context, ex ports.ChildExecution) gitops.MergePreviewResult {
	in, err := DependencyPreviewInput(ex)
	if err != nil || g.Git == nil {
		return gitops.MergePreviewResult{Status: gitops.PreviewUnavailable}
	}
	repo := *g.Git
	repo.PreviewAuthority = func(_ context.Context, _ ports.Repository, _ ports.TaskID) (gitops.PreviewBindings, error) {
		plan, err := DependencyPreviewInput(ex)
		if err != nil {
			return gitops.PreviewBindings{}, err
		}
		binding := gitops.PreviewBindings{Ordered: &plan, Products: map[ports.TaskID]ports.DependencyProduct{}}
		for _, up := range ex.Authority.Children {
			if up.Artifact != nil {
				binding.Products[up.Task.ID] = *up.Artifact
			}
		}
		return binding, nil
	}
	return repo.PreviewMerge(ctx, ex.Frozen.Repo, in)
}

func (g GitIntegration) Integrate(ctx context.Context, ex ports.ChildExecution) (ports.IntegrationManifest, error) {
	m, fields, initial, err := integrationInput(ex)
	if err != nil {
		return m, err
	}
	root := ex.Frozen.Repo.Root
	head := initial
	if len(m.Dependencies) > 0 {
		if g.Observe != nil {
			preview, cancel := context.WithTimeout(ctx, 3*time.Second)
			report := g.PreviewDependencies(preview, ex)
			cancel()
			g.Observe(ex.Child.Task.ID, report)
		}
		wt, err := g.checkout(ctx, ex, initial)
		if err != nil {
			return m, err
		}
		root = wt.Path
		_ = fields.Set("integration", map[string]any{"id": wt.Task.ID, "repo_root": wt.Task.Repository.Root, "repo_key": wt.Task.Repository.Key, "base_commit": initial, "branch": wt.Ref, "worktree_path": wt.Path, "worktree_state": "present"})
		wt, err = g.Git.MergeDependencies(ctx, wt, m.Base, m.Resolution, m.Dependencies)
		if err != nil {
			var conflict *gitops.MergeConflict
			if errors.As(err, &conflict) {
				_ = fields.Set("conflict", map[string]any{"category": conflict.Category, "frozen_base": conflict.FrozenBase, "source": conflict.Child, "commit": conflict.Commit, "previous_head": conflict.PreviousHead, "paths": conflict.Paths})
				doc, encodeErr := manifestFrom(fields)
				if encodeErr != nil {
					return m, encodeErr
				}
				return doc, err
			}
			return m, err
		}
		if wt.Head == nil {
			return m, contract.Error(ports.ErrInvalidEvidence, &ex.Child.Task.ID)
		}
		head = *wt.Head
	} else {
		if m.Resolution != nil {
			return m, contract.Error(ports.ErrInvalidEvidence, &ex.Child.Task.ID)
		}
		_ = fields.Set("integration", nil)
	}
	tree, err := localGit(ctx, root, "rev-parse", "--verify", string(head)+"^{tree}")
	if err != nil || !contract.ValidOID(ports.GitOID(tree)) {
		return m, contract.Error(ports.ErrBaseCommitUnavailable, &ex.Child.Task.ID)
	}
	delete(fields, "conflict")
	_ = fields.Set("base_commit", head)
	_ = fields.Set("input_tree", tree)
	return manifestFrom(fields)
}

func integrationInput(ex ports.ChildExecution) (ports.IntegrationManifest, record.Object, ports.GitOID, error) {
	m, err := ReadManifest(ex.Manifest.Document)
	var fields record.Object
	if err == nil {
		err = json.Unmarshal(m.Document, &fields)
	}
	initial := record.Get[ports.GitOID](fields, "initial_base")
	if err != nil || m.Digest != ex.Manifest.Digest || !contract.ValidOID(initial) || ex.Frozen.Repo.Root == "" {
		return m, nil, "", contract.Error(ports.ErrInvalidEvidence, &ex.Child.Task.ID)
	}
	for _, dep := range m.Dependencies {
		if dep.ChildName == "" || !contract.ValidOID(dep.Commit) || !contract.ValidOID(dep.Tree) {
			return m, nil, "", contract.Error(ports.ErrInvalidEvidence, &ex.Child.Task.ID)
		}
	}
	return m, fields, initial, nil
}

func integrationCheckoutID(parent ports.TaskID, name string, gen ports.Generation) ports.TaskID {
	return record.StableTaskID(parent, fmt.Sprintf("input/%s/%d", name, gen))
}

func (g GitIntegration) checkout(ctx context.Context, ex ports.ChildExecution, initial ports.GitOID) (ports.Worktree, error) {
	id := integrationCheckoutID(ex.Parent, ex.Child.Task.ChildName, ex.Child.Generation)
	spec := ex.Frozen
	spec.Base, spec.SharedEnvironmentLinks = initial, nil
	task := ports.TaskBinding{ID: id, Repository: spec.Repo}
	wt, err := g.Git.ExpectedWorktree(task, initial)
	if err != nil {
		return wt, err
	}
	if _, err := os.Lstat(wt.Path); err == nil {
		return g.Git.Verify(ctx, wt)
	} else if !errors.Is(err, os.ErrNotExist) {
		return wt, err
	}
	return g.Git.Create(ctx, task, spec)
}

func (g GitIntegration) ResolveIntegration(ctx context.Context, ex ports.ChildExecution, commit ports.GitOID) (ports.IntegrationManifest, error) {
	m, fields, initial, err := integrationInput(ex)
	if err != nil {
		return m, err
	}
	invalid := contract.Error(ports.ErrInvalidEvidence, &ex.Child.Task.ID)
	conflict := record.Get[record.Object](fields, "conflict")
	prior := record.Get[ports.GitOID](conflict, "previous_head")
	source := record.Get[ports.GitOID](conflict, "commit")
	if !contract.ValidOID(prior) || !contract.ValidOID(source) || !contract.ValidOID(commit) {
		return m, invalid
	}
	wt, err := g.boundIntegration(ctx, ex, initial, fields)
	if err != nil || wt.Head == nil || *wt.Head != commit {
		return m, invalid
	}
	if branch, err := localGit(ctx, wt.Path, "symbolic-ref", "HEAD"); err != nil || branch != "refs/heads/"+wt.Ref {
		return m, invalid
	}
	if status, err := localGit(ctx, wt.Path, "status", "--porcelain=v1", "--untracked-files=all"); err != nil || status != "" {
		return m, invalid
	}
	if _, err = localGit(ctx, wt.Path, "rev-parse", "--verify", "--quiet", "MERGE_HEAD"); !exitCode(err, 1) {
		return m, invalid
	}
	for _, parent := range []ports.GitOID{initial, prior, source} {
		if _, err = localGit(ctx, wt.Path, "merge-base", "--is-ancestor", string(parent), string(commit)); err != nil {
			return m, invalid
		}
	}
	_ = fields.Set("resolution", map[string]any{"commit": commit, "recorded_at": record.Now()})
	delete(fields, "conflict")
	delete(fields, "base_commit")
	delete(fields, "input_tree")
	return manifestFrom(fields)
}

func (g GitIntegration) boundIntegration(ctx context.Context, ex ports.ChildExecution, initial ports.GitOID, fields record.Object) (ports.Worktree, error) {
	saved := record.Get[record.Object](fields, "integration")
	wt := ports.Worktree{Task: ports.TaskBinding{ID: integrationCheckoutID(ex.Parent, ex.Child.Task.ChildName, ex.Child.Generation), Repository: ex.Frozen.Repo},
		Path: record.Get[string](saved, "worktree_path"), Ref: record.Get[string](saved, "branch"), Base: initial}
	if record.Get[ports.TaskID](saved, "id") != wt.Task.ID ||
		record.Get[string](saved, "repo_root") != wt.Task.Repository.Root ||
		record.Get[ports.RepoKey](saved, "repo_key") != wt.Task.Repository.Key ||
		record.Get[ports.GitOID](saved, "base_commit") != initial ||
		record.Get[string](saved, "worktree_state") != "present" {
		return wt, contract.Error(ports.ErrInvalidEvidence, &ex.Child.Task.ID)
	}
	return g.Git.Verify(ctx, wt)
}

func localGit(ctx context.Context, root string, args ...string) (string, error) {
	data, _, err := gitops.ReadOnlyGit(ctx, root, true, 8<<20, args...)
	return strings.TrimSpace(string(data)), err
}

func exitCode(err error, n int) bool {
	var status *exec.ExitError
	return errors.As(err, &status) && status.ExitCode() == n
}

// PreviewProduct accepts only a current registered pin from this workflow.
func PreviewProduct(p ports.ParentSnapshot, id ports.TaskID) (gitops.PreviewCandidate, error) {
	for _, child := range p.Children {
		if child.Task.ID != id || child.State != "passed" || child.Artifact == nil || !artifactMatches(child, *child.Artifact) {
			continue
		}
		pin := child.Artifact
		return gitops.PreviewCandidate{Source: "product", Child: pin.ChildName, TaskID: id, Generation: child.Generation, ProductID: pin.ProductID, Commit: pin.Commit, Tree: pin.Tree}, nil
	}
	return gitops.PreviewCandidate{}, contract.Error(ports.ErrInvalidEvidence, nil)
}
