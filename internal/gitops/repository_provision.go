package gitops

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"golang.org/x/sys/unix"
)

const managedOriginFile = "ato-managed-origin"

// ManagedRepositoryRoot is an existing, private directory owned by the node
// operator. Every operation revalidates the canonical path.
func ManagedRepositoryRoot(root string) error {
	bad := failure(ports.ErrInvalidRepo, "managed repository root must be an existing private canonical directory")
	if !filepath.IsAbs(root) || filepath.Clean(root) != root || root == "/" {
		return bad
	}
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil || resolved != root {
		return bad
	}
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 || int(info.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() {
		return bad
	}
	return nil
}

func OpenManagedRepository(ctx context.Context, root string, alias ports.RepoAlias) (ports.Repository, error) {
	var empty ports.Repository
	if !contract.IsManagedRepoAlias(alias) {
		return empty, failure(ports.ErrInvalidRepo, "invalid managed repository alias")
	}
	if err := ManagedRepositoryRoot(root); err != nil {
		return empty, err
	}
	path := filepath.Join(root, string(alias))
	repo := ports.Repository{Alias: alias, Root: path, Key: ports.RepoKey(filepath.Join(path, ".git"))}
	if err := verifyRoot(ctx, path, repo.Key); err != nil {
		return empty, err
	}
	// Require an ordinary checkout with its own Git directory.
	gitdir, err := os.Lstat(string(repo.Key))
	if err != nil || !gitdir.IsDir() {
		return empty, failure(ports.ErrBindingChanged, "managed repository Git directory changed")
	}
	_, _, err = managedRepositoryEndpoint(ctx, repo)
	if err != nil {
		return empty, err
	}
	return repo, nil
}

func managedRepositoryEndpoint(ctx context.Context, repo ports.Repository) (string, string, error) {
	marker, err := readRegular(filepath.Join(string(repo.Key), managedOriginFile), 4096)
	if err != nil {
		return "", "", failure(ports.ErrBindingChanged, "managed repository origin witness is unavailable")
	}
	var witness ports.ManagedRepository
	if json.Unmarshal(marker, &witness) != nil || witness.Alias != repo.Alias || !validManagedIdentity(witness) {
		return "", "", failure(ports.ErrBindingChanged, "managed repository origin witness is invalid")
	}
	config, err := os.Lstat(filepath.Join(string(repo.Key), "config"))
	if err != nil || !config.Mode().IsRegular() {
		return "", "", failure(ports.ErrBindingChanged, "managed repository config changed")
	}
	address, protocol, err := remoteDeliveryEndpoint(ctx, repo)
	if err != nil || address != witness.Remote {
		return "", "", failure(ports.ErrBindingChanged, "managed repository origin changed")
	}
	return address, protocol, nil
}

func validManagedIdentity(q ports.ManagedRepository) bool {
	remote, err := contract.ManagedRemote(q.Remote)
	return err == nil && remote == q.Remote && contract.ValidAlias(string(q.Owner)) && q.Alias == contract.ManagedRepoAlias(q.Owner, remote)
}

func ProvisionManagedRepository(ctx context.Context, root string, q ports.ManagedRepository) (ports.Repository, error) {
	return provisionManagedRepository(ctx, root, q, func(ctx context.Context, dir, protocol, remote string) error {
		_, err := git(ctx, dir, deliveryEnvironment(protocol), nil, "-c", "http.followRedirects=false",
			"clone", "--template=", "--no-recurse-submodules", "--origin", "origin", "--", remote, ".")
		return err
	})
}

func provisionManagedRepository(ctx context.Context, root string, q ports.ManagedRepository, clone func(context.Context, string, string, string) error) (ports.Repository, error) {
	var empty ports.Repository
	remote := q.Remote
	if !validManagedIdentity(q) {
		return empty, failure(ports.ErrInvalidRepo, "invalid managed repository identity")
	}
	if err := ManagedRepositoryRoot(root); err != nil {
		return empty, err
	}
	path := filepath.Join(root, string(q.Alias))
	open := func() (ports.Repository, error) {
		repo, err := OpenManagedRepository(ctx, root, q.Alias)
		if err != nil {
			return empty, err
		}
		current, _, err := remoteDeliveryEndpoint(ctx, repo)
		if err != nil || current != remote {
			return empty, failure(ports.ErrBindingChanged, "managed repository alias is bound to a different origin")
		}
		return repo, nil
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return open()
	}
	dir, err := os.MkdirTemp(root, ".ato-clone-")
	if err != nil {
		return empty, failure(ports.ErrInvalidRepo, "managed checkout staging directory is unavailable")
	}
	defer os.RemoveAll(dir)
	protocol, _, _ := strings.Cut(remote, "://")
	if err := clone(ctx, dir, protocol, remote); err != nil {
		return empty, failure(ports.ErrInvalidRepo, "managed repository clone failed")
	}
	repo := ports.Repository{Root: dir, Key: ports.RepoKey(filepath.Join(dir, ".git"))}
	if err := verifyRoot(ctx, dir, repo.Key); err != nil {
		return empty, err
	}
	address, _, err := remoteDeliveryEndpoint(ctx, repo)
	if err != nil || address != remote {
		return empty, failure(ports.ErrBindingChanged, "cloned repository origin differs from the request")
	}
	witness, err := json.Marshal(q)
	if err != nil {
		return empty, err
	}
	if err := writeAtomic(filepath.Join(string(repo.Key), managedOriginFile), witness); err != nil {
		return empty, failure(ports.ErrInvalidRepo, "managed repository origin could not be recorded")
	}
	if err := syncCleanupParents(string(repo.Key), dir); err != nil {
		return empty, err
	}
	if err := ManagedRepositoryRoot(root); err != nil {
		return empty, err
	}
	fd, err := openAbsoluteDirectory(root)
	if err != nil {
		return empty, err
	}
	defer unix.Close(fd)
	// Install exactly once, even if a competitor creates an empty directory.
	if err := renameArchive(fd, filepath.Base(dir), fd, string(q.Alias)); err != nil && !errors.Is(err, unix.EEXIST) {
		return empty, failure(ports.ErrInvalidRepo, "managed checkout could not be installed")
	}
	if err := unix.Fsync(fd); err != nil {
		return empty, err
	}
	return open()
}
