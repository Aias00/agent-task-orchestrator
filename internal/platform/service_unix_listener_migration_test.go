package platform

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"golang.org/x/sys/unix"
)

func TestUnixListenerRejectsNonCanonicalAddress(t *testing.T) {
	for _, path := range []string{"", "http.sock", "/", "/a//b", "/a/./b", "/a/../b", "/a/b/", "/a/\x00b", "/" + strings.Repeat("é", 52)} {
		listener, err := ListenUnix(t.Context(), path)
		if listener != nil {
			listener.Close()
			t.Fatalf("unexpected listener for %q", path)
		}
		var apiErr *ports.APIError
		if !errors.As(err, &apiErr) || apiErr.Code != ports.ErrUsage {
			t.Errorf("ListenUnix(%q): got %v, want USAGE", path, err)
		}
	}
}

func serviceSocketFixture(t *testing.T) string {
	t.Helper()
	base, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil || ValidateUnixSocketPath(filepath.Join(base, "ato-uds-0123456789", "http.sock")) != nil {
		// The default per-user directory on macOS can exceed the socket path limit.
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
	probe, err := net.Listen("unix", filepath.Join(dir, "probe"))
	if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
		t.Skipf("fixture cannot bind AF_UNIX: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := probe.Close(); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "http.sock")
}

func TestUnixListenerClosePreservesReplacement(t *testing.T) {
	path := serviceSocketFixture(t)
	listener, err := ListenUnix(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("replacement"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "replacement" {
		t.Fatalf("replacement after Close: got %q, err %v", got, err)
	}
}

func TestServiceUnixRecordedLiveSocketAfterLease(t *testing.T) {
	path := serviceSocketFixture(t)
	ln, err := ListenUnixOwnerOnly(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	owned := ln.(*unixListener)
	if err := unix.Flock(int(owned.lock.Fd()), unix.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	// Retain the listening descriptor but release only the pathname lease.
	// A subsequent opener must check liveness even with a matching witness.
	before, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	another, err := ListenUnixOwnerOnly(t.Context(), path)
	if another != nil {
		another.Close()
		t.Fatal("replaced a live recorded listener")
	}
	var api *ports.APIError
	if !errors.As(err, &api) || api.Code != ports.ErrBusy {
		t.Fatalf("trying the retained live listener: %v", err)
	}
	after, err := os.Lstat(path)
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("listener changed: %v", err)
	}
	if err := owned.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	conn, err := owned.Accept()
	if err != nil {
		t.Fatalf("liveness probe never reached retained listener: %v", err)
	}
	conn.Close()
}
