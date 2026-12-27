package gitops

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"golang.org/x/sys/unix"
)

const snapshotLimit = 8 << 20

var credentialContent = regexp.MustCompile(`(?im)-----BEGIN [^-\r\n]*PRIVATE KEY-----|\b(?:AKIA|ASIA)[A-Z0-9]{16}\b|\b(?:gh[pousr]_|github_pat_|xox[baprs]-|sk-(?:proj-)?)[A-Za-z0-9_\-]{16,}|^\s*["']?(?:[a-z0-9_.-]*[_-])?(?:api[_-]?key|access[_-]?key|secret|token|password|passwd|credential|client[_-]?secret)["']?\s*[:=]\s*["']?[a-z0-9+/_=.-]{8,}`)

func restrictedPath(name string) bool {
	for _, part := range strings.Split(strings.ToLower(name), "/") {
		switch part {
		case ".git", ".ssh", ".aws", ".gnupg", ".codex", ".ato", ".claude", ".gemini", ".cursor", ".pi",
			".config", ".docker", ".kube", ".azure", ".gcloud", ".netrc", "_netrc", ".git-credentials", ".npmrc", ".pypirc",
			".envrc", ".mcp.json", "node_modules", ".venv", "venv", "id_rsa", "id_ed25519", "id_dsa", "id_ecdsa":
			return true
		}
		switch filepath.Ext(part) {
		case ".pem", ".key", ".p12", ".pfx", ".jks", ".kdbx", ".keystore":
			return true
		}
		for _, prefix := range []string{".env", "credentials", "secrets", "service-account", "service_account"} {
			if part == prefix || strings.HasPrefix(part, prefix+".") || strings.HasPrefix(part, prefix+"-") ||
				strings.HasPrefix(part, prefix+"_") {
				return true
			}
		}
	}
	return false
}

func snapshotPath(name string) bool {
	return len(name) <= 1024 && utf8.ValidString(name) && validPath(name) &&
		!strings.ContainsRune(name, '\\') && !strings.ContainsFunc(name, unicode.IsControl)
}

// CaptureProjectSnapshot records the current visible bytes of selected paths,
// including staged-only changes, untracked files and deletions from HEAD.
func CaptureProjectSnapshot(ctx context.Context, repo ports.Repository, selected []string) (ports.ResourceSnapshot, error) {
	var out ports.ResourceSnapshot
	if err := verifyRoot(ctx, repo.Root, repo.Key); err != nil {
		return out, err
	}
	head, err := gitText(ctx, repo.Root, nil, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil || !oidPattern.MatchString(head) {
		return out, failure(ports.ErrBaseCommitUnavailable, "source HEAD is unavailable")
	}
	out.Base = ports.GitOID(head)
	if len(selected) == 0 {
		return out, nil
	}
	pathspec := make([]string, 0, len(selected))
	for _, name := range selected {
		if !snapshotPath(name) {
			return out, failure(ports.ErrUsage, "select normalized repository-relative paths")
		}
		if !restrictedPath(name) {
			pathspec = append(pathspec, ":(top,literal)"+name)
		}
	}
	if len(pathspec) == 0 {
		return out, nil
	}
	root := repo.Root
	rawTree, err := git(ctx, root, nil, nil, append([]string{"ls-tree", "-rz", head, "--"}, pathspec...)...)
	if err != nil {
		return out, err
	}
	base, err := readEntries(rawTree, false)
	if err != nil {
		return out, err
	}
	// Git's standard ignore rules include repository, per-worktree and user
	// excludes. Only this read-only operation consults global Git config.
	env := slices.DeleteFunc(append([]string{}, gitEnvironment...), func(s string) bool {
		return strings.HasPrefix(s, "GIT_CONFIG_GLOBAL=")
	})
	for _, key := range []string{"HOME", "XDG_CONFIG_HOME"} {
		if val, ok := os.LookupEnv(key); ok && filepath.IsAbs(val) {
			env = append(env, key+"="+val)
		}
	}
	indexArgs := append([]string{"ls-files", "--cached", "--stage", "--full-name", "-z", "--"}, pathspec...)
	index, err := git(ctx, root, env, nil, indexArgs...)
	if err != nil {
		return out, err
	}
	othersArgs := append([]string{"ls-files", "--others", "--exclude-standard", "--full-name", "-z", "--"}, pathspec...)
	others, err := git(ctx, root, env, nil, othersArgs...)
	if err != nil {
		return out, err
	}
	names, gitlinks := map[string]bool{}, map[string]bool{}
	for name, entry := range base {
		names[name], gitlinks[name] = true, entry.mode == "160000"
	}
	for _, line := range nul(index) {
		meta, name, ok := strings.Cut(line, "\t")
		if !ok || !strings.HasSuffix(meta, " 0") {
			return out, failure(ports.ErrHostGitConflict, "selected paths have an unresolved Git index")
		}
		names[name] = true
		gitlinks[name] = gitlinks[name] || strings.HasPrefix(meta, "160000 ")
	}
	for _, name := range nul(others) {
		names[name] = true
	}
	candidates := make([]string, 0, len(names))
	for _, name := range sortedKeys(names) {
		if snapshotPath(name) && !restrictedPath(name) && !gitlinks[name] {
			candidates = append(candidates, name)
		}
	}
	if len(candidates) > 4096 {
		return out, failure(ports.ErrBodyTooLarge, "too many selected paths")
	}
	if len(candidates) == 0 {
		return out, nil
	}
	var ignoreInput strings.Builder
	for _, name := range candidates {
		// A leading "./" keeps names beginning with ":" literal.
		ignoreInput.WriteString("./" + name + "\x00")
	}
	checkIgnore := func() ([]byte, error) {
		ignored, status, err := gitLimit(ctx, root, env, []byte(ignoreInput.String()),
			8<<20, "check-ignore", "--no-index", "-z", "--stdin")
		if status == 1 {
			err = nil
		}
		return ignored, err
	}
	ignoredRaw, err := checkIgnore()
	if err != nil {
		return out, err
	}
	ignored := make(map[string]bool)
	for _, name := range nul(ignoredRaw) {
		ignored[strings.TrimPrefix(name, "./")] = true
	}
	rootFD, err := unix.Open(root, unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return out, err
	}
	defer unix.Close(rootFD)
	remaining := int64(snapshotLimit)
	covered := make(map[string]string)
	replacements := make(map[string]bool)
	for _, name := range candidates {
		if ignored[name] {
			continue
		}
		safe, ancestor, err := snapshotParents(rootFD, name)
		if err != nil {
			return out, err
		}
		if !safe {
			if _, tracked := base[name]; tracked && ancestor != "" {
				covered[name] = ancestor
			}
			continue
		}
		current, err := readVisible(rootFD, name, remaining+1)
		if err != nil {
			return out, err
		}
		prior, tracked := base[name]
		if current == nil || current.kind == unix.S_IFDIR {
			if tracked && prior.mode != "160000" {
				out.Entries = append(out.Entries, ports.SnapshotEntry{SnapshotFile: ports.SnapshotFile{Path: name, Deleted: true}})
			}
			continue
		}
		if current.kind != unix.S_IFREG || current.stat.Nlink != 1 {
			continue
		}
		if int64(len(current.data)) > remaining {
			return out, failure(ports.ErrBodyTooLarge, "selected snapshot exceeds the byte limit")
		}
		if credentialContent.Match(current.data) {
			continue
		}
		if tracked && current.mode() == prior.mode {
			oid, err := gitTextWithInput(ctx, root, current.data, "hash-object", "--no-filters", "--stdin")
			if err != nil {
				return out, err
			}
			if oid == prior.oid {
				continue
			}
		}
		mode := uint32(0644)
		if current.mode() == "100755" {
			mode = 0755
		}
		out.Entries = append(out.Entries, ports.SnapshotEntry{
			SnapshotFile: ports.SnapshotFile{Path: name, Digest: ports.SHA256(sha(current.data)), Size: len(current.data), Mode: mode},
			Data:         current.data,
		})
		replacements[name] = true
		remaining -= int64(len(current.data))
	}
	for name, ancestor := range covered {
		if replacements[ancestor] {
			out.Entries = append(out.Entries, ports.SnapshotEntry{SnapshotFile: ports.SnapshotFile{Path: name, Deleted: true}})
		}
	}
	for name := range base {
		for dir := filepath.Dir(name); dir != "."; dir = filepath.Dir(dir) {
			if replacements[dir] && covered[name] != dir {
				return out, failure(ports.ErrHostGitConflict, "selected file would replace an excluded tracked path")
			}
		}
	}
	slices.SortFunc(out.Entries, func(a, b ports.SnapshotEntry) int { return strings.Compare(a.Path, b.Path) })
	currentHead, err := gitText(ctx, root, nil, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil || currentHead != head {
		return out, failure(ports.ErrBindingChanged, "source HEAD changed while capturing the snapshot")
	}
	for _, check := range []struct {
		args     []string
		expected []byte
	}{{indexArgs, index}, {othersArgs, others}} {
		current, err := git(ctx, root, env, nil, check.args...)
		if err != nil || !bytes.Equal(current, check.expected) {
			return out, failure(ports.ErrBindingChanged, "selected paths changed while capturing the snapshot")
		}
	}
	if current, err := checkIgnore(); err != nil || !bytes.Equal(current, ignoredRaw) {
		return out, failure(ports.ErrBindingChanged, "ignore rules changed while capturing the snapshot")
	}
	return out, nil
}

func gitTextWithInput(ctx context.Context, root string, data []byte, args ...string) (string, error) {
	out, err := git(ctx, root, nil, data, args...)
	return strings.TrimSuffix(string(out), "\n"), err
}

func snapshotParents(root int, name string) (bool, string, error) {
	dir := filepath.Dir(name)
	if dir == "." {
		return true, "", nil
	}
	fd, err := unix.Dup(root)
	if err != nil {
		return false, "", err
	}
	defer func() { unix.Close(fd) }()
	var path string
	for _, part := range strings.Split(dir, "/") {
		path = filepath.Join(path, part)
		next, err := unix.Openat(fd, part, unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if errors.Is(err, unix.ENOENT) {
			return true, "", nil
		}
		if gone(err) {
			var st unix.Stat_t
			if unix.Fstatat(fd, part, &st, unix.AT_SYMLINK_NOFOLLOW) == nil && st.Mode&unix.S_IFMT == unix.S_IFREG {
				return false, path, nil
			}
			return false, "", nil
		}
		if err != nil {
			return false, "", err
		}
		unix.Close(fd)
		fd = next
		var marker unix.Stat_t
		if err := unix.Fstatat(fd, ".git", &marker, unix.AT_SYMLINK_NOFOLLOW); err == nil {
			return false, "", nil
		} else if !errors.Is(err, unix.ENOENT) {
			return false, "", err
		}
	}
	return true, "", nil
}

// ApplyProjectSnapshot is for a newly created, private checkout at the frozen
// base. It writes the working copy only.
func ApplyProjectSnapshot(root string, entries []ports.SnapshotEntry, files []ports.SnapshotFile) error {
	if len(entries) != len(files) {
		return failure(ports.ErrStateCorrupt, "snapshot file manifest differs")
	}
	writes := make(map[string]bool)
	for i, entry := range entries {
		if entry.SnapshotFile != files[i] || !snapshotPath(entry.Path) || restrictedPath(entry.Path) ||
			entry.Deleted && (len(entry.Data) != 0 || entry.Mode != 0 || entry.Size != 0 || entry.Digest != "") ||
			!entry.Deleted && ((entry.Mode != 0644 && entry.Mode != 0755) || int(entry.Size) != len(entry.Data) ||
				string(entry.Digest) != sha(entry.Data) || credentialContent.Match(entry.Data)) {
			return failure(ports.ErrStateCorrupt, "snapshot payload differs from the frozen manifest")
		}
		if !entry.Deleted {
			writes[entry.Path] = true
		}
	}
	fd, err := unix.Open(root, unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	for _, entry := range entries {
		if entry.Deleted {
			if err := applySnapshotEntry(fd, entry); err != nil {
				return err
			}
		}
	}
	emptyDirs := make(map[string]bool)
	for _, entry := range entries {
		if !entry.Deleted {
			continue
		}
		var dirs []string
		for dir := filepath.Dir(entry.Path); dir != "."; dir = filepath.Dir(dir) {
			if writes[dir] {
				for _, path := range dirs {
					emptyDirs[path] = true
				}
				break
			}
			dirs = append(dirs, dir)
		}
	}
	dirs := sortedKeys(emptyDirs)
	slices.Reverse(dirs) // descendants sort after their ancestors
	for _, path := range dirs {
		parent, name, err := parentFD(fd, path)
		if err == nil {
			err = unix.Unlinkat(parent, name, unix.AT_REMOVEDIR)
			unix.Close(parent)
		}
		if err != nil && !errors.Is(err, unix.ENOENT) {
			return err
		}
	}
	for _, entry := range entries {
		if !entry.Deleted {
			if err := applySnapshotEntry(fd, entry); err != nil {
				return err
			}
		}
	}
	return nil
}

func applySnapshotEntry(root int, entry ports.SnapshotEntry) error {
	fd, err := unix.Dup(root)
	if err != nil {
		return err
	}
	defer func() { unix.Close(fd) }()
	parts := strings.Split(entry.Path, "/")
	for _, part := range parts[:len(parts)-1] {
		flags := unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_RDONLY | unix.O_CLOEXEC
		next, err := unix.Openat(fd, part, flags, 0)
		if errors.Is(err, unix.ENOENT) && !entry.Deleted {
			if err = unix.Mkdirat(fd, part, 0755); err == nil {
				next, err = unix.Openat(fd, part, flags, 0)
			}
		}
		if errors.Is(err, unix.ENOENT) && entry.Deleted {
			return nil
		}
		if err != nil {
			return err
		}
		unix.Close(fd)
		fd = next
	}
	name := parts[len(parts)-1]
	if err := unix.Unlinkat(fd, name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		if entry.Deleted || !errors.Is(err, unix.EISDIR) && !errors.Is(err, unix.EPERM) {
			return err
		}
		if err := unix.Unlinkat(fd, name, unix.AT_REMOVEDIR); err != nil {
			return err
		}
	}
	if entry.Deleted {
		return nil
	}
	file, err := unix.Openat(fd, name, unix.O_WRONLY|unix.O_NOFOLLOW|unix.O_EXCL|unix.O_CREAT|unix.O_CLOEXEC, entry.Mode)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(file), name)
	_, err = f.Write(entry.Data)
	return errors.Join(err, f.Close())
}

// ReadProjectPreview reads one regular file from the declared output tree.
func ReadProjectPreview(root, name string, limit int64) ([]byte, error) {
	if !snapshotPath(name) || restrictedPath(name) {
		return nil, failure(ports.ErrNotFound, "preview file is unavailable")
	}
	fd, err := unix.Open(root, unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(fd)
	entry, err := readVisible(fd, name, limit+1)
	if err != nil {
		return nil, err
	}
	if entry == nil || entry.kind != unix.S_IFREG || entry.stat.Nlink != 1 || credentialContent.Match(entry.data) {
		return nil, failure(ports.ErrNotFound, "preview file is unavailable")
	}
	if int64(len(entry.data)) > limit {
		return nil, failure(ports.ErrBodyTooLarge, "preview file exceeds the byte limit")
	}
	return entry.data, nil
}

// RemoveProjectCheckout removes the dedicated preview checkout and its ref
// using the frozen start commit as a compare-and-delete fence.
func (r *Repository) RemoveProjectCheckout(ctx context.Context, wt ports.Worktree) error {
	if err := r.binding(wt); err != nil {
		return err
	}
	root := wt.Task.Repository.Root
	if err := verifyRoot(ctx, root, wt.Task.Repository.Key); err != nil {
		return err
	}
	ref := branchRef(taskID(wt.Task))
	if _, err := os.Lstat(wt.Path); err == nil {
		if head, err := r.branchHead(ctx, wt); err != nil || head != wt.Base {
			return failure(ports.ErrCleanupBlocked, "preview checkout ref changed")
		}
		if err := r.Remove(ctx, wt); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	_, status, err := gitLimit(ctx, root, nil, nil, 4096, "rev-parse", "--verify", "--quiet", ref)
	if status == 1 {
		return nil
	}
	if err != nil {
		return err
	}
	if err := directRef(ctx, root, ref); err != nil {
		return err
	}
	if _, err = git(ctx, root, nil, nil, "update-ref", "--no-deref", "-d", ref, string(wt.Base)); err != nil {
		return failure(ports.ErrCleanupBlocked, "preview checkout ref changed")
	}
	return nil
}

func ProjectPreviewPath(name string) bool {
	return snapshotPath(name) && !restrictedPath(name)
}
