package gitops

import (
	"context"
	"path"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"golang.org/x/sys/unix"
)

var _ ports.CheckFileObserver = (*Repository)(nil)

// ObserveCheckFiles verifies both the files a command will read and their
// inclusion in the Git product that the host would retain.
func (r *Repository) ObserveCheckFiles(ctx context.Context, wt ports.Worktree, spec ports.FrozenSpec) ([]ports.CheckFileViolation, error) {
	if spec.CheckFiles == nil {
		return nil, nil
	}
	root, err := openAbsoluteDirectory(wt.Path)
	if err != nil {
		return nil, contract.ErrorDetail(ports.ErrGuardrailViolation, &wt.Task.ID, "Cannot open the check worktree safely.")
	}
	defer unix.Close(root)
	var violations []ports.CheckFileViolation
	visible := make(map[string][]byte, len(spec.CheckFiles.Files))
	for _, file := range spec.CheckFiles.Files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entry, err := readVisible(root, file.Path, contract.MaxCheckFileBytes+1)
		var reason string
		switch {
		case err != nil:
			reason = "unreadable"
		case entry == nil:
			reason = "missing_or_unsafe_parent"
		case entry.kind != unix.S_IFREG || entry.stat.Nlink != 1 || entry.stat.Mode&07000 != 0:
			reason = "unsafe_file_type"
		case entry.mode() != file.Mode:
			reason = "mode_changed"
		case len(entry.data) > contract.MaxCheckFileBytes || contract.SHA256(entry.data) != file.Digest:
			reason = "content_changed"
		}
		if reason != "" {
			violations = append(violations, ports.CheckFileViolation{Path: file.Path, Reason: reason})
		} else {
			visible[file.Path] = entry.data
		}
	}
	if len(violations) != 0 {
		return violations, nil
	}
	if spec.Contract.CommitOnCompletion {
		raw, err := r.publicationRaw(ctx, wt, spec.SharedEnvironmentLinks, false, nil)
		if err != nil {
			return nil, err
		}
		format, err := gitText(ctx, wt.Path, raw.env, "rev-parse", "--show-object-format")
		if err != nil {
			return nil, err
		}
		for _, file := range spec.CheckFiles.Files {
			oid, err := rawOID(format, visible[file.Path])
			if err != nil {
				return nil, err
			}
			if raw.entries[file.Path] != (entry{file.Mode, oid}) || excluded(file.Path, spec.SharedEnvironmentLinks, true) {
				violations = append(violations, ports.CheckFileViolation{Path: file.Path, Reason: "retained_tree_mismatch"})
			}
		}
		return violations, nil
	}
	env, err := checkoutEnv(ctx, wt.Path)
	if err != nil {
		return nil, err
	}
	index, err := retentionIndex(ctx, wt.Path, env)
	if err != nil {
		return nil, err
	}
	for _, file := range spec.CheckFiles.Files {
		_, included := index[file.Path]
		if !included || underGitlink(index, file.Path) || excluded(file.Path, spec.SharedEnvironmentLinks, false) {
			violations = append(violations, ports.CheckFileViolation{Path: file.Path, Reason: "retained_tree_mismatch"})
		}
	}
	return violations, nil
}

func underGitlink(index entries, name string) bool {
	for name != "." {
		if index[name].mode == "160000" {
			return true
		}
		name = path.Dir(name)
	}
	return false
}

// VerifyCheckTree compares the selected paths in an immutable Git commit or
// tree with the frozen manifest, including when a checkout has been removed.
func VerifyCheckTree(ctx context.Context, repo ports.Repository, tree ports.GitOID, manifest *ports.FrozenCheckFiles) error {
	if manifest == nil {
		return nil
	}
	if !contract.ValidOID(tree) {
		return failure(ports.ErrInvalidEvidence, "invalid retained check tree")
	}
	for _, file := range manifest.Files {
		raw, _, err := gitLimit(ctx, repo.Root, nil, nil, 4096, "ls-tree", "-z", "--full-tree", string(tree), "--", ":(literal)"+file.Path)
		header, name, ok := strings.Cut(string(raw), "\t")
		fields := strings.Fields(header)
		mismatch := failure(ports.ErrGuardrailViolation, "Frozen check file "+file.Path+" (retained_tree_mismatch).")
		if err != nil || !ok || name != file.Path+"\x00" || len(fields) != 3 ||
			fields[0] != file.Mode || fields[1] != "blob" || !contract.ValidOID(ports.GitOID(fields[2])) {
			return mismatch
		}
		data, _, err := gitLimit(ctx, repo.Root, nil, nil, contract.MaxCheckFileBytes+1, "cat-file", "blob", fields[2])
		if err != nil || len(data) > contract.MaxCheckFileBytes || contract.SHA256(data) != file.Digest {
			return mismatch
		}
	}
	return nil
}
