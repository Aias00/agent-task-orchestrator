package gitops

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"golang.org/x/sys/unix"
)

// CheckCandidatePatch uses the ordinary artifact's binary patch for visible
// files and preserves the staging state separately for the product fingerprint.
func (r *Repository) CheckCandidatePatch(ctx context.Context, wt ports.Worktree, product ports.Product) ([]byte, []byte, error) {
	product.Run.Task = wt.Task
	var node ports.NodeID
	if wt.Task.Node != nil {
		node = wt.Task.Node.Node
	}
	m, err := r.ExportArtifactWithEvidence(ctx, wt, product, ArtifactEvidence{Node: node})
	if err != nil {
		return nil, nil, err
	}
	var visible []byte
	for off := int64(0); ; {
		chunk, err := r.ReadArtifact(ctx, ports.ArtifactReadRequest{TaskID: m.Task, ArtifactID: m.ID, Offset: off})
		if err != nil {
			return nil, nil, err
		}
		visible = append(visible, chunk.Data...)
		if chunk.NextOffset == nil {
			break
		}
		off = *chunk.NextOffset
	}
	env, err := checkoutEnv(ctx, wt.Path)
	if err != nil {
		return nil, nil, err
	}
	index, _, err := gitLimit(ctx, wt.Path, env, nil, artifactLimit+1,
		"diff", "--cached", "--binary", "--full-index", "--no-ext-diff", "--no-textconv", "--no-renames", "--no-color", "HEAD")
	if len(index)+len(visible) > artifactLimit {
		return nil, nil, failure(ports.ErrArtifactTooLarge, "host check candidate patches exceed 4 MiB")
	}
	return visible, index, err
}

// NewCheckCandidateRepository prepares a private repository at the destination
// using only the destination's registered Git object directory as an alternate.
func NewCheckCandidateRepository(ctx context.Context, dir string, repo ports.Repository, spec ports.FrozenSpec) (*Repository, ports.Repository, error) {
	if err := verifyRoot(ctx, repo.Root, repo.Key); err != nil {
		return nil, repo, err
	}
	format, err := gitText(ctx, repo.Root, nil, "rev-parse", "--show-object-format")
	if err != nil {
		return nil, repo, err
	}
	objects, err := gitText(ctx, repo.Root, nil, "rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil {
		return nil, repo, err
	}
	if strings.ContainsAny(objects, "\r\n") {
		return nil, repo, failure(ports.ErrInvalidEvidence, "invalid Git object directory")
	}
	root := filepath.Join(dir, "repository")
	if _, err := git(ctx, dir, nil, nil, "init", "--object-format="+format, root); err != nil {
		return nil, repo, err
	}
	if err := os.WriteFile(filepath.Join(root, ".git/objects/info/alternates"), []byte(objects+"\n"), 0600); err != nil {
		return nil, repo, err
	}
	// Repository.Verify checks the common dir of the created linked worktree.
	repo.Root, repo.Key = root, ports.RepoKey(filepath.Join(root, ".git"))
	spec.Repo = repo
	return &Repository{WorktreesDir: filepath.Join(dir, "worktrees"), FrozenSpec: func(context.Context, ports.TaskBinding) (ports.FrozenSpec, error) {
		return spec, nil
	}}, repo, nil
}

// ApplyCheckCandidate restores visible files relative to the base and an
// independent index relative to the original worker HEAD.
func (r *Repository) ApplyCheckCandidate(ctx context.Context, wt ports.Worktree, head ports.GitOID, visible, index []byte) error {
	env, err := checkoutEnv(ctx, wt.Path)
	if err != nil {
		return err
	}
	if len(visible) > 0 {
		if _, err = git(ctx, wt.Path, env, visible, "apply", "--binary", "--whitespace=nowarn", "-"); err != nil {
			return err
		}
	}
	if head != wt.Base {
		if _, err = git(ctx, wt.Path, env, nil, "update-ref", "HEAD", string(head), string(wt.Base)); err != nil {
			return err
		}
		if _, err = git(ctx, wt.Path, env, nil, "read-tree", string(head)); err != nil {
			return err
		}
	}
	if len(index) > 0 {
		_, err = git(ctx, wt.Path, env, index, "apply", "--cached", "--binary", "--whitespace=nowarn", "-")
	}
	return err
}

// CheckCandidateModes records actual access modes which Git patches normalize.
func (r *Repository) CheckCandidateModes(ctx context.Context, wt ports.Worktree) (map[string]uint32, error) {
	spec, err := r.policy(ctx, wt)
	if err != nil {
		return nil, err
	}
	env, err := checkoutEnv(ctx, wt.Path)
	if err != nil {
		return nil, err
	}
	raw, err := git(ctx, wt.Path, env, nil, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err != nil {
		return nil, err
	}
	root, err := worktreeFD(wt.Path)
	if err != nil {
		return nil, err
	}
	defer unix.Close(root)
	modes := make(map[string]uint32)
	for _, name := range nul(raw) {
		if excluded(name, spec.SharedEnvironmentLinks, false) {
			continue
		}
		fd, leaf, err := parentFD(root, name)
		if gone(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var st unix.Stat_t
		err = unix.Fstatat(fd, leaf, &st, unix.AT_SYMLINK_NOFOLLOW)
		unix.Close(fd)
		if gone(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if st.Mode&unix.S_IFMT == unix.S_IFREG {
			mode := uint32(st.Mode) & 07777
			if mode > 0777 {
				return nil, failure(ports.ErrUnsupportedCapability, "host check candidate has special file mode bits")
			}
			modes[name] = mode
		}
	}
	return modes, nil
}

func (r *Repository) RestoreCheckCandidateModes(ctx context.Context, wt ports.Worktree, modes map[string]uint32) error {
	root, err := worktreeFD(wt.Path)
	if err != nil {
		return err
	}
	defer unix.Close(root)
	for _, name := range slices.Sorted(maps.Keys(modes)) {
		if err := ctx.Err(); err != nil {
			return err
		}
		mode := modes[name]
		if mode > 0777 || excluded(name, nil, true) {
			return failure(ports.ErrInvalidEvidence, "invalid candidate file mode")
		}
		fd, leaf, err := parentFD(root, name)
		if err != nil {
			return err
		}
		file, err := unix.Openat(fd, leaf, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		unix.Close(fd)
		if err != nil {
			return err
		}
		var st unix.Stat_t
		err = unix.Fstat(file, &st)
		if err == nil && st.Mode&unix.S_IFMT != unix.S_IFREG {
			err = failure(ports.ErrInvalidEvidence, "candidate mode refers to a nonregular file")
		}
		if err == nil {
			err = unix.Fchmod(file, mode)
		}
		if err = errors.Join(err, unix.Close(file)); err != nil {
			return err
		}
	}
	return nil
}

func (r *Repository) CheckCandidateIndex(ctx context.Context, wt ports.Worktree) (ports.SHA256, error) {
	env, err := checkoutEnv(ctx, wt.Path)
	if err != nil {
		return "", err
	}
	index, err := git(ctx, wt.Path, env, nil, "ls-files", "--stage", "-v", "-z")
	return ports.SHA256(sha(index)), err
}
