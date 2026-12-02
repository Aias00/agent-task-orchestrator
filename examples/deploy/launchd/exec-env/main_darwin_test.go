//go:build darwin && cgo

package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func writeTestEnv(t *testing.T, content string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "service.env")
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadEnv(t *testing.T) {
	want := map[string]string{
		"ATO_EXEC_ENV_PLAIN":  "value=with#literal",
		"ATO_EXEC_ENV_SINGLE": "quoted value",
		"ATO_EXEC_ENV_DOUBLE": "设置",
	}
	for key := range want {
		t.Setenv(key, "before")
	}
	path := writeTestEnv(t, `  # comment

ATO_EXEC_ENV_PLAIN=value=with#literal
ATO_EXEC_ENV_SINGLE ='quoted value'
ATO_EXEC_ENV_DOUBLE="设置"
`, 0600)
	// Exercise the same parser and file checks with a fixture this test can own.
	if err := loadEnvForOwner(path, uint32(os.Geteuid())); err != nil {
		t.Fatal(err)
	}
	for key, value := range want {
		if got := os.Getenv(key); got != value {
			t.Errorf("%s = %q, want %q", key, got, value)
		}
	}
}

func TestLoadEnvRejectsInvalidFiles(t *testing.T) {
	owner := uint32(os.Geteuid())
	for _, tc := range []struct {
		name    string
		content string
		mode    os.FileMode
		want    string
	}{
		{"oversize", strings.Repeat("a", (256<<10)+1), 0600, "size or encoding"},
		{"invalid UTF-8", "ATO_EXEC_ENV_PLAIN=\xff", 0600, "size or encoding"},
		{"invalid key", "BAD-KEY=value", 0600, "invalid environment key"},
		{"group readable", "ATO_EXEC_ENV_PLAIN=value", 0640, "private permissions"},
		{"world readable", "ATO_EXEC_ENV_PLAIN=value", 0604, "private permissions"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeTestEnv(t, tc.content, tc.mode)
			if err := loadEnvForOwner(path, owner); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected %q error, got %v", tc.want, err)
			}
		})
	}
	t.Run("symlink", func(t *testing.T) {
		target := writeTestEnv(t, "ATO_EXEC_ENV_PLAIN=value", 0600)
		path := filepath.Join(t.TempDir(), "symlink.env")
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
		if err := loadEnvForOwner(path, owner); !errors.Is(err, syscall.ELOOP) {
			t.Fatalf("expected symlink rejection, got %v", err)
		}
	})
	t.Run("FIFO", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "fifo.env")
		if err := syscall.Mkfifo(path, 0600); err != nil {
			t.Fatal(err)
		}
		if err := loadEnvForOwner(path, owner); err == nil || !strings.Contains(err.Error(), "regular file") {
			t.Fatalf("expected FIFO rejection, got %v", err)
		}
	})
	t.Run("non-root owner", func(t *testing.T) {
		path := writeTestEnv(t, "ATO_EXEC_ENV_PLAIN=value", 0600)
		if owner == 0 {
			if err := os.Chown(path, 1, -1); err != nil {
				t.Fatal(err)
			}
		}
		if err := loadEnv(path); err == nil || !strings.Contains(err.Error(), "root-owned") {
			t.Fatalf("expected ownership rejection, got %v", err)
		}
	})
}
