package cli

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestNewHTTPServerTimeouts(t *testing.T) {
	srv := newHTTPServer("127.0.0.1:0", http.NewServeMux())
	if srv.ReadHeaderTimeout <= 0 || srv.ReadTimeout <= 0 || srv.WriteTimeout <= 0 || srv.IdleTimeout <= 0 {
		t.Fatalf("expected positive server timeouts, got %+v", srv)
	}
	if srv.MaxHeaderBytes <= 0 || srv.MaxHeaderBytes > 64<<10 {
		t.Fatalf("expected bounded MaxHeaderBytes, got %d", srv.MaxHeaderBytes)
	}
}

func TestServeRoleUnixSocketLeaseAndCleanup(t *testing.T) {
	base, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil {
		t.Fatalf("eval temp dir: %v", err)
	}
	dir, err := os.MkdirTemp(base, "ato-uds-")
	if err != nil {
		t.Fatalf("mkdir temp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatalf("chmod dir: %v", err)
	}
	sock := filepath.Join(dir, "s.sock")
	if len(sock) > 103 {
		t.Skipf("socket path too long for unix domain socket: %d", len(sock))
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out, errBuf bytes.Buffer
	opts := Options{Out: &out, Err: &errBuf}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	})

	done := make(chan int, 1)
	go func() {
		done <- serveRole(ctx, opts, "", sock, "", "", handler)
	}()

	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{Timeout: 200 * time.Millisecond}).DialContext(ctx, "unix", sock)
			},
		},
		Timeout: time.Second,
	}
	var resp *http.Response
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		resp, err = client.Get("http://unix/ping")
		if err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("dial unix server: %v (out=%s err=%s)", err, out.String(), errBuf.String())
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "ok" {
		t.Fatalf("unexpected response body: %q", string(body))
	}

	if _, err := os.Stat(sock + ".lock"); err != nil {
		t.Fatalf("expected lock file alongside UDS: %v", err)
	}
	info, err := os.Lstat(sock)
	if err != nil {
		t.Fatalf("lstat socket: %v", err)
	}
	if info.Mode().Perm()&0007 != 0 {
		t.Fatalf("socket must not be world-accessible, mode=%o", info.Mode().Perm())
	}

	// Second concurrent listener on the same UDS must be refused rather than unlinking the live socket.
	var conflictOut, conflictErr bytes.Buffer
	if code := serveRole(ctx, Options{Out: &conflictOut, Err: &conflictErr}, "", sock, "", "", handler); code == 0 {
		t.Fatalf("expected second listener on active socket to fail")
	}

	cancel()
	if code := <-done; code != 0 {
		t.Fatalf("expected clean shutdown exit 0, got %d (out=%s)", code, out.String())
	}
	if _, err := os.Lstat(sock); !os.IsNotExist(err) {
		t.Fatalf("expected socket to be unlinked on shutdown, stat err=%v", err)
	}
}
