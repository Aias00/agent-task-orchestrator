package gitops

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"golang.org/x/sys/unix"
)

func verifyLandingRefName(ctx context.Context, root, name string) error {
	refs, err := gitText(ctx, root, nil, "for-each-ref", "--format=%(refname)", name)
	if err != nil {
		return err
	}
	if refs != name {
		return failure(ports.ErrHostGitConflict, "primary branch does not have an unambiguous reference name")
	}
	return nil
}

type landingRefIdentity struct {
	name, common string
	loose, lock  os.FileInfo
}

func readLandingRefIdentity(ctx context.Context, root, common, name string, prepared bool) (landingRefIdentity, error) {
	id := landingRefIdentity{name: name, common: common}
	format, err := gitText(ctx, root, nil, "rev-parse", "--show-ref-format")
	if err != nil {
		return id, err
	}
	switch format {
	case "reftable":
		return id, nil
	case "files", "--show-ref-format": // Older Git only supports files.
	default:
		return id, failure(ports.ErrHostGitConflict, "unsupported Git reference storage for landing")
	}
	path := filepath.Join(common, name)
	id.loose, err = optionalRefFile(path)
	if err != nil || !prepared {
		return id, err
	}
	id.lock, err = os.Stat(path + ".lock")
	if err != nil {
		return id, failure(ports.ErrHostGitConflict, "prepared target reference lock cannot be verified")
	}
	return id, nil
}

func optionalRefFile(path string) (os.FileInfo, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ENOTDIR) {
		return nil, nil
	}
	return info, err
}

func (id landingRefIdentity) rejectAlias(name string) error {
	if name == "" || name == id.name || id.loose == nil && id.lock == nil {
		return nil
	}
	if !strings.HasPrefix(name, "refs/") || filepath.Clean(name) != name {
		return failure(ports.ErrHostGitConflict, "a branch reference name could not be verified for landing")
	}
	path := filepath.Join(id.common, name)
	for _, file := range []struct {
		info   os.FileInfo
		suffix string
	}{{id.loose, ""}, {id.lock, ".lock"}} {
		if file.info == nil {
			continue
		}
		other, err := optionalRefFile(path + file.suffix)
		if err != nil {
			return err
		}
		if os.SameFile(file.info, other) {
			return failure(ports.ErrHostGitConflict, "target branch aliases a differently named reference")
		}
	}
	return nil
}

// In the files backend the prepared lock occupies the exact loose ref path
// the CAS will install (with a .lock suffix). Checking its filesystem identity
// also covers packed refs and unborn branches that have no loose file yet.
func (r *Repository) verifyPreparedLandingRef(ctx context.Context, root, common, name string) error {
	id, err := readLandingRefIdentity(ctx, root, common, name, true)
	if err != nil || id.lock == nil {
		return err
	}
	names, err := gitText(ctx, root, nil, "for-each-ref", "--format=%(refname)", "refs/heads/")
	if err != nil {
		return err
	}
	for other := range strings.SplitSeq(names, "\n") {
		if err := id.rejectAlias(other); err != nil {
			return err
		}
	}
	_, err = r.landingWorktrees(ctx, root, id)
	return err
}
