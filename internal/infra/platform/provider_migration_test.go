package platform

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func TestProviderMigrationSimultaneousLargeProcessStreams(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	const size = 262144
	script := `/usr/bin/awk 'BEGIN { for(i=0;i<262144;i++) printf "A" }' &
/usr/bin/awk 'BEGIN { for(i=0;i<262144;i++) printf "B" }' >&2 &
[ "$(/usr/bin/wc -c)" -eq 262144 ] || exit 3
wait`
	result, err := (Executor{}).Run(ctx, ports.ExecRequest{
		Argv: []string{"/bin/sh", "-c", script}, Directory: tempRoot(t), NewSession: true,
		Stdin: bytes.Repeat([]byte("P"), size),
	}, ports.ExecHooks{})
	if err != nil || result.Code != OK || result.Truncated || result.Cleanup != ports.ProcessExited ||
		!bytes.Equal(result.Stdout, bytes.Repeat([]byte("A"), size)) || !bytes.Equal(result.Stderr, bytes.Repeat([]byte("B"), size)) {
		t.Fatalf("exit=%v code=%s stdout=%d stderr=%d cleanup=%s truncated=%v err=%v", result.ExitCode, result.Code, len(result.Stdout), len(result.Stderr), result.Cleanup, result.Truncated, err)
	}
}

func TestProviderMigrationCodexSocketScope(t *testing.T) {
	root := tempRoot(t)
	work, out := filepath.Join(root, "work"), filepath.Join(root, "run")
	for _, dir := range []string{work, out} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	on, off := true, false
	for _, test := range []struct {
		name    string
		mode    ports.SandboxMode
		network *bool
		dirs    []string
		grant   bool
	}{
		{"opted_in", ports.SandboxWorkspaceWrite, nil, []string{}, true},
		{"absent", ports.SandboxWorkspaceWrite, nil, nil, false},
		{"read_only", ports.SandboxReadOnly, nil, []string{}, false},
		{"explicit_offline", ports.SandboxWorkspaceWrite, &off, []string{}, true},
		{"explicit_online", ports.SandboxWorkspaceWrite, &on, []string{}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			g, err := CodexWorkerSockets(work, out, ports.SandboxPolicy{Mode: test.mode, NetworkAccess: test.network}, test.dirs)
			if err != nil {
				t.Fatal(err)
			}
			defer g.Close(true)
			if !test.grant || runtime.GOOS != "darwin" {
				if len(g.Args) != 0 || g.TempDir != filepath.Join(out, "tmp") {
					t.Fatalf("unsolicited proxy: %+v", g)
				}
				return
			}
			config := strings.Join(g.Args, " ")
			if strings.Contains(config, `domains={"?*"="deny"}`) != (test.network == &off) {
				t.Fatalf("unexpected domain policy: %s", config)
			}
			for _, expected := range []string{"enabled=true", "allow_local_binding=true", "allow_upstream_proxy=false",
				"unix_sockets={", quote(work) + ` = "allow"`, quote(g.TempDir) + ` = "allow"`} {
				if !strings.Contains(config, expected) {
					t.Fatalf("missing %q: %s", expected, config)
				}
			}
			if len(filepath.Join(g.TempDir, "probe.sock")) >= 104 {
				t.Fatalf("socket path too long: %s", g.TempDir)
			}
			if err := g.Close(true); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(g.TempDir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("socket runtime retained: %v", err)
			}
		})
	}
}

// The guest shell runs locally against synthetic identity commands. The
// production SSH argv, remote script, archive and command remain under test.
type guestMigrationTransport struct {
	Executor
	t                        *testing.T
	directory, osName, model string
	calls                    [][]string
	drop, failSource         bool
}

func (f *guestMigrationTransport) guestRequest(req ports.ExecRequest) ports.ExecRequest {
	f.calls = append(f.calls, slices.Clone(req.Argv))
	remote := req.Argv[len(req.Argv)-1]
	var script string
	switch remote {
	case "/bin/sh -c " + shellQuote(verifyGuest):
		script = verifyGuest
	case "/bin/sh -c " + shellQuote(runGuest):
		script = runGuest
	default:
		f.t.Fatalf("unexpected synthetic remote command %q", remote)
	}
	script = strings.NewReplacer(
		"/usr/bin/uname -s", "printf '%s\\n' "+shellQuote(f.osName),
		"/usr/sbin/sysctl -n hw.model", "printf '%s\\n' "+shellQuote(f.model),
		"/private/tmp/ato-guest-test.XXXXXXXXXX", shellQuote(filepath.Join(f.directory, "ato-guest-test.XXXXXXXXXX")),
	).Replace(script)
	req.Argv = []string{"/bin/sh", "-c", script}
	return req
}

func (f *guestMigrationTransport) Run(ctx context.Context, req ports.ExecRequest, hooks ports.ExecHooks) (ports.ProcessResult, error) {
	if req.Argv[0] == "/usr/bin/ssh" {
		req = f.guestRequest(req)
	}
	return f.Executor.Run(ctx, req, hooks)
}

func (f *guestMigrationTransport) RunStream(ctx context.Context, req ports.ExecRequest, hooks ports.ExecHooks, send func(io.Writer) error) (ports.ProcessResult, error) {
	req = f.guestRequest(req)
	if f.drop {
		code := 255
		return ports.ProcessResult{ExitCode: &code, Code: ProcessError, Cleanup: ports.ProcessExited}, nil
	}
	if f.failSource {
		// Break the stream before the archive producer can send command.sh.
		sendSource := send
		send = func(w io.Writer) error {
			return sendSource(guestSourceFailure{w})
		}
	}
	return f.Executor.RunStream(ctx, req, hooks, send)
}

var errGuestSource = errors.New("synthetic archive write failure")

type guestSourceFailure struct{ io.Writer }

func (w guestSourceFailure) Write(data []byte) (int, error) {
	if len(data) > 0 && bytes.HasPrefix(data, []byte("source/tracked")) {
		n, err := w.Writer.Write(data)
		return n, errors.Join(err, errGuestSource)
	}
	return w.Writer.Write(data)
}

func TestProviderMigrationGuestTransport(t *testing.T) {
	if !executableFile("/usr/bin/ssh") {
		t.Skip("system OpenSSH is required for the argument preflight")
	}
	for _, mode := range []string{"no_guest", "bad_pin", "subdir", "wrong_os", "wrong_model", "snapshot", "command_error", "transport_error", "incomplete_source"} {
		t.Run(mode, func(t *testing.T) {
			root := tempRoot(t)
			home, repo, guest := filepath.Join(root, "ato home"), filepath.Join(root, "repo"), filepath.Join(root, "guest")
			for _, path := range []string{home, repo, guest} {
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
			}
			transport := &guestMigrationTransport{t: t, directory: guest, osName: "Darwin", model: "VirtualMac2,1"}
			settings := &GuestSettings{Port: 60222, User: "ato-test", IdentityFile: "key", KnownHostsFile: "known_hosts"}
			key := base64.StdEncoding.EncodeToString(append([]byte("\x00\x00\x00\x0bssh-ed25519\x00\x00\x00\x20"), make([]byte, 32)...))
			pin := "[127.0.0.1]:60222"
			if mode == "bad_pin" {
				pin = "*"
			}
			write := func(path, data string, mode os.FileMode) {
				t.Helper()
				if err := os.WriteFile(path, []byte(data), mode); err != nil {
					t.Fatal(err)
				}
			}
			write(filepath.Join(home, "key"), "synthetic", 0600)
			write(filepath.Join(home, "known_hosts"), pin+" ssh-ed25519 "+key+"\n", 0600)
			tester := GuestTester{ATOHome: home, Settings: settings, Exec: transport}
			marker := filepath.Join(root, "unexpected-local-command")
			request := ports.GuestTestRequest{Worktree: repo, Argv: []string{"/usr/bin/touch", marker}}
			call := func() (ports.ProcessResult, error) {
				ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
				defer cancel()
				return tester.RunGuestTest(ctx, request, ports.ExecHooks{})
			}
			switch mode {
			case "no_guest", "bad_pin":
				if mode == "no_guest" {
					tester.Settings = nil
				}
				_, err := call()
				want := "explicit configuration"
				if mode == "bad_pin" {
					want = "must pin one Ed25519 key"
				}
				if err == nil || !strings.Contains(err.Error(), want) || len(transport.calls) != 0 {
					t.Fatalf("preflight: %v, ssh=%v", err, transport.calls)
				}
				if _, err = os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("local fallback: %v", err)
				}
				return
			}
			git := func(dir string, args ...string) {
				t.Helper()
				cmd := exec.CommandContext(t.Context(), "/usr/bin/git", append([]string{"-C", dir, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid"}, args...)...)
				cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + root, "GIT_CONFIG_NOSYSTEM=1"}
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, out)
				}
			}
			t.Setenv("HOME", root)
			git(repo, "init", "-q")
			write(filepath.Join(repo, "tracked"), "base", 0600)
			write(filepath.Join(repo, "gone"), "deleted", 0600)
			write(filepath.Join(repo, ".gitignore"), ".env\n.cache/\n", 0600)
			git(repo, "add", ".")
			git(repo, "commit", "-qm", "fixture source")
			switch mode {
			case "subdir":
				request.Worktree = filepath.Join(repo, "sub")
				if err := os.Mkdir(request.Worktree, 0700); err != nil {
					t.Fatal(err)
				}
			case "wrong_os":
				transport.osName = "Linux"
			case "wrong_model":
				transport.model = "Mac14,2"
			case "transport_error":
				transport.drop = true
			case "incomplete_source":
				transport.failSource = true
			case "command_error":
				request.Argv = []string{"/bin/sh", "-c", "echo failed >&2; exit 37"}
			case "snapshot":
				linked := filepath.Join(root, "linked worktree")
				git(repo, "worktree", "add", "--detach", linked)
				request.Worktree = linked
				write(filepath.Join(linked, "tracked"), "staged", 0600)
				git(linked, "add", "tracked")
				write(filepath.Join(linked, "tracked"), "working-tree bytes", 0600)
				if err := os.Remove(filepath.Join(linked, "gone")); err != nil {
					t.Fatal(err)
				}
				newFile := "-new\nfile é"
				// Use the exact filesystem spelling on volumes that decompose unicode.
				write(filepath.Join(linked, newFile), "untracked executable", 0700)
				for _, entry := range mustReadDir(t, linked) {
					if strings.HasPrefix(entry.Name(), "-new") {
						newFile = entry.Name()
					}
				}
				write(filepath.Join(linked, ".env"), "ignored", 0600)
				write(filepath.Join(root, ".gitconfig"), "[core]\n excludesFile = ~/.global-ignore\n", 0600)
				write(filepath.Join(root, ".global-ignore"), "global-ignored\n", 0600)
				write(filepath.Join(linked, "global-ignored"), "ignored", 0600)
				if err := os.Symlink("tracked", filepath.Join(linked, "internal")); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(marker, filepath.Join(linked, "host-link")); err != nil {
					t.Fatal(err)
				}
				script := `test "$(cat tracked)" = 'working-tree bytes' && test "$(readlink internal)" = tracked &&
test -x "./$1" && test ! -e .git && test ! -e .env && test ! -e gone &&
test ! -e global-ignored && test ! -L host-link || exit 3
shift
printf '%s\0' "$@"
printf 'guest stderr\n' >&2
touch guest-only`
				literal := []string{"", "--", "-n", " surrounding ", "a'b\"c\\d", "x\ny", "$HOME", "$(touch " + shellQuote(marker) + ")", "; exit 5", "日本語"}
				request.Argv = append([]string{"/bin/sh", "-c", script, "guest-fixture", newFile}, literal...)
				result, err := call()
				if err != nil || result.Code != OK || !slices.Equal(strings.Split(strings.TrimSuffix(string(result.Stdout), "\x00"), "\x00"), literal) || string(result.Stderr) != "guest stderr\n" {
					t.Fatalf("literal guest execution: %+v, stdout=%q stderr=%q (%v)", result, result.Stdout, result.Stderr, err)
				}
				if _, err = os.Stat(filepath.Join(linked, "guest-only")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("guest wrote host worktree: %v", err)
				}
			}
			if mode != "snapshot" {
				result, err := call()
				switch mode {
				case "subdir":
					if err == nil || !strings.Contains(err.Error(), "root of a Git worktree") {
						t.Fatalf("Git root: %v", err)
					}
				case "wrong_os", "wrong_model":
					if err == nil || !strings.Contains(string(result.Stderr), "expected Darwin with a VirtualMac hw.model") {
						t.Fatalf("guest identity: %+v (%v)", result, err)
					}
				case "command_error", "transport_error":
					want, diagnostic := 37, "failed\n"
					if mode == "transport_error" {
						want, diagnostic = 255, "Verify guest state before retrying"
					}
					if err != nil || result.ExitCode == nil || *result.ExitCode != want || !strings.Contains(string(result.Stderr), diagnostic) {
						t.Fatalf("guest failure: %+v (%v)", result, err)
					}
				case "incomplete_source":
					var api *ports.APIError
					if !errors.As(err, &api) || api.Code != ports.ErrUsage || !strings.Contains(api.Message, "guest source archive") {
						t.Fatalf("partial source did not fail: %+v (%v)", result, err)
					}
				}
			}
			want := 2
			if mode == "subdir" {
				want = 0
			}
			if mode == "wrong_os" || mode == "wrong_model" {
				want = 1
			}
			if len(transport.calls) != want {
				t.Fatalf("SSH calls=%d, want %d", len(transport.calls), want)
			}
			for _, argv := range transport.calls {
				if !slices.Equal(argv[1:5], []string{"-F", "/dev/null", "-T", "-4"}) || argv[len(argv)-2] != "127.0.0.1" {
					t.Fatalf("SSH endpoint: %q", argv)
				}
				for _, flag := range []string{"StrictHostKeyChecking=yes", "GlobalKnownHostsFile=none", `UserKnownHostsFile="` + filepath.Join(home, "known_hosts") + `"`, "IdentityAgent=none", "ForwardAgent=no"} {
					if !slices.Contains(argv, flag) {
						t.Fatalf("missing %s: %q", flag, argv)
					}
				}
				if strings.Contains(argv[len(argv)-1], marker) {
					t.Fatalf("local command in SSH argv: %q", argv)
				}
			}
			if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("command escaped fixture or ran after transfer failure: %v", err)
			}
			if entries := mustReadDir(t, guest); len(entries) != 0 {
				t.Fatalf("guest cleanup left %v", entries)
			}
			if _, err := os.Stat(filepath.Join(home, "v2", "ato.db")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("guest command initialized task state: %v", err)
			}
		})
	}
}

func mustReadDir(t *testing.T, path string) []os.DirEntry {
	t.Helper()
	entries, err := os.ReadDir(path)
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

func TestProviderMigrationProviderSandboxPolicies(t *testing.T) {
	home, work, run := "/fixture/home", "/fixture/work", "/fixture/runtime"
	profile := seatbeltRules(work, run, ports.SandboxWorkspaceWrite, []string{home + "/.cursor"}, true)
	for _, want := range []string{`(deny file-write*)`, `(subpath "/fixture/runtime")`, `(allow file-write* (subpath "/fixture/home/.cursor"))`} {
		if !strings.Contains(profile, want) {
			t.Fatalf("workspace-write profile lacks %s: %s", want, profile)
		}
	}
	for _, sensitive := range sensitiveComponents {
		pattern := `(require-not (subpath "` + work + "/" + sensitive + `"))`
		if sensitive != ".env.*" && !strings.Contains(profile, pattern) {
			t.Fatalf("workspace root exclusion %s absent: %s", sensitive, profile)
		}
	}
	for _, forbidden := range []string{`(subpath "/fixture/home")`, `(subpath "/tmp")`, `(subpath "/private/tmp")`} {
		if strings.Contains(profile, forbidden) {
			t.Fatalf("scope broadened to %s: %s", forbidden, profile)
		}
	}
	readonly := seatbeltRules(work, run, ports.SandboxReadOnly, nil, false)
	for _, want := range []string{`(deny file-write* (subpath "/fixture/work"))`, `(deny network*)`} {
		if !strings.Contains(readonly, want) {
			t.Fatalf("read-only profile lacks %s: %s", want, readonly)
		}
	}
	cursor := Sandboxes{}
	scope, err := os.MkdirTemp("/tmp", "ato-sandbox-policy-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(scope) })
	scope, err = filepath.EvalSymlinks(scope)
	if err != nil {
		t.Fatal(err)
	}
	paths, err := cursor.nativePaths(ports.SandboxRequest{Provider: ports.ProviderCursor, Role: ports.ProcessWorker}, scope, nil)
	if err != nil || len(paths) != 1 || filepath.Base(paths[0].source) != ".cursor" {
		t.Fatalf("Cursor state grant: %+v (%v)", paths, err)
	}
}
