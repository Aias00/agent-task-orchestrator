package gitops

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"golang.org/x/sys/unix"
)

var _ ports.Worktrees = (*Repository)(nil)
var _ ports.Products = (*Repository)(nil)
var _ ports.ProductRetention = (*Repository)(nil)
var _ ports.FullProductDiff = (*Repository)(nil)

// Repository implements local worktrees and product storage. The owner supplies
// the frozen spec from durable state for every read or write of a prior task.
type Repository struct {
	WorktreesDir string
	LocalStorage *LocalWorktreeStorage
	ArtifactsDir string
	FrozenSpec   func(context.Context, ports.TaskBinding) (ports.FrozenSpec, error)
	// CanonicalJSON is the shared contract codec for embedded acceptance evidence.
	CanonicalJSON           func(ports.JSONDocument) ([]byte, error)
	ResolveArtifactEvidence func(context.Context, ports.Worktree, ports.Product) (ArtifactEvidence, error)
}

var (
	taskPattern    = regexp.MustCompile(`^task-[0-9a-f]{32}$`)
	oidPattern     = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)
	digestPattern  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	gitEnvironment = []string{"PATH=/usr/bin:/bin", "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1", "GIT_NO_REPLACE_OBJECTS=1", "GIT_ALLOW_PROTOCOL="}
)

func taskID(task ports.TaskBinding) ports.TaskID {
	if task.LocalTaskID != nil {
		return *task.LocalTaskID
	}
	return task.ID
}

func failure(code ports.ErrorCode, msg string) error {
	return &ports.APIError{Code: code, Message: msg}
}

func git(ctx context.Context, root string, env []string, input []byte, args ...string) ([]byte, error) {
	data, _, err := gitLimit(ctx, root, env, input, 64*1024*1024, args...)
	return data, err
}

var errGitLimit = errors.New("Git output exceeds collection limit")

type boundedBuffer struct {
	buf      bytes.Buffer
	limit    int64
	exceeded bool
	cancel   context.CancelFunc
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	room := b.limit - int64(b.buf.Len())
	if int64(len(p)) > room {
		n, _ := b.buf.Write(p[:int(room)])
		b.exceeded = true
		if b.cancel != nil {
			b.cancel()
		}
		return n, errGitLimit
	}
	return b.buf.Write(p)
}

// ReadOnlyGit executes a hardened, bounded Git command rooted at root using
// the fixed system git binary, suppressed global/system configs, disabled
// hooks/fsmonitor/submodules/protocols, a 30s timeout, and optional filter.*/merge.*
// driver neutralization.
func ReadOnlyGit(ctx context.Context, root string, suppressFilters bool, limit int64, args ...string) ([]byte, int, error) {
	var env []string
	if suppressFilters {
		var err error
		env, err = checkoutEnv(ctx, root)
		if err != nil {
			return nil, -1, err
		}
	}
	return gitLimit(ctx, root, env, nil, limit, args...)
}

func gitLimit(ctx context.Context, root string, env []string, input []byte, limit int64, args ...string) ([]byte, int, error) {
	var cancel context.CancelFunc
	if _, ok := ctx.Deadline(); ok {
		ctx, cancel = context.WithCancel(ctx)
	} else {
		ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
	}
	defer cancel()
	cmd := gitCommand(ctx, root, env, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := unix.Kill(-cmd.Process.Pid, unix.SIGKILL)
		if errors.Is(err, unix.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = 2 * time.Second
	if input != nil {
		cmd.Stdin = bytes.NewReader(input)
	}
	out := boundedBuffer{limit: limit, cancel: cancel}
	cmd.Stdout = &out
	err := cmd.Run()
	if out.exceeded {
		return out.buf.Bytes(), -1, errGitLimit
	}
	if ctx.Err() != nil {
		return out.buf.Bytes(), -1, ctx.Err()
	}
	if err == nil {
		return out.buf.Bytes(), 0, nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return out.buf.Bytes(), exit.ExitCode(), err
	}
	return out.buf.Bytes(), -1, err
}

func gitCommand(ctx context.Context, root string, env []string, args ...string) *exec.Cmd {
	prefix := []string{"-C", root, "-c", "safe.directory=" + root, "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "submodule.recurse=false", "-c", "protocol.allow=never", "-c", "core.pager=cat"}
	cmd := exec.CommandContext(ctx, "/usr/bin/git", append(prefix, args...)...)
	if env == nil {
		env = gitEnvironment
	}
	cmd.Env = env
	return cmd
}

func gitText(ctx context.Context, root string, env []string, args ...string) (string, error) {
	out, err := git(ctx, root, env, nil, args...)
	return strings.TrimSuffix(string(out), "\n"), err
}

func checkoutEnv(ctx context.Context, root string) ([]string, error) {
	raw, code, err := gitLimit(ctx, root, nil, nil, 4<<20, "config", "--includes", "--null", "--name-only", "--get-regexp", `^(filter|merge)\.`)
	if err != nil && code != 1 {
		return nil, err
	}
	overrides := map[string]string{}
	for _, key := range nul(raw) {
		dot := strings.LastIndexByte(key, '.')
		if dot < 0 {
			return nil, failure(ports.ErrBindingChanged, "invalid repository filter key")
		}
		name := key[:dot]
		if strings.HasPrefix(name, "filter.") {
			for _, field := range []string{"process", "smudge", "clean"} {
				overrides[name+"."+field] = ""
			}
			overrides[name+".required"] = "false"
		}
		if strings.HasPrefix(name, "merge.") {
			overrides[name+".driver"] = "false"
		}
	}
	env := append(append([]string(nil), gitEnvironment...), fmt.Sprintf("GIT_CONFIG_COUNT=%d", len(overrides)))
	for i, key := range sortedKeys(overrides) {
		env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, key), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, overrides[key]))
	}
	return env, nil
}

func nul(data []byte) []string {
	if len(data) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(data), "\x00"), "\x00")
}

func sha(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

func sortedKeys[V any](items map[string]V) []string {
	keys := make([]string, 0, len(items))
	for key := range items {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func canonical(value any) ([]byte, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	raw := bytes.TrimSuffix(buf.Bytes(), []byte{'\n'})
	// Go's encoder forces these escapes even with HTML escaping disabled.
	var normalized bytes.Buffer
	for i := 0; i < len(raw); i++ {
		if raw[i] == '\\' && i+1 < len(raw) {
			switch {
			case bytes.HasPrefix(raw[i:], []byte(`\u2028`)):
				normalized.WriteRune('\u2028')
				i += 5
				continue
			case bytes.HasPrefix(raw[i:], []byte(`\u2029`)):
				normalized.WriteRune('\u2029')
				i += 5
				continue
			default:
				normalized.WriteByte(raw[i])
				i++
			}
		}
		normalized.WriteByte(raw[i])
	}
	return normalized.Bytes(), nil
}

func validPath(path string) bool {
	if strings.ContainsRune(path, 0) {
		return false
	}
	for _, part := range strings.Split(path, "/") {
		if part == "" || part == "." || part == ".." || strings.EqualFold(part, ".git") {
			return false
		}
	}
	return true
}

func inside(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func privateDir(path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return failure(ports.ErrBindingChanged, "host directory must be absolute and normalized")
	}
	if err := os.MkdirAll(path, 0700); err != nil {
		return err
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil || real != path || !fi.IsDir() || fi.Mode().Perm()&0077 != 0 {
		return failure(ports.ErrBindingChanged, "host directory is not private")
	}
	var st unix.Stat_t
	if err = unix.Lstat(path, &st); err != nil {
		return err
	}
	if int(st.Uid) != os.Getuid() {
		return failure(ports.ErrBindingChanged, "host directory is not owned by ATO")
	}
	return nil
}

func readRegular(path string, max int64) ([]byte, error) {
	return readRegularAt(unix.AT_FDCWD, path, max)
}

func readRegularAt(dir int, path string, max int64) ([]byte, error) {
	fd, err := unix.Openat(dir, path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Size() > max {
		return nil, failure(ports.ErrInvalidEvidence, "unexpected local file type or size")
	}
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err == nil && int64(len(data)) > max {
		return nil, failure(ports.ErrInvalidEvidence, "local file exceeds size limit")
	}
	return data, err
}

func checkUTF8(s string) error {
	if !utf8.ValidString(s) {
		return failure(ports.ErrInvalidEvidence, "legacy product paths and symlink targets must be UTF-8")
	}
	return nil
}
