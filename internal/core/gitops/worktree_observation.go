package gitops

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// ObserveCheckout reads linked checkout metadata without running Git, touching
// the index, or changing the ledger. "linked" does not attest to the product.
func ObserveCheckout(wt ports.Worktree) string {
	if !filepath.IsAbs(wt.Path) || !filepath.IsAbs(string(wt.Task.Repository.Key)) || wt.Ref == "" {
		return "unavailable"
	}
	info, err := os.Lstat(wt.Path)
	if errors.Is(err, os.ErrNotExist) {
		return "missing"
	}
	if err != nil {
		return checkoutReadFailure(err)
	}
	if !info.IsDir() {
		return "binding_changed"
	}
	marker := filepath.Join(wt.Path, ".git")
	raw, err := readRegular(marker, 64<<10)
	if err != nil {
		return checkoutReadFailure(err)
	}
	name, ok := strings.CutPrefix(strings.TrimSuffix(string(raw), "\n"), "gitdir: ")
	if !ok || name == "" {
		return "binding_changed"
	}
	dir := resolvePointer(wt.Path, name)
	// Never use a checkout-controlled pointer outside this repository's worktrees.
	if filepath.Dir(dir) != filepath.Join(string(wt.Task.Repository.Key), "worktrees") {
		return "binding_changed"
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return checkoutReadFailure(err)
	}
	if real != dir {
		return "binding_changed"
	}
	back, err := readRegular(filepath.Join(dir, "gitdir"), 64<<10)
	if err != nil {
		return checkoutReadFailure(err)
	}
	if resolvePointer(dir, strings.TrimSuffix(string(back), "\n")) != marker {
		return "binding_changed"
	}
	head, err := readRegular(filepath.Join(dir, "HEAD"), 64<<10)
	if err != nil {
		return checkoutReadFailure(err)
	}
	if strings.TrimSuffix(string(head), "\n") != "ref: refs/heads/"+ports.BranchName(wt.Ref) {
		return "binding_changed"
	}
	return "linked"
}

func resolvePointer(root, target string) string {
	if filepath.IsAbs(target) {
		return filepath.Clean(target)
	}
	return filepath.Join(root, target)
}

func checkoutReadFailure(err error) string {
	if errors.Is(err, os.ErrPermission) {
		return "inaccessible"
	}
	if errors.Is(err, os.ErrNotExist) {
		return "binding_changed"
	}
	return "unavailable"
}
