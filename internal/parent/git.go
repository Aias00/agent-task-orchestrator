package parent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

type GitIntegration struct {
	Git *gitops.Repository
}

func (g GitIntegration) Integrate(ctx context.Context, ex ports.ChildExecution) (ports.IntegrationManifest, error) {
	m, fields, initial, err := integrationInput(ex)
	if err != nil {
		return m, err
	}
	root := ex.Frozen.Repo.Root
	head := initial
	if len(m.Dependencies) > 0 {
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
				_ = fields.Set("conflict", map[string]any{"source": conflict.Child, "commit": conflict.Commit, "previous_head": conflict.PreviousHead, "paths": conflict.Paths})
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
	wt := ports.Worktree{Task: task, Path: filepath.Join(g.Git.WorktreesDir, string(id)), Ref: "ato/" + string(id), Base: initial}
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
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	prefix := []string{"-C", root, "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "submodule.recurse=false", "-c", "protocol.allow=never"}
	cmd := exec.CommandContext(ctx, "/usr/bin/git", append(prefix, args...)...)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1", "GIT_NO_REPLACE_OBJECTS=1", "GIT_ALLOW_PROTOCOL="}
	data, err := cmd.Output()
	return strings.TrimSpace(string(data)), err
}

func exitCode(err error, n int) bool {
	var status *exec.ExitError
	return errors.As(err, &status) && status.ExitCode() == n
}
