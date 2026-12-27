package cluster

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

var errOutputLimit = contract.Error(ports.ErrArtifactTooLarge, nil)

type cappedOutput struct {
	buf      bytes.Buffer
	limit    int
	cancel   context.CancelFunc
	exceeded bool
}

func (w *cappedOutput) Write(p []byte) (int, error) {
	if len(p) > w.limit-w.buf.Len() {
		w.exceeded = true
		w.cancel()
		return 0, errOutputLimit
	}
	return w.buf.Write(p)
}

func bundleGit(ctx context.Context, root string, input []byte, limit int, args ...string) ([]byte, error) {
	c, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	options := []string{"-C", root, "-c", "safe.directory=" + root, "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "submodule.recurse=false",
		"-c", "protocol.allow=never", "-c", "gc.auto=0", "-c", "maintenance.auto=false"}
	cmd := exec.CommandContext(c, "/usr/bin/git", append(options, args...)...)
	// A Git subprocess can inherit the pipes after its parent is canceled.
	cmd.WaitDelay = time.Second
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1", "GIT_NO_REPLACE_OBJECTS=1", "GIT_ALLOW_PROTOCOL="}
	cmd.Stdin = bytes.NewReader(input)
	out := &cappedOutput{limit: limit, cancel: cancel}
	cmd.Stdout = out
	err := cmd.Run()
	if out.exceeded {
		return nil, errOutputLimit
	}
	if err != nil {
		if c.Err() != nil {
			return nil, c.Err()
		}
		return nil, err
	}
	return out.buf.Bytes(), nil
}

func bundleGitText(ctx context.Context, root string, args ...string) (string, error) {
	b, err := bundleGit(ctx, root, nil, 8<<20, args...)
	return strings.TrimSpace(string(b)), err
}

func verifyRepository(ctx context.Context, repo ports.Repository) error {
	if !filepath.IsAbs(repo.Root) || !filepath.IsAbs(string(repo.Key)) {
		return contract.Error(ports.ErrInvalidRepo, nil)
	}
	root, err := filepath.EvalSymlinks(repo.Root)
	if err != nil || root != repo.Root {
		return contract.Error(ports.ErrBindingChanged, nil)
	}
	top, err := bundleGitText(ctx, root, "rev-parse", "--path-format=absolute", "--show-toplevel")
	if err != nil || top != repo.Root {
		return contract.Error(ports.ErrBindingChanged, nil)
	}
	common, err := bundleGitText(ctx, root, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return err
	}
	key, err := filepath.EvalSymlinks(common)
	if err != nil || key != string(repo.Key) {
		return contract.Error(ports.ErrBindingChanged, nil)
	}
	return nil
}

func publishRef(ctx context.Context, root, ref string, commit ports.GitOID) error {
	if _, err := bundleGitText(ctx, root, "symbolic-ref", "--quiet", ref); !gitExit(err, 1) {
		return invalidBundle()
	}
	if _, err := bundleGitText(ctx, root, "update-ref", "--no-deref", ref, string(commit), strings.Repeat("0", len(commit))); err == nil {
		return nil
	}
	// Replay of the identical CAS is safe. Never overwrite a different tip.
	if tip, err := bundleGitText(ctx, root, "show-ref", "--verify", "--hash", ref); err != nil || tip != string(commit) {
		return contract.Error(ports.ErrProductChanged, nil)
	}
	if _, err := bundleGitText(ctx, root, "symbolic-ref", "--quiet", ref); !gitExit(err, 1) {
		return invalidBundle()
	}
	return nil
}

func gitExit(err error, n int) bool {
	var status *exec.ExitError
	return errors.As(err, &status) && status.ExitCode() == n
}

func verifyObjectSizes(ctx context.Context, root string, base, commit ports.GitOID) error {
	if base == commit {
		return nil
	}
	oids, err := bundleGit(ctx, root, nil, 8<<20, "rev-list", "--objects", "--no-object-names", string(commit), "^"+string(base))
	if err != nil {
		return err
	}
	sizes, err := bundleGit(ctx, root, oids, 8<<20, "cat-file", "--batch-check=%(objectsize)")
	if err != nil {
		return err
	}
	var total int64
	for _, line := range strings.Fields(string(sizes)) {
		n, err := strconv.ParseInt(line, 10, 64)
		if err != nil || n < 0 {
			return invalidBundle()
		}
		if n > maxObjectBytes-total {
			return contract.Error(ports.ErrArtifactTooLarge, nil)
		}
		total += n
	}
	return nil
}

func (s Bundles) importGit(ctx context.Context, repo ports.Repository, m ports.BundleManifest, w bundleWire, data []byte, path string) error {
	format, err := bundleGitText(ctx, repo.Root, "rev-parse", "--show-object-format")
	if err != nil || (format != "sha1" && format != "sha256") || (format == "sha256") != (len(m.Commit) == 64) {
		return invalidBundle()
	}
	pack, err := bundleHeader(ctx, repo.Root, m, data, format)
	if err != nil {
		return err
	}
	if err = boundPack(pack, len(m.Commit)/2); err != nil {
		return err
	}
	q, err := os.MkdirTemp(s.Directory, "quarantine-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(q)
	if _, err = bundleGitText(ctx, q, "init", "--bare", "--object-format="+format); err != nil {
		return err
	}
	objects, err := bundleGitText(ctx, repo.Root, "rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil || !filepath.IsAbs(objects) || strings.ContainsAny(objects, "\r\n") {
		return invalidBundle()
	}
	if err = os.WriteFile(filepath.Join(q, "objects", "info", "alternates"), []byte(objects+"\n"), 0600); err != nil {
		return err
	}
	if _, err = bundleGitText(ctx, q, "bundle", "verify", path); err != nil {
		return invalidBundle()
	}
	if _, err = bundleGitText(ctx, q, "bundle", "unbundle", path); err != nil {
		return invalidBundle()
	}
	parents, commits, err := graph(ctx, q, m.Base, m.Commit, m.Tree)
	if err != nil || !slices.Equal(parents, w.Parents) || !slices.Equal(commits, w.Commits) {
		return invalidBundle()
	}
	if _, err = bundleGitText(ctx, q, "fsck", "--strict", "--no-reflogs", "--no-dangling", string(m.Commit)); err != nil {
		return invalidBundle()
	}
	// The byte stream has already been checked in an isolated repository.
	// Indexing it imports objects only. The destination ref uses a separate CAS.
	if _, err = bundleGit(ctx, repo.Root, pack, 4096, "index-pack", "--stdin", "--fix-thin", "--strict"); err != nil {
		return invalidBundle()
	}
	tree, err := bundleGitText(ctx, repo.Root, "rev-parse", "--verify", string(m.Commit)+"^{tree}")
	if err != nil || tree != string(m.Tree) {
		return invalidBundle()
	}
	return nil
}

func bundleHeader(ctx context.Context, root string, m ports.BundleManifest, data []byte, format string) ([]byte, error) {
	if i := bytes.IndexByte(data, '\n'); i < 0 || i > 32 {
		return nil, invalidBundle()
	}
	i := bytes.IndexByte(data, '\n')
	version := string(data[:i])
	if version != "# v2 git bundle" && version != "# v3 git bundle" {
		return nil, invalidBundle()
	}
	if version == "# v2 git bundle" && format != "sha1" {
		return nil, invalidBundle()
	}
	advertised, objectFormat := false, false
	rest := data[i+1:]
	for lines := 0; lines < maxCommits+8; lines++ {
		end := bytes.IndexByte(rest, '\n')
		if end < 0 || end >= 4096 {
			return nil, invalidBundle()
		}
		line := string(rest[:end])
		rest = rest[end+1:]
		switch {
		case line == "":
			if !advertised || version == "# v3 git bundle" && !objectFormat {
				return nil, invalidBundle()
			}
			return rest, nil
		case strings.HasPrefix(line, "@"):
			if version != "# v3 git bundle" || objectFormat || line != "@object-format="+format || advertised {
				return nil, invalidBundle()
			}
			objectFormat = true
		case strings.HasPrefix(line, "-"):
			oid, _, _ := strings.Cut(line[1:], " ")
			if advertised || len(oid) != len(m.Base) || !contract.ValidOID(ports.GitOID(oid)) {
				return nil, invalidBundle()
			}
			if _, err := bundleGitText(ctx, root, "merge-base", "--is-ancestor", oid, string(m.Base)); err != nil {
				return nil, invalidBundle()
			}
		default:
			if advertised || line != string(m.Commit)+" "+m.Ref {
				return nil, invalidBundle()
			}
			advertised = true
		}
	}
	return nil, invalidBundle()
}

func boundPack(pack []byte, hashBytes int) error {
	if len(pack) < 12+hashBytes || string(pack[:4]) != "PACK" {
		return invalidBundle()
	}
	version, count := binary.BigEndian.Uint32(pack[4:8]), binary.BigEndian.Uint32(pack[8:12])
	if (version != 2 && version != 3) || count > maxObjectBytes {
		return invalidBundle()
	}
	r := bytes.NewReader(pack[12 : len(pack)-hashBytes])
	var inflated, resolved uint64
	for i := uint32(0); i < count; i++ {
		first, err := r.ReadByte()
		if err != nil {
			return invalidBundle()
		}
		kind := (first >> 4) & 7
		if kind != 1 && kind != 2 && kind != 3 && kind != 4 && kind != 6 && kind != 7 {
			return invalidBundle()
		}
		size := uint64(first & 15)
		for shift := uint(4); first&128 != 0; shift += 7 {
			first, err = r.ReadByte()
			if err != nil || shift >= 64 || (uint64(first&127)<<shift)>>shift != uint64(first&127) {
				return invalidBundle()
			}
			size |= uint64(first&127) << shift
		}
		if size > maxObjectBytes-inflated {
			return contract.Error(ports.ErrArtifactTooLarge, nil)
		}
		inflated += size
		delta := kind == 6 || kind == 7
		if kind == 6 {
			for groups := 0; ; groups++ {
				b, err := r.ReadByte()
				if err != nil || groups >= 10 {
					return invalidBundle()
				}
				if b&128 == 0 {
					break
				}
			}
		} else if kind == 7 {
			if r.Len() < hashBytes {
				return invalidBundle()
			}
			_, _ = r.Seek(int64(hashBytes), io.SeekCurrent)
		}
		actual, target, err := inflateObject(r, size, delta)
		if err != nil || actual != size {
			return invalidBundle()
		}
		if target > maxObjectBytes-resolved {
			return contract.Error(ports.ErrArtifactTooLarge, nil)
		}
		resolved += target
	}
	if r.Len() != 0 {
		return invalidBundle()
	}
	return nil
}

func inflateObject(r *bytes.Reader, size uint64, delta bool) (uint64, uint64, error) {
	z, err := zlib.NewReader(r)
	if err != nil {
		return 0, 0, err
	}
	defer z.Close()
	stream := io.LimitReader(z, int64(size)+1)
	target := size
	var used int
	if delta {
		var prefix [20]byte
		used, err = io.ReadFull(stream, prefix[:min(len(prefix), int(size))])
		if err != nil {
			return 0, 0, err
		}
		_, n := binary.Uvarint(prefix[:used])
		if n <= 0 {
			return 0, 0, invalidBundle()
		}
		var m int
		target, m = binary.Uvarint(prefix[n:used])
		if m <= 0 {
			return 0, 0, invalidBundle()
		}
	}
	n, err := io.Copy(io.Discard, stream)
	return uint64(n) + uint64(used), target, err
}
