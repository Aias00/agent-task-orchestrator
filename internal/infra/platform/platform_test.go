package platform

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestSocketGrantCloseRemovesReadOnlyModuleCache(t *testing.T) {
	root := t.TempDir()
	private := filepath.Join(root, "worker")
	module := filepath.Join(private, "go-mod", "example@v1")
	if err := os.MkdirAll(module, 0700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(root, "external")
	if err := os.WriteFile(outside, []byte("keep"), 0400); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(outside, filepath.Join(module, "module.go")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(root, filepath.Join(module, "external-dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(module, 0555); err != nil {
		t.Fatal(err)
	}
	dir, err := os.Open(private)
	if err != nil {
		t.Fatal(err)
	}
	grant := SocketGrant{TempDir: private, privateDir: dir}
	if err := grant.Close(true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(private); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("private directory still present: %v", err)
	}
	info, err := os.Stat(outside)
	if err != nil || info.Mode().Perm() != 0400 {
		t.Fatalf("external file changed: %v, %v", info, err)
	}
}

func TestSocketGrantKeepsDirectoryForUnsettledProcess(t *testing.T) {
	path := t.TempDir()
	dir, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	grant := SocketGrant{TempDir: path, privateDir: dir}
	if err := grant.Close(false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("unsettled process lost its directory: %v", err)
	}
	if _, err := dir.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("directory handle was not released: %v", err)
	}
}

func tempRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func TestStartedFailureKeepsTargetUnissued(t *testing.T) {
	dir := tempRoot(t)
	marker := filepath.Join(dir, "invoked")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	blocked := errors.New("could not persist identity")
	called := false
	process, err := (Executor{}).Start(ctx, ports.ExecRequest{
		Argv: []string{"/bin/sh", "-c", `echo started > "$1"`, "fixture", marker}, Directory: dir, NewSession: true,
	}, ports.ExecHooks{Started: func(group ports.ProcessGroup) error {
		called = true
		if group.PGID != group.Leader.PID || group.Leader.Birth == "" {
			return errors.New("invalid process identity")
		}
		return blocked
	}})
	if process != nil || !called || !errors.Is(err, blocked) {
		t.Fatalf("started process or lost hook error %v, %v", process, err)
	}
	if _, err = os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("provider ran before record: %v", err)
	}
}

func TestWaitSweepsUnreapedLeaderGroup(t *testing.T) {
	dir := tempRoot(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	var group ports.ProcessGroup
	result, err := (Executor{}).Run(ctx, ports.ExecRequest{
		Argv:      []string{"/bin/sh", "-c", `(trap '' TERM; while :; do /bin/sleep 1; done) & printf '%s' ready`},
		Directory: dir, NewSession: true,
	}, ports.ExecHooks{Started: func(observed ports.ProcessGroup) error { group = observed; return nil }})
	if err != nil || result.Code != OK || result.Cleanup != ports.ProcessExited || string(result.Stdout) != "ready" {
		t.Fatalf("unexpected result %+v, %v", result, err)
	}
	members, err := (Inspector{}).Members(ctx, group.PGID)
	if err != nil || len(members) != 0 {
		t.Fatalf("owned descendants remain %v, %v", members, err)
	}
}

func TestReusedGroupIdentityIsNeverSignaled(t *testing.T) {
	dir := tempRoot(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	ex := Executor{}
	child, err := ex.Start(ctx, ports.ExecRequest{Argv: []string{"/bin/sleep", "5"}, Directory: dir, NewSession: true}, ports.ExecHooks{})
	if err != nil {
		t.Fatal(err)
	}
	defer CloseStreams(child)
	group := child.Group()
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, _ = ex.Inspector.StopOwnedGroup(cleanup, child.Group(), 100*time.Millisecond)
		_, _ = child.Reap(cleanup)
	}()
	group.Leader.Birth = strings.Repeat("0", 64)
	got, err := ex.Inspector.StopOwnedGroup(ctx, group, time.Millisecond)
	if err == nil || got != ports.ProcessUnknown {
		t.Fatalf("reused PID resolved as %v, %v", got, err)
	}
	if state, err := child.ProbeExit(ctx); err != nil || state != ports.ProcessLive {
		t.Fatalf("wrong process changed state %s %v", state, err)
	}
}

func TestFileLeaseContentionAndRelease(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(tempRoot(t), "owner.lock")
	locks := Locks{}
	first, err := locks.Acquire(ctx, path, true)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Release()
	wait, cancel := context.WithTimeout(ctx, 80*time.Millisecond)
	defer cancel()
	other, err := locks.Acquire(wait, path, false)
	if other != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shared lock bypassed exclusive lock %v %v", other, err)
	}
	if err = first.Release(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		shared, err := locks.Acquire(ctx, path, false)
		if err != nil {
			t.Fatal(err)
		}
		defer shared.Release()
	}
}

func TestSeatbeltSensitivePathAndExplicitNetworkRules(t *testing.T) {
	rules := seatbeltRules("/fixture/work", "/fixture/runtime", ports.SandboxWorkspaceWrite, nil, false)
	for _, expected := range []string{"(deny network*)", "(deny file-write*)", `(subpath "/fixture/runtime")`, "[eE][nN][vV]", "[^/]*"} {
		if !strings.Contains(rules, expected) {
			t.Fatalf("missing rule %q in %s", expected, rules)
		}
	}
	rules = seatbeltRules("/fixture/work", "/fixture/runtime", ports.SandboxReadOnly, nil, true)
	if !strings.Contains(rules, `(deny file-write* (subpath "/fixture/work"))`) {
		t.Fatalf("reviewer worktree is not denied %s", rules)
	}
}

func TestGuestArchiveExcludesRepositoryAndHostAliases(t *testing.T) {
	root := tempRoot(t)
	for _, name := range []string{"nested/.git", "submodule", "src"} {
		if err := os.MkdirAll(filepath.Join(root, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"nested/secret", "submodule/untracked", "src/main.go"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Link(filepath.Join(root, "nested/secret"), filepath.Join(root, "hard")); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{"external": "../outside", "internal": "src/main.go"} {
		if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}
	var content bytes.Buffer
	err := guestArchive(context.Background(), &content, root,
		[]string{".git/config", "external", "hard", "internal", "nested/secret", "src/main.go", "submodule/untracked"},
		map[string]bool{"submodule": true}, []string{"example", "x'$(literal)"})
	if err != nil {
		t.Fatal(err)
	}
	input := tar.NewReader(&content)
	for _, expected := range []string{"source/internal", "source/src/main.go", "command.sh"} {
		h, err := input.Next()
		if err != nil || h.Name != expected {
			t.Fatalf("expected %s, got %+v %v", expected, h, err)
		}
		if expected == "command.sh" {
			raw, err := io.ReadAll(input)
			if err != nil || string(raw) != "exec -- 'example' 'x'\\''$(literal)'\n" {
				t.Fatalf("invalid script %q %v", raw, err)
			}
		}
	}
	if _, err = input.Next(); err != io.EOF {
		t.Fatalf("unexpected tar member %v", err)
	}
}

func TestGuestPinAndMCPExclusion(t *testing.T) {
	alias := "[127.0.0.1]:2200"
	rawKey := append([]byte("\x00\x00\x00\x0bssh-ed25519\x00\x00\x00\x20"), make([]byte, 32)...)
	line := alias + " ssh-ed25519 " + base64.StdEncoding.EncodeToString(rawKey) + "\n"
	if !guestPin([]byte(line), alias) || guestPin([]byte(line+line), alias) || guestPin([]byte(line), "[127.0.0.1]:2201") {
		t.Fatal("known_hosts pin is not exact")
	}
	overrides := CodexMCPArgs([]string{"configured", "missing", "inject.name"}, map[string]bool{"configured": true, "inject.name": true})
	if strings.Join(overrides, " ") != "-c mcp_servers.configured.enabled=false" {
		t.Fatalf("bad MCP overrides %v", overrides)
	}
}
