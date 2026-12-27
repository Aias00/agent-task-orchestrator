package platform

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestCollaborationDeliveryLinuxPreviewProbeLayout(t *testing.T) {
	root := tempRoot(t)
	work, run, home := filepath.Join(root, "workspace"), filepath.Join(root, "runtime"), filepath.Join(root, "home")
	for _, dir := range []string{work, run, home} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	hidden := filepath.Join(root, "external")
	if err := os.WriteFile(hidden, []byte("host only"), 0600); err != nil {
		t.Fatal(err)
	}
	argv, err := linuxProbeArgs(work, run, home, "/usr/bin/ato", hidden, "net:[123]", ports.SandboxRequest{
		Role: ports.ProcessPreview, Policy: ports.SandboxPolicy{Mode: ports.SandboxWorkspaceWrite},
	})
	if err != nil {
		t.Fatal(err)
	}
	separator := slices.Index(argv, "--")
	if separator < 0 {
		t.Fatal("probe does not separate mount flags from the command")
	}
	options, command := argv[:separator], argv[separator+1:]
	optionText := "\x00" + strings.Join(options, "\x00") + "\x00"
	readonly, mounted := filepath.Join(root, "readonly"), mountRoot+"/probe-readonly"
	for _, flags := range [][]string{
		{"--bind", work, mountWorktree}, {"--bind", run, mountRuntime}, {"--ro-bind", home, mountHome},
		{"--ro-bind", readonly, mounted}, {"--remount-ro", "/"}, {"--remount-ro", "/run"}, {"--unshare-net"},
	} {
		if !strings.Contains(optionText, "\x00"+strings.Join(flags, "\x00")+"\x00") {
			t.Fatalf("missing flags %q in %q", flags, options)
		}
	}
	if slices.Contains(options, hidden) || strings.Contains(optionText, "\x00--ro-bind\x00/\x00/\x00") {
		t.Fatalf("probe exposed the host filesystem: %q", options)
	}
	probe := slices.Index(command, sandboxProbe)
	if probe < 0 || !slices.Equal(command[probe+1:], []string{mountWorktree, mountRuntime, mounted, "workspace-write", "deny-links", hidden}) {
		t.Fatalf("unexpected probe command %q", command)
	}
	for _, test := range []struct{ name, outside, hidden, failure string }{
		{"missing read-only mount", filepath.Join(root, "unmounted"), hidden, "read-only probe file is unavailable"},
		{"host file still visible", readonly, hidden, "unauthorized host probe path is visible"},
		{"mount writable", readonly, filepath.Join(root, "unmounted"), "write unexpectedly permitted"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := runSandboxProbe([]string{work, run, test.outside, "workspace-write", "deny-links", test.hidden})
			if err == nil || err.Error() != test.failure {
				t.Fatalf("probe error %v, want %q", err, test.failure)
			}
		})
	}
	t.Run("read-only file and writable directories", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("the fixture simulates write restrictions with non-root file modes")
		}
		if err := os.WriteFile(readonly, []byte("probe"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(readonly, 0400); err != nil {
			t.Fatal(err)
		}
		// Use permissions to simulate denied writes. Native AppArmor hardlink
		// enforcement is exercised by the Linux node test.
		nested := filepath.Join(work, "first", "later")
		if err := os.Mkdir(filepath.Dir(nested), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(nested, 0500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(nested, 0700) })
		if err := runSandboxProbe([]string{work, run, readonly, "workspace-write", "paths", filepath.Join(root, "unmounted")}); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{filepath.Join(work, "normal"), filepath.Join(run, "runtime-ok")} {
			if data, err := os.ReadFile(path); err != nil || string(data) != "ok" {
				t.Fatalf("expected probe write at %s, got %q and %v", path, data, err)
			}
		}
	})
}
