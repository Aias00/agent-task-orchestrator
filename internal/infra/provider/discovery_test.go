package provider

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func fixtureWorkerHelp(kind ports.ProviderKind, argv []string) string {
	switch kind {
	case ports.ProviderCodex:
		if slices.Contains(argv, "app-server") {
			return "Usage: codex app-server [OPTIONS] --listen stdio://"
		}
		return "Usage: codex exec [OPTIONS] --sandbox --json --output-schema --output-last-message"
	case ports.ProviderClaude:
		return "Usage: claude [options]\nClaude Code - starts an interactive session\n" +
			"--print --output-format stream-json --json-schema --safe-mode --restricted --no-session-persistence " +
			"--disable-slash-commands --verbose --permission-mode --tools --allowedTools --strict-mcp-config --mcp-config --session-id"
	case ports.ProviderPi:
		return "pi - AI coding assistant\nUsage:\n  pi [options] [messages...]\n" +
			"--print --mode json --tools --no-extensions --no-skills --no-prompt-templates --no-themes " +
			"--no-mcp --no-context-files --no-approve --offline --extension --session"
	default:
		return cursorHelpFixture
	}
}

func discoveryFixture(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0700); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

func TestWorkerDiscoveryLayouts(t *testing.T) {
	for _, tc := range []struct {
		kind         ports.ProviderKind
		name, layout string
	}{
		{ports.ProviderCodex, "codex", ".codex/packages/standalone/releases/0.171.0/bin/codex"},
		{ports.ProviderClaude, "claude", ".local/share/claude/versions/2.10.0"},
		{ports.ProviderCursor, "cursor-agent", ".local/share/cursor-agent/versions/2026.12.10-878bda3/cursor-agent"},
		{ports.ProviderPi, "pi", ".npm-global/bin/pi"},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			home := t.TempDir()
			good := discoveryFixture(t, filepath.Join(home, tc.layout))
			bad := discoveryFixture(t, filepath.Join(home, "wrong", tc.name))
			duplicate := filepath.Join(t.TempDir(), tc.name)
			if err := os.Symlink(bad, duplicate); err != nil {
				t.Fatal(err)
			}
			var probed []string
			a := Adapter{Config: Config{Env: []string{"HOME=" + home, "PATH=" + filepath.Dir(bad) + string(os.PathListSeparator) + filepath.Dir(duplicate)}},
				Exec: recordedExec{run: func(ctx context.Context, cmd ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
					probed = append(probed, cmd.Argv[0])
					if _, ok := ctx.Deadline(); !ok || cmd.Role != ports.ProcessProbe || len(cmd.Stdin) != 0 || cmd.MaxOutputBytes != 32<<10 {
						t.Fatalf("unbounded or prompt-bearing invocation: %+v", cmd)
					}
					if cmd.Argv[0] == bad {
						return successfulCursorHelp("Grok Build TUI\nUsage: grok [OPTIONS]"), nil
					}
					return successfulCursorHelp(fixtureWorkerHelp(tc.kind, cmd.Argv)), nil
				}}}
			check := func(wantPath string, wantCode ports.ErrorCode, wantProbes ...string) {
				t.Helper()
				probed = nil
				got := a.selectWorker(t.Context(), tc.kind, ports.WorkerBatch, true)
				if got.path != wantPath || got.code != wantCode || !slices.Equal(probed, wantProbes) {
					t.Fatalf("selection = %+v, probes = %v", got, probed)
				}
			}
			check(good, ok, bad, good)
			broken := filepath.Join(t.TempDir(), tc.name)
			if err := os.Symlink(filepath.Join(home, "absent"), broken); err != nil {
				t.Fatal(err)
			}
			pathInstall := discoveryFixture(t, filepath.Join(home, "valid-path", tc.name))
			a.Config.Env[1] += string(os.PathListSeparator) + filepath.Dir(broken) + string(os.PathListSeparator) + filepath.Dir(pathInstall)
			check(pathInstall, ok, bad, pathInstall)
			a.Config.Env = a.Config.Env[:1]
			check(good, ok, good)
			a.Config.Executables = map[ports.ProviderKind]string{tc.kind: bad}
			check("", ports.ErrProviderExecutableMismatch, bad)
			a.Config.Executables[tc.kind] = filepath.Join(home, "missing")
			check("", noExecutable)
		})
	}
}

func TestWorkerDiscoveryVersionOrdering(t *testing.T) {
	home := t.TempDir()
	for _, tc := range []struct {
		kind      ports.ProviderKind
		root, exe string
		order     []string
	}{
		{ports.ProviderCodex, ".codex/packages/standalone/releases", "bin/codex", []string{"0.171.0", "0.171.0-rc.10", "0.171.0-rc.2", "0.99.0"}},
		{ports.ProviderClaude, ".local/share/claude/versions", "", []string{"2.10.0", "2.10.0-rc.10", "2.10.0-rc.2", "2.9.9"}},
		{ports.ProviderCursor, ".local/share/cursor-agent/versions", "cursor-agent", []string{"2026.12.10-012abcd", "2026.12.9-abcdef0", "2026.9.30-abcdef0"}},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			var expected []string
			for _, version := range tc.order {
				expected = append(expected, filepath.Join(home, tc.root, version, tc.exe))
			}
			for _, path := range slices.Backward(expected) {
				discoveryFixture(t, path)
			}
			var actual []string
			for _, candidate := range installedVersions(home, tc.kind) {
				actual = append(actual, candidate.path)
			}
			if !slices.Equal(actual, expected) {
				t.Fatalf("version order = %v, want %v", actual, expected)
			}
		})
	}
}

func TestCursorDiscoveryDoctorAndLaunchFallback(t *testing.T) {
	a, worker := batchAdapter(t, ports.ProviderCursor, completed, "", 0)
	home := t.TempDir()
	wrong := discoveryFixture(t, filepath.Join(home, "wrong/cursor-agent"))
	newer := discoveryFixture(t, filepath.Join(home, ".local/share/cursor-agent/versions/2026.12.10-012abcd/cursor-agent"))
	usable := discoveryFixture(t, filepath.Join(home, ".local/share/cursor-agent/versions/2026.12.9-abcdef0/cursor-agent"))
	a.Config.Executables = nil
	a.Config.Env = []string{"HOME=" + home, "PATH=" + filepath.Dir(wrong)}
	a.Exec = recordedExec{run: func(_ context.Context, cmd ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
		if len(cmd.Stdin) != 0 || cmd.Role != ports.ProcessProbe {
			t.Fatal("probe received task input")
		}
		switch cmd.Argv[0] {
		case wrong:
			return ports.ProcessResult{}, context.DeadlineExceeded
		case newer:
			return successfulCursorHelp(cursorHelpFixture + strings.Repeat("x", int(cmd.MaxOutputBytes))), nil
		default:
			return successfulCursorHelp(cursorHelpFixture), nil
		}
	}}
	a.Sandbox = migrationSandbox{run: func(q ports.SandboxRequest, cmd ports.ExecRequest) (ports.ProcessResult, error) {
		return worker.Run(t.Context(), q, cmd, ports.ExecHooks{})
	}, diagnose: func(ports.SandboxRequest) ports.CapabilityDiagnostic {
		available := true
		return ports.CapabilityDiagnostic{Available: &available}
	}}
	doc, err := a.Diagnose(t.Context(), ports.DoctorRequest{})
	if err != nil {
		t.Fatal(err)
	}
	d := doc.Diagnostics[slices.IndexFunc(doc.Diagnostics, func(d ports.CapabilityDiagnostic) bool {
		return d.Declaration.Provider == ports.ProviderCursor && d.Declaration.Name == "worker"
	})]
	if d.Path == nil || *d.Path != usable || d.Available == nil || !*d.Available || !strings.HasPrefix(d.Detail, "Selected from Cursor versions.") {
		t.Fatalf("doctor selection = %+v", d)
	}
	out, err := a.RunWorker(t.Context(), workerRequest(t, ports.ProviderCursor, ports.WorkerBatch))
	if err != nil || out.Status != ports.WorkerCompleted || len(worker.commands) != 1 || worker.commands[0].Argv[0] != usable {
		t.Fatalf("worker = %+v, launches = %d, err = %v", out, len(worker.commands), err)
	}
	if err := os.Remove(usable); err != nil {
		t.Fatal(err)
	}
	out, err = a.RunWorker(t.Context(), workerRequest(t, ports.ProviderCursor, ports.WorkerBatch))
	if err != nil || out.FailureCode == nil || *out.FailureCode != ports.ErrProviderProbeTimeout ||
		!strings.Contains(out.NextStep, "output limit") || strings.Contains(out.NextStep, home) || len(worker.commands) != 1 {
		t.Fatalf("exhausted discovery = %+v, launches = %d, err = %v", out, len(worker.commands), err)
	}
}

func TestWorkerDiscoveryProbeBudget(t *testing.T) {
	home := t.TempDir()
	var directories []string
	for i := range maxWorkerProbes + 1 {
		dir := filepath.Join(home, strconv.Itoa(i))
		discoveryFixture(t, filepath.Join(dir, "cursor-agent"))
		directories = append(directories, dir)
	}
	calls := 0
	a := Adapter{Config: Config{Env: []string{"HOME=" + home, "PATH=" + strings.Join(directories, string(os.PathListSeparator))}},
		Exec: recordedExec{run: func(_ context.Context, _ ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
			calls++
			return successfulCursorHelp("Grok Build TUI"), nil
		}}}
	got := a.selectWorker(t.Context(), ports.ProviderCursor, ports.WorkerBatch, true)
	if calls != maxWorkerProbes || got.code != ports.ErrProviderExecutableMismatch || !got.installed || got.path != "" {
		t.Fatalf("probes = %d, selection = %+v", calls, got)
	}
}

func TestWorkerDiscoveryCodexIncompleteStandalone(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, ".codex/packages/standalone/releases")
	discoveryFixture(t, filepath.Join(root, "0.171.0/bin/codex"))
	if err := os.WriteFile(filepath.Join(root, "0.171.0/codex-package.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	older := discoveryFixture(t, filepath.Join(root, "0.170.0/bin/codex"))
	var probed []string
	a := Adapter{Config: Config{Env: []string{"HOME=" + home}},
		Exec: recordedExec{run: func(_ context.Context, cmd ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
			probed = append(probed, cmd.Argv[0])
			return successfulCursorHelp(fixtureWorkerHelp(ports.ProviderCodex, cmd.Argv)), nil
		}}}
	got := a.selectWorker(t.Context(), ports.ProviderCodex, ports.WorkerAppServer, true)
	if got.code != ok || got.path != older || !strings.Contains(got.detail, "codex-package.json") || !slices.Equal(probed, []string{older}) {
		t.Fatalf("selection = %+v, probes = %v", got, probed)
	}
}
