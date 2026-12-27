package gitops

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// CreateWorkspace initializes a private repository per task. The empty
// baseline lets the existing verification and artifact paths handle reports.
func CreateWorkspace(ctx context.Context, repo ports.Repository) error {
	parent := filepath.Dir(repo.Root)
	if err := privateDir(filepath.Dir(parent)); err != nil {
		return err
	}
	if err := privateDir(parent); err != nil {
		return err
	}
	if _, err := os.Lstat(repo.Root); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return err
		}
		if err := privateDir(repo.Root); err != nil {
			return err
		}
		return VerifyWorkspace(ctx, repo)
	}
	tmp, err := os.MkdirTemp(parent, ".workspace-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if _, err := git(ctx, tmp, nil, nil, "init", "--quiet", "--template=", "--object-format=sha1", "--initial-branch=seed"); err != nil {
		return err
	}
	tree, err := gitText(ctx, tmp, nil, "write-tree")
	if err != nil || tree != string(contract.WorkspaceTree) {
		return failure(ports.ErrBindingChanged, "empty workspace tree differs from the expected seed")
	}
	env := append(slices.Clone(gitEnvironment), "GIT_AUTHOR_NAME=ATO", "GIT_COMMITTER_NAME=ATO",
		"GIT_AUTHOR_EMAIL=workspace@localhost", "GIT_COMMITTER_EMAIL=workspace@localhost",
		"GIT_AUTHOR_DATE=@946684800 +0000", "GIT_COMMITTER_DATE=@946684800 +0000")
	head, err := gitText(ctx, tmp, env, "commit-tree", tree, "-m", "ATO task workspace")
	if err != nil || head != string(contract.WorkspaceBase) {
		return failure(ports.ErrBindingChanged, "empty workspace commit differs from the expected seed")
	}
	if _, err := git(ctx, tmp, nil, nil, "update-ref", "refs/heads/seed", head); err != nil {
		return err
	}
	return os.Rename(tmp, repo.Root)
}

func VerifyWorkspace(ctx context.Context, repo ports.Repository) error {
	if err := verifyRoot(ctx, repo.Root, repo.Key); err != nil {
		return err
	}
	head, err := gitText(ctx, repo.Root, nil, "rev-parse", "--verify", "refs/heads/seed")
	if err != nil || head != string(contract.WorkspaceBase) {
		return failure(ports.ErrBindingChanged, "task workspace seed changed")
	}
	return nil
}
