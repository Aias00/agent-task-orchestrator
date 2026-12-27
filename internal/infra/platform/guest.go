package platform

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"golang.org/x/sys/unix"
)

const verifyGuest = `
if [ "$(/usr/bin/uname -s)" != Darwin ] ||
    ! /usr/sbin/sysctl -n hw.model | /usr/bin/grep -Eq '^VirtualMac[0-9]+,[0-9]+$'; then
    echo 'ato guest-test: expected Darwin with a VirtualMac hw.model' >&2
    exit 2
fi
`
const runGuest = verifyGuest + `
umask 077
directory=$(/usr/bin/mktemp -d /private/tmp/ato-guest-test.XXXXXXXXXX) || exit 2
cleanup() {
    cd / && /bin/rm -rf -- "$directory" || echo "ato guest-test: cleanup failed for $directory" >&2
}
trap cleanup EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM
/bin/mkdir "$directory/source" || exit 2
/usr/bin/tar -xkf - --no-same-owner --no-same-permissions -C "$directory" || exit 2
if [ ! -f "$directory/command.sh" ]; then
    echo 'ato guest-test: incomplete source transfer' >&2
    exit 2
fi
cd "$directory/source" || exit 2
/bin/bash "$directory/command.sh" </dev/null
`

type GuestSettings struct {
	Port           int    `json:"port"`
	User           string `json:"user"`
	IdentityFile   string `json:"identity_file"`
	KnownHostsFile string `json:"known_hosts_file"`
}

type GuestTester struct {
	ATOHome  string
	Settings *GuestSettings
	Exec     guestExecutor
}

type guestExecutor interface {
	Run(context.Context, ports.ExecRequest, ports.ExecHooks) (ports.ProcessResult, error)
	RunStream(context.Context, ports.ExecRequest, ports.ExecHooks, func(io.Writer) error) (ports.ProcessResult, error)
}

var _ ports.GuestTest = GuestTester{}
var guestUser = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_.-]*$`)

func guestError(detail string) error { return &ports.APIError{Code: ports.ErrUsage, Message: detail} }

func (g GuestTester) sshArgs(root string) ([]string, error) {
	if g.Settings == nil {
		return nil, guestError("macOS test guest is unavailable without explicit configuration (macos_test_guest)")
	}
	cfg := *g.Settings
	if cfg.Port < 1 || cfg.Port > 65535 || !guestUser.MatchString(cfg.User) {
		return nil, guestError("invalid macOS guest port or user")
	}
	home, err := filepath.EvalSymlinks(g.ATOHome)
	if err != nil || !filepath.IsAbs(home) {
		return nil, guestError("ATO_HOME is unavailable")
	}
	auth := func(path string, forbidden uint32) (string, error) {
		if path == "" {
			return "", guestError("empty guest SSH authorization path")
		}
		if !filepath.IsAbs(path) {
			path = filepath.Join(home, path)
		}
		path, err := filepath.EvalSymlinks(path)
		if err != nil || !PathWithin(path, home) || PathWithin(path, root) || strings.ContainsFunc(path, func(c rune) bool { return c < 32 || c == 127 || strings.ContainsRune(`%$"\`, c) }) {
			return "", guestError("guest authorization files must be inside ATO_HOME and outside the source tree")
		}
		var st unix.Stat_t
		if err := unix.Lstat(path, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || uint32(st.Mode)&forbidden != 0 {
			return "", guestError("guest authorization path must be a regular file with restricted permissions")
		}
		return path, nil
	}
	identity, err := auth(cfg.IdentityFile, 0077)
	if err != nil {
		return nil, err
	}
	known, err := auth(cfg.KnownHostsFile, 0022)
	if err != nil {
		return nil, err
	}
	raw, err := ReadRegularFile(known, 4096)
	if err != nil {
		return nil, guestError("guest host-key pin is unavailable")
	}
	port := strconv.Itoa(cfg.Port)
	alias := "[127.0.0.1]:" + port
	if !guestPin(raw, alias) {
		return nil, guestError("guest known_hosts must pin one Ed25519 key for its loopback port")
	}
	if !executableFile("/usr/bin/ssh") {
		return nil, guestError("system OpenSSH client is unavailable")
	}
	argv := []string{"/usr/bin/ssh", "-F", "/dev/null", "-T", "-4", "-p", port, "-l", cfg.User, "-i", identity}
	opts := []string{"BatchMode=yes", "ConnectionAttempts=1", "ConnectTimeout=5", "ServerAliveInterval=10", "ServerAliveCountMax=2",
		"StrictHostKeyChecking=yes", "UpdateHostKeys=no", "VerifyHostKeyDNS=no", "CheckHostIP=no", "GlobalKnownHostsFile=none",
		`UserKnownHostsFile="` + known + `"`, "HostKeyAlias=" + alias, "HostKeyAlgorithms=ssh-ed25519", "IdentitiesOnly=yes", "IdentityAgent=none",
		"CertificateFile=none", "PreferredAuthentications=publickey", "ForwardAgent=no", "ForwardX11=no", "ClearAllForwardings=yes"}
	for _, option := range opts {
		argv = append(argv, "-o", option)
	}
	return append(argv, "127.0.0.1"), nil
}

func guestPin(raw []byte, alias string) bool {
	if len(raw) > 4096 {
		return false
	}
	var record []string
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if record != nil {
			return false
		}
		record = strings.Fields(line)
	}
	if len(record) < 3 || record[0] != alias || record[1] != "ssh-ed25519" {
		return false
	}
	key, err := base64.StdEncoding.Strict().DecodeString(record[2])
	return err == nil && len(key) == 51 && bytes.HasPrefix(key, []byte("\x00\x00\x00\x0bssh-ed25519\x00\x00\x00\x20"))
}

func shellQuote(arg string) string { return "'" + strings.ReplaceAll(arg, "'", "'\\''") + "'" }

type guestArchiveError struct{ error }

func (e guestArchiveError) Unwrap() error { return e.error }

func (g GuestTester) RunGuestTest(ctx context.Context, q ports.GuestTestRequest, hooks ports.ExecHooks) (ports.ProcessResult, error) {
	var out ports.ProcessResult
	if len(q.Argv) == 0 || q.Argv[0] == "" {
		return out, guestError("guest-test requires a command after --")
	}
	for _, arg := range q.Argv {
		if strings.IndexByte(arg, 0) != -1 {
			return out, guestError("guest command contains NUL")
		}
	}
	root, err := filepath.EvalSymlinks(q.Worktree)
	if err != nil || !filepath.IsAbs(root) {
		return out, guestError("guest source root is unavailable")
	}
	ssh, err := g.sshArgs(root)
	if err != nil {
		return out, err
	}
	names, links, err := g.guestFiles(ctx, root)
	if err != nil {
		return out, err
	}
	req := ports.ExecRequest{Role: ports.ProcessCheck, Directory: root, NewSession: true,
		Env: []string{"PATH=/usr/bin:/bin", "LC_ALL=C"}, Argv: append(append([]string{}, ssh...), "/bin/sh -c "+shellQuote(verifyGuest))}
	probe, cancel := context.WithTimeout(ctx, 15*time.Second)
	result, err := g.Exec.Run(probe, req, ports.ExecHooks{Stop: hooks.Stop})
	cancel()
	if err != nil {
		return result, err
	}
	if result.Code != OK {
		return result, guestError("could not verify the pinned macOS virtual machine")
	}
	req.Argv = append(ssh, "/bin/sh -c "+shellQuote(runGuest))
	out, err = g.Exec.RunStream(ctx, req, hooks, func(w io.Writer) error {
		if err := guestArchive(ctx, w, root, names, links, q.Argv); err != nil {
			return guestArchiveError{err}
		}
		return nil
	})
	var sourceErr guestArchiveError
	if out.Cleanup == ports.ProcessExited && errors.As(err, &sourceErr) &&
		!errors.Is(sourceErr, unix.EPIPE) && ctx.Err() == nil && out.Code != ports.ErrStopped {
		return out, guestError("could not complete the guest source archive")
	}
	if out.ExitCode != nil && *out.ExitCode < 0 {
		code := 128 - *out.ExitCode
		out.ExitCode = &code
	}
	if out.ExitCode != nil && *out.ExitCode == 255 {
		out.Stderr = append(out.Stderr, []byte("\nato guest-test: SSH failed or guest command exited 255. Verify guest state before retrying.\n")...)
	}
	return out, err
}

func (g GuestTester) guestFiles(ctx context.Context, root string) ([]string, map[string]bool, error) {
	env := []string{"PATH=/usr/bin:/bin", "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1", "GIT_NO_REPLACE_OBJECTS=1", "GIT_ALLOW_PROTOCOL="}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, nil, err
	}
	env = append(env, "HOME="+home)
	for _, name := range []string{"XDG_CONFIG_HOME", "TMPDIR"} {
		if value, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+value)
		}
	}
	git := func(args ...string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		req := ports.ExecRequest{Role: ports.ProcessProbe, Directory: root, Env: env, NewSession: true, MaxOutputBytes: 16 << 20,
			Argv: append([]string{"/usr/bin/git", "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "submodule.recurse=false", "-c", "protocol.allow=never"}, args...)}
		r, err := g.Exec.Run(ctx, req, ports.ExecHooks{})
		if err != nil {
			return nil, err
		}
		if r.Code != OK || r.Truncated {
			return nil, guestError("Git could not list the guest source")
		}
		return r.Stdout, nil
	}
	top, err := git("rev-parse", "--is-inside-work-tree", "--show-prefix")
	if err != nil || string(top) != "true\n\n" {
		return nil, nil, guestError("run guest-test from the root of a Git worktree")
	}
	index, err := git("ls-files", "--cached", "--stage", "-z")
	if err != nil {
		return nil, nil, err
	}
	untracked, err := git("ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, nil, err
	}
	names, links := map[string]bool{}, map[string]bool{}
	for _, name := range strings.Split(string(untracked), "\x00") {
		if name != "" {
			names[name] = true
		}
	}
	for _, line := range strings.Split(string(index), "\x00") {
		if line == "" {
			continue
		}
		meta, name, ok := strings.Cut(line, "\t")
		if !ok {
			return nil, nil, guestError("Git index listing is malformed")
		}
		if strings.HasPrefix(meta, "160000 ") {
			links[name] = true
		} else {
			names[name] = true
		}
	}
	sorted := make([]string, 0, len(names))
	for name := range names {
		sorted = append(sorted, name)
	}
	sort.Strings(sorted)
	return sorted, links, nil
}

func guestArchive(ctx context.Context, dst io.Writer, root string, names []string, links map[string]bool, command []string) error {
	fd, err := unix.Open(root, unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	archive := tar.NewWriter(dst)
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		parts := strings.Split(name, "/")
		include := true
		for i, part := range parts {
			lower := strings.ToLower(part)
			if lower == "" || lower == "." || lower == ".." || lower == ".git" || links[strings.Join(parts[:i+1], "/")] {
				include = false
				break
			}
		}
		if !include {
			continue
		}
		if err := guestArchivePath(archive, fd, name, parts); err != nil {
			return err
		}
	}
	args := make([]string, len(command))
	for i, arg := range command {
		args[i] = shellQuote(arg)
	}
	script := "exec -- " + strings.Join(args, " ") + "\n"
	if err = archive.WriteHeader(&tar.Header{Name: "command.sh", Mode: 0600, Size: int64(len(script))}); err != nil {
		return err
	}
	if _, err = io.WriteString(archive, script); err != nil {
		return err
	}
	return archive.Close()
}

func guestGone(err error) bool {
	return errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP)
}

func guestArchivePath(archive *tar.Writer, root int, name string, parts []string) error {
	fd, err := unix.Dup(root)
	if err != nil {
		return err
	}
	unix.CloseOnExec(fd)
	defer func() { unix.Close(fd) }()
	for _, part := range parts[:len(parts)-1] {
		next, err := unix.Openat(fd, part, unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if guestGone(err) {
			return nil
		}
		if err != nil {
			return err
		}
		unix.Close(fd)
		fd = next
		git, err := guestExists(fd, ".git")
		if err != nil || git {
			return err
		}
		bare := true
		for _, marker := range []string{"HEAD", "objects", "refs"} {
			has, err := guestExists(fd, marker)
			if err != nil {
				return err
			}
			bare = bare && has
		}
		if bare {
			return nil
		}
	}
	leaf := parts[len(parts)-1]
	var st unix.Stat_t
	err = unix.Fstatat(fd, leaf, &st, unix.AT_SYMLINK_NOFOLLOW)
	if guestGone(err) {
		return nil
	}
	if err != nil {
		return err
	}
	header := &tar.Header{Name: "source/" + name, Mode: int64(st.Mode & 0777), ModTime: time.Unix(int64(st.Mtim.Sec), 0)}
	switch {
	case st.Mode&unix.S_IFMT == unix.S_IFLNK:
		buf := make([]byte, 16<<10)
		n, err := unix.Readlinkat(fd, leaf, buf)
		if guestGone(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if n == len(buf) {
			return guestError("guest symlink target is too long")
		}
		target := string(buf[:n])
		if strings.HasPrefix(target, "/") {
			return nil
		}
		for _, part := range strings.Split(strings.ToLower(target), "/") {
			if part == ".." || part == ".git" {
				return nil
			}
		}
		header.Typeflag, header.Linkname = tar.TypeSymlink, target
		return archive.WriteHeader(header)
	case st.Mode&unix.S_IFMT == unix.S_IFREG && st.Nlink == 1:
		fd, err := unix.Openat(fd, leaf, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if guestGone(err) {
			return nil
		}
		if err != nil {
			return err
		}
		f := os.NewFile(uintptr(fd), leaf)
		defer f.Close()
		var now unix.Stat_t
		if err = unix.Fstat(fd, &now); err != nil {
			return err
		}
		if now.Mode&unix.S_IFMT != unix.S_IFREG || now.Nlink != 1 || now.Dev != st.Dev || now.Ino != st.Ino {
			return nil
		}
		header.Size = now.Size
		if err = archive.WriteHeader(header); err != nil {
			return err
		}
		if _, err = io.CopyN(archive, f, header.Size); err != nil {
			return err
		}
		var after unix.Stat_t
		if err = unix.Fstat(fd, &after); err != nil {
			return err
		}
		if after.Mtim != now.Mtim || after.Ctim != now.Ctim || after.Size != now.Size {
			return fmt.Errorf("guest source changed while archiving")
		}
	}
	return nil
}

func guestExists(fd int, name string) (bool, error) {
	var st unix.Stat_t
	err := unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		return false, nil
	}
	return err == nil, err
}
