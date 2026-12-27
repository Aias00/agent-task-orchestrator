package gitops

import (
	"context"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// ReadGitAttachment reads a bounded snapshot from a previously authorized
// repository. It uses Git objects directly, without filters or checkout.
func ReadGitAttachment(ctx context.Context, repo ports.Repository, ref ports.GitAttachment) (string, error) {
	commit := string(ref.Commit)
	if !oidPattern.MatchString(commit) || ref.Path != "" && !validPath(ref.Path) {
		return "", failure(ports.ErrInvalidEvidence, "Invalid commit or repository path.")
	}
	target, err := gitText(ctx, repo.Root, nil, "rev-parse", "--verify", "--end-of-options", commit+"^{commit}")
	if err != nil || target != commit {
		return "", failure(ports.ErrNotFound, "The committed reference is unavailable.")
	}
	kind := "commit"
	if ref.Path != "" {
		entry, _, err := gitLimit(ctx, repo.Root, nil, nil, 16<<10, "--literal-pathspecs", "ls-tree", "-z", commit, "--", ref.Path)
		if err != nil {
			return "", failure(ports.ErrNotFound, "The committed path is unavailable.")
		}
		meta, name, ok := strings.Cut(strings.TrimSuffix(string(entry), "\x00"), "\t")
		fields := strings.Fields(meta)
		if !ok || name != ref.Path || len(fields) != 3 || (fields[0] != "100644" && fields[0] != "100755") ||
			fields[1] != "blob" || !oidPattern.MatchString(fields[2]) {
			return "", failure(ports.ErrInvalidEvidence, "The reference must identify a committed regular file.")
		}
		kind, target = "blob", fields[2]
	}
	body, _, err := gitLimit(ctx, repo.Root, nil, nil, 65537, "cat-file", kind, target)
	if err != nil || len(body) > 65536 {
		return "", failure(ports.ErrInvalidEvidence, "The attachment exceeds the supported size or is unavailable.")
	}
	return string(body), nil
}
