package application

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	atoruntime "github.com/Aias00/agent-task-orchestrator/internal/runtime"
)

func (a *Local) cleanupEffect(t ports.TaskRecord) ports.WorktreeRemoval {
	retention, _ := a.Products.(ports.ProductRetention)
	completed := t.Summary.State == "completed"
	productOK := func(ctx context.Context, wt ports.Worktree) error {
		if retention == nil || t.Product == nil {
			return api(ports.ErrCleanupBlocked)
		}
		p, err := a.Products.Snapshot(ctx, wt)
		if err != nil {
			return err
		}
		if p.ID != t.Product.ID || p.Base != t.Product.Base {
			return api(ports.ErrProductChanged)
		}
		return nil
	}
	return ports.WorktreeRemoval{
		Validate: func(ctx context.Context, wt ports.Worktree) error {
			wt, err := a.Worktrees.Verify(ctx, atoruntime.Worktree(wt))
			if err != nil {
				return err
			}
			if completed {
				if err = productOK(ctx, wt); err != nil {
					return err
				}
				if t.HostGit != nil && (wt.Head == nil || t.HostGit.RefHead == nil || *wt.Head != *t.HostGit.RefHead) {
					return api(ports.ErrHostGitConflict)
				}
				return nil
			}
			return cleanupClean(ctx, wt, t.Spec.SharedEnvironmentLinks)
		},
		Retain: func(ctx context.Context, wt ports.Worktree) (ports.RemovalWitness, error) {
			wt, err := a.Worktrees.Verify(ctx, atoruntime.Worktree(wt))
			if err != nil {
				return ports.RemovalWitness{}, err
			}
			if !completed {
				err = cleanupClean(ctx, wt, t.Spec.SharedEnvironmentLinks)
				return ports.RemovalWitness{Head: wt.Head}, err
			}
			if err = productOK(ctx, wt); err != nil {
				return ports.RemovalWitness{}, err
			}
			if t.HostGit != nil && (wt.Head == nil || t.HostGit.RefHead == nil || *wt.Head != *t.HostGit.RefHead) {
				return ports.RemovalWitness{}, api(ports.ErrHostGitConflict)
			}
			p, err := retention.RetainProduct(ctx, wt, t.Product.ID, t.HostGit == nil)
			return ports.RemovalWitness{Head: p.RetainedCommit, Tree: p.Tree}, err
		},
		Remove: func(ctx context.Context, wt ports.Worktree, witness ports.RemovalWitness) error {
			if err := checkRetainedRef(ctx, wt, witness); err != nil {
				return err
			}
			if _, err := os.Lstat(wt.Path); errors.Is(err, os.ErrNotExist) {
				// The prepared witness survived a lost filesystem/DB receipt.
				return removedWorktree(ctx, wt)
			} else if err != nil {
				return err
			}
			wt, err := a.Worktrees.Verify(ctx, atoruntime.Worktree(wt))
			if err != nil {
				return err
			}
			if !completed {
				if err = cleanupClean(ctx, wt, t.Spec.SharedEnvironmentLinks); err != nil {
					return err
				}
			} else {
				if retention == nil || witness.Tree == nil {
					return api(ports.ErrInvalidEvidence)
				}
				p, err := a.Products.Snapshot(ctx, wt)
				if err != nil {
					return err
				}
				if t.HostGit != nil && p.ID != t.Product.ID {
					return api(ports.ErrProductChanged)
				}
				current, err := retention.RetainProduct(ctx, wt, p.ID, false)
				if err != nil {
					return err
				}
				if current.Tree == nil || *current.Tree != *witness.Tree {
					return api(ports.ErrProductChanged)
				}
			}
			if err = checkRetainedRef(ctx, wt, witness); err != nil {
				return err
			}
			return a.Worktrees.Remove(ctx, wt)
		},
	}
}

func cleanupGit(ctx context.Context, root string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null"}, args...)...)
	cmd.Dir = root
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "GIT_") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0")
	return cmd.Output()
}

func cleanupClean(ctx context.Context, wt ports.Worktree, shared []string) error {
	args := []string{"status", "--porcelain=v1", "-z", "--untracked-files=all", "--no-renames", "--ignore-submodules=none", "--",
		".", ":(exclude,literal).codex/tasks"}
	for _, path := range shared {
		switch path {
		case ".venv", "venv", "node_modules":
			args = append(args, ":(exclude,literal)"+path)
		default:
			return api(ports.ErrInvalidSpec)
		}
	}
	out, err := cleanupGit(ctx, wt.Path, args...)
	if err != nil {
		return err
	}
	if len(out) != 0 {
		return api(ports.ErrCleanupBlocked)
	}
	// Git status can omit index entries with skip-worktree/assume-unchanged.
	flags, err := cleanupGit(ctx, wt.Path, append([]string{"ls-files", "-v", "-z"}, args[6:]...)...)
	if err != nil {
		return err
	}
	for _, entry := range strings.Split(string(flags), "\x00") {
		if entry != "" && (entry[0] == 'S' || entry[0] >= 'a' && entry[0] <= 'z') {
			return api(ports.ErrCleanupBlocked)
		}
	}
	return nil
}

func checkRetainedRef(ctx context.Context, wt ports.Worktree, witness ports.RemovalWitness) error {
	root := wt.Task.Repository.Root
	ref := "refs/heads/ato/" + string(wt.Task.ID)
	if witness.Head == nil || (wt.Ref != ref && "refs/heads/"+wt.Ref != ref) || !filepath.IsAbs(root) {
		return api(ports.ErrBindingChanged)
	}
	common, err := cleanupGit(ctx, root, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return err
	}
	canonical, err := filepath.EvalSymlinks(strings.TrimSuffix(string(common), "\n"))
	if err != nil || canonical != string(wt.Task.Repository.Key) {
		return api(ports.ErrBindingChanged)
	}
	_, err = cleanupGit(ctx, root, "symbolic-ref", "--quiet", "--no-recurse", ref)
	if canceled := ctx.Err(); canceled != nil {
		return canceled
	}
	var result *exec.ExitError
	if !errors.As(err, &result) || result.ExitCode() != 1 {
		return api(ports.ErrHostGitConflict)
	}
	head, err := cleanupGit(ctx, root, "rev-parse", "--verify", ref)
	if canceled := ctx.Err(); canceled != nil {
		return canceled
	}
	if err != nil || string(*witness.Head)+"\n" != string(head) {
		return api(ports.ErrHostGitConflict)
	}
	return nil
}

func removedWorktree(ctx context.Context, wt ports.Worktree) error {
	list, err := cleanupGit(ctx, wt.Task.Repository.Root, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return err
	}
	for _, line := range strings.Split(string(list), "\x00") {
		if line == "worktree "+wt.Path {
			return api(ports.ErrRequestUnresolved)
		}
	}
	return nil
}

// ProjectCleanup is the local CLI cleanup entry point. Parent cleanup uses the
// parent authority and returns per-checkout receipts. Standalone cleanup keeps
// its existing command contract.
func (a *Local) ProjectCleanup(ctx context.Context, c ports.Caller, req ports.CleanupRequest) (any, error) {
	if !trustedLocal(c) {
		return nil, api(ports.ErrForbidden)
	}
	call, cancel := rpc(ctx)
	_, other, err := a.selectTask(call, c, ports.OpCleanup, targetOf(req.TaskID))
	cancel()
	if err != nil {
		return nil, err
	}
	if p, ok := other.(*ParentCommands); ok {
		snapshot, member, err := p.Service.Target(ctx, c, ports.OpCleanup, targetOf(req.TaskID), "")
		if err != nil {
			return nil, err
		}
		if member != nil || snapshot.Task.ID != req.TaskID {
			return nil, api(ports.ErrParentTaskControl)
		}
		ports.BindIngress(ctx, snapshot.Task, nil, nil)
		return p.Engine.CleanupLocal(ctx, req.TaskID, req.Confirm)
	}
	return a.Cleanup(ctx, c, req)
}
