package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"golang.org/x/sys/unix"
)

func serviceUnixDir(t *testing.T) string {
	t.Helper()
	// Prefer the test runner's temporary directory when it fits sockaddr_un.
	base, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil || platform.ValidateUnixSocketPath(filepath.Join(base, "ato-uds-0123456789", "http.sock")) != nil {
		// macOS's default per-user directory can be too long. Resolve /tmp's symlink.
		base, err = filepath.EvalSymlinks("/tmp")
	}
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(base, "ato-uds-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func requireServiceUnixBind(t *testing.T, dir string) {
	t.Helper()
	probe, err := net.Listen("unix", filepath.Join(dir, "probe"))
	if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
		t.Skipf("fixture cannot bind AF_UNIX in this environment: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := probe.Close(); err != nil {
		t.Fatal(err)
	}
}

func serviceUnixError(t *testing.T, want ports.ErrorCode, code int, output []byte) {
	t.Helper()
	var r envelope.Result
	if err := json.Unmarshal(output, &r); err != nil || code != envelope.ExitCode(want) || r.OK || r.Error == nil || r.Error.Code != want {
		t.Fatalf("exit %d, want %s: %s (%v)", code, want, output, err)
	}
}

func TestServiceUnixFlagsBeforeBootstrap(t *testing.T) {
	dir := serviceUnixDir(t)
	for _, role := range [][]string{{"serve"}, {"cluster", "serve"}, {"node", "serve"}} {
		t.Run(strings.Join(role, "_"), func(t *testing.T) {
			base := append(append([]string{}, role...), "--config", filepath.Join(dir, "missing.json"), "--uds")
			run := func(want ports.ErrorCode, more ...string) {
				t.Helper()
				var out, stderr bytes.Buffer
				code, handled := RunStandalone(t.Context(), Options{Out: &out, Err: &stderr}, append(append([]string{}, base...), more...))
				if !handled {
					t.Fatal("serve did not claim the CLI entry point")
				}
				serviceUnixError(t, want, code, out.Bytes())
			}
			path := filepath.Join(dir, "serve.sock")
			run(ports.ErrInvalidServerConfig, path) // A valid UDS option reaches config loading.
			for _, option := range [][]string{{"--host", "127.0.0.1"}, {"--port", "8765"}, {"--tls-cert", ""}, {"--tls-key", "synthetic.key"}} {
				run(ports.ErrUsage, append([]string{path}, option...)...)
			}
			for _, bad := range []string{"", "http.sock", "/", "/a//b", "/a/./b", "/a/../b", "/a/b/", "/a/\x00b", "/" + strings.Repeat("é", 52)} {
				run(ports.ErrUsage, bad)
			}
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 0 {
				t.Fatalf("listener flags changed the fixture: %v %v", entries, err)
			}
		})
	}
}

func startServiceUnix(t *testing.T, path string) func() {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	t.Cleanup(cancel)
	var out, stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- serveRole(ctx, Options{Out: &out, Err: &stderr}, "", path, "", "", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		}))
	}()
	// A completed HTTP response witnesses initialization, including the
	// pathname lease and its final mode.
	dial := &net.Dialer{Timeout: 100 * time.Millisecond}
	client := &http.Client{Timeout: 250 * time.Millisecond, Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dial.DialContext(ctx, "unix", path)
		},
	}}
	for {
		res, err := client.Get("http://fixture.invalid/health")
		if err == nil {
			res.Body.Close()
			if res.StatusCode != http.StatusNoContent {
				t.Fatalf("serve returned HTTP %d", res.StatusCode)
			}
			break
		}
		select {
		case code := <-done:
			t.Fatalf("server exited %d before listening: %s %s", code, &out, &stderr)
		case <-ctx.Done():
			t.Fatalf("server never answered: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	stopped := false
	stop := func() {
		t.Helper()
		if stopped {
			return
		}
		stopped = true
		cancel()
		select {
		case code := <-done:
			if code != 0 {
				t.Fatalf("server exit %d: %s %s", code, &out, &stderr)
			}
		case <-time.After(7 * time.Second):
			t.Fatal("server did not return")
		}
	}
	t.Cleanup(stop)
	return stop
}

func rejectServiceUnix(t *testing.T, path string, want ports.ErrorCode) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	var out, stderr bytes.Buffer
	code := serveRole(ctx, Options{Out: &out, Err: &stderr}, "", path, "", "", http.NotFoundHandler())
	serviceUnixError(t, want, code, out.Bytes())
}

func TestServiceUnixOwnershipLifecycle(t *testing.T) {
	dir := serviceUnixDir(t)
	requireServiceUnixBind(t, dir)
	path, other := filepath.Join(dir, "http.sock"), filepath.Join(dir, "other.sock")
	stop := startServiceUnix(t, path)
	stopOther := startServiceUnix(t, other)
	for name, want := range map[string]os.FileMode{path: os.ModeSocket | 0600, path + ".lock": 0600} {
		info, err := os.Lstat(name)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode() != want {
			t.Fatalf("%s mode %v, want %v", name, info.Mode(), want)
		}
	}
	rejectServiceUnix(t, path, ports.ErrBusy)
	stopOther()
	stop()
	for _, name := range []string{path, other} {
		if _, err := os.Lstat(name); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("owned socket remains: %v", err)
		}
		lock, err := os.Lstat(name + ".lock")
		if err != nil || !lock.Mode().IsRegular() {
			t.Fatalf("missing persistent lock: %v", err)
		}
	}
}

func TestServiceUnixReverseProxyGroup(t *testing.T) {
	dir := serviceUnixDir(t)
	requireServiceUnixBind(t, dir)
	// A Darwin temporary directory may inherit wheel, which an ordinary
	// test user cannot mark setgid. Provision a group the service owns.
	if err := os.Chown(dir, -1, os.Getegid()); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, os.ModeSetgid|0710); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "http.sock")
	startServiceUnix(t, path)
	for name, want := range map[string]os.FileMode{path: os.ModeSocket | 0660, path + ".lock": 0600} {
		info, err := os.Lstat(name)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode() != want {
			t.Fatalf("%s mode %v, want %v", name, info.Mode(), want)
		}
	}
}

func TestServiceUnixCleanupPreservesReplacement(t *testing.T) {
	dir := serviceUnixDir(t)
	requireServiceUnixBind(t, dir)
	path := filepath.Join(dir, "http.sock")
	stop := startServiceUnix(t, path)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	const replacement = "replacement entry"
	if err := os.WriteFile(path, []byte(replacement), 0600); err != nil {
		t.Fatal(err)
	}
	stop()
	got, err := os.ReadFile(path)
	if err != nil || string(got) != replacement {
		t.Fatalf("replacement disappeared: %q %v", got, err)
	}
}

func TestServiceUnixStaleSocketOwnership(t *testing.T) {
	dir := serviceUnixDir(t)
	requireServiceUnixBind(t, dir)
	path := filepath.Join(dir, "http.sock")
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if fd >= 0 {
			_ = unix.Close(fd)
		}
	}()
	if err := unix.Bind(fd, &unix.SockaddrUnix{Name: path}); err != nil {
		t.Fatal(err)
	}
	before, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	rejectServiceUnix(t, path, ports.ErrBusy)
	if err := unix.Listen(fd, 1); err != nil {
		t.Fatal(err)
	}
	rejectServiceUnix(t, path, ports.ErrBusy)
	if err := unix.Close(fd); err != nil {
		t.Fatal(err)
	}
	fd = -1
	rejectServiceUnix(t, path, ports.ErrBusy)
	after, err := os.Lstat(path)
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("foreign socket was replaced: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	// Exiting a fixture process releases the kernel lease while leaving
	// behind a genuine socket and its original ownership record.
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestServiceUnixLeaveOwnedSocket$")
	cmd.Env = append(os.Environ(), "ATO_TEST_ABANDON_SOCKET="+path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("leave bound socket: %s %v", out, err)
	}
	if _, err := os.Lstat(path); err != nil {
		t.Fatal(err)
	}
	startServiceUnix(t, path)()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("reclaimed socket remains: %v", err)
	}
}

func TestServiceUnixLeaveOwnedSocket(t *testing.T) {
	path := os.Getenv("ATO_TEST_ABANDON_SOCKET")
	if path == "" {
		return
	}
	_, err := platform.ListenUnixOwnerOnly(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	os.Exit(0)
}

func TestServiceUnixPreservesUnsafeEntries(t *testing.T) {
	dir := serviceUnixDir(t)
	real := filepath.Join(dir, "real")
	link := filepath.Join(dir, "alias")
	target := filepath.Join(real, "keep")
	path := filepath.Join(dir, "http.sock")
	lock := path + ".lock"
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(os.Mkdir(real, 0700))
	check(os.WriteFile(target, []byte("unchanged"), 0600))
	check(os.Symlink(real, link))
	rejectServiceUnix(t, filepath.Join(link, "http.sock"), ports.ErrInvalidServerConfig)
	for _, mode := range []os.FileMode{0755, 0770} {
		check(os.Chmod(dir, mode))
		rejectServiceUnix(t, path, ports.ErrInvalidServerConfig)
	}
	check(os.Chmod(dir, 0700))
	check(os.Symlink(target, path))
	rejectServiceUnix(t, path, ports.ErrInvalidServerConfig)
	if got, err := os.Readlink(path); err != nil || got != target {
		t.Fatalf("socket symlink changed: %q %v", got, err)
	}
	check(os.Remove(path))
	check(os.WriteFile(path, []byte("keep"), 0600))
	rejectServiceUnix(t, path, ports.ErrInvalidServerConfig)
	if got, err := os.ReadFile(path); err != nil || string(got) != "keep" {
		t.Fatalf("socket entry changed: %q %v", got, err)
	}
	check(os.Remove(path))
	check(os.Remove(lock))
	check(os.Symlink(target, lock))
	rejectServiceUnix(t, path, ports.ErrInvalidServerConfig)
	if got, err := os.Readlink(lock); err != nil || got != target {
		t.Fatalf("lock symlink changed: %q %v", got, err)
	}
	check(os.Remove(lock))
	check(os.Link(target, lock))
	rejectServiceUnix(t, path, ports.ErrInvalidServerConfig)
	targetStat, err := os.Stat(target)
	check(err)
	lockStat, err := os.Stat(lock)
	check(err)
	if got, err := os.ReadFile(target); err != nil || string(got) != "unchanged" || !os.SameFile(targetStat, lockStat) {
		t.Fatalf("hard-linked target changed: %q %v", got, err)
	}
}
