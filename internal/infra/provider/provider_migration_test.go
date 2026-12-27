package provider

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type migrationSandbox struct {
	ports.Sandbox
	run          func(ports.SandboxRequest, ports.ExecRequest) (ports.ProcessResult, error)
	runWithHooks func(ports.SandboxRequest, ports.ExecRequest, ports.ExecHooks) (ports.ProcessResult, error)
	prepare      func(ports.SandboxRequest, ports.ExecRequest) (ports.SandboxedExec, error)
	diagnose     func(ports.SandboxRequest) ports.CapabilityDiagnostic
}

func (s migrationSandbox) Run(_ context.Context, q ports.SandboxRequest, cmd ports.ExecRequest, hooks ports.ExecHooks) (ports.ProcessResult, error) {
	if s.runWithHooks != nil {
		return s.runWithHooks(q, cmd, hooks)
	}
	return s.run(q, cmd)
}

func (s migrationSandbox) Prepare(_ context.Context, q ports.SandboxRequest, cmd ports.ExecRequest) (ports.SandboxedExec, error) {
	return s.prepare(q, cmd)
}

func (s migrationSandbox) Diagnose(_ context.Context, q ports.SandboxRequest) (ports.CapabilityDiagnostic, error) {
	return s.diagnose(q), nil
}

func migrationFile(t *testing.T, root, name string) string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(root, "*", name))
	if err != nil || len(matches) != 1 {
		t.Fatalf("expected one %s in invocation directory, got %v (%v)", name, matches, err)
	}
	return matches[0]
}

func assertMigrationStreams(t *testing.T, root, stdoutName, stdout, stderr string) {
	t.Helper()
	for name, want := range map[string]string{stdoutName: stdout, "stderr.log": stderr} {
		path := migrationFile(t, root, name)
		data, err := os.ReadFile(path)
		if err != nil || string(data) != want {
			t.Fatalf("%s retained %q, want %q (%v)", name, data, want, err)
		}
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("%s private mode: %v (%v)", name, info, err)
		}
	}
}

func argValue(args []string, flag string) string {
	if i := slices.Index(args, flag); i >= 0 && i+1 < len(args) {
		return args[i+1]
	}
	return ""
}

func TestProviderMigrationBatchStreamsAndVendorTerminal(t *testing.T) {
	for _, kind := range []ports.ProviderKind{ports.ProviderCodex, ports.ProviderClaude, ports.ProviderPi} {
		t.Run(string(kind), func(t *testing.T) {
			for _, outcome := range []string{"timeout", "stop", "auth", "invalid", "completed"} {
				t.Run(outcome, func(t *testing.T) {
					req := workerRequest(t, kind, ports.WorkerBatch)
					stdout, stderr := "malformed result\xff", "diagnostic"
					exit := 0
					code := ok
					var processErr error
					wantStatus, wantCode := ports.WorkerFailed, badProtocol
					switch outcome {
					case "timeout":
						exit, processErr, wantStatus, wantCode = -1, context.DeadlineExceeded, ports.WorkerBlocked, processTimeout
					case "stop":
						exit, code, wantStatus, wantCode = -1, ports.ErrStopped, ports.WorkerBlocked, ports.ErrStopped
					case "auth":
						exit, stderr, wantStatus, wantCode = 1, "Not logged in; No API key found", ports.WorkerBlocked, authBlocked
					case "completed":
						wantStatus, wantCode = ports.WorkerCompleted, ""
						switch kind {
						case ports.ProviderCodex:
							stdout = "{\"type\":\"thread.started\",\"thread_id\":\"synthetic\"}\n"
						case ports.ProviderClaude:
							stdout = `{"type":"result","session_id":"synthetic","structured_output":` + completed + "}\n"
						case ports.ProviderPi:
							stdout = string(syntheticFixture(t, "pi.jsonl"))
						}
					}
					calls := 0
					run := func(cmd ports.ExecRequest) (ports.ProcessResult, error) {
						calls++
						tmp := filepath.Join(req.RuntimeDir, "tmp")
						info, err := os.Stat(tmp)
						if err != nil || !info.IsDir() || platform.EnvValue(cmd.Env, "TMPDIR") != tmp {
							t.Fatalf("private temp directory: %v, %v", cmd.Env, err)
						}
						if kind == ports.ProviderCodex {
							if argValue(cmd.Argv, "--sandbox") != "workspace-write" || !slices.Contains(cmd.Argv, `approval_policy="never"`) {
								t.Fatalf("unexpected Codex flags: %q", cmd.Argv)
							}
							if outcome == "completed" {
								if err := os.WriteFile(argValue(cmd.Argv, "-o"), []byte(completed), 0600); err != nil {
									t.Fatal(err)
								}
							}
						}
						return ports.ProcessResult{Code: code, ExitCode: &exit, Cleanup: ports.ProcessExited, Stdout: []byte(stdout), Stderr: []byte(stderr)}, processErr
					}
					a := Adapter{Config: Config{Env: []string{}, Executables: map[ports.ProviderKind]string{kind: fixtureExecutable(t)}},
						Exec: recordedExec{workerHelp: kind, run: func(_ context.Context, cmd ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
							return run(cmd)
						}},
						Sandbox: migrationSandbox{run: func(q ports.SandboxRequest, cmd ports.ExecRequest) (ports.ProcessResult, error) {
							if q.Policy.Mode != ports.SandboxWorkspaceWrite || q.Role != ports.ProcessWorker || q.Provider != kind {
								t.Fatalf("incorrect outer sandbox request: %+v", q)
							}
							return run(cmd)
						}},
					}
					result, err := a.RunWorker(t.Context(), req)
					if err != nil || result.Status != wantStatus || result.Blocker != string(wantCode) || result.ExitCode == nil || *result.ExitCode != exit || calls != 1 {
						t.Fatalf("worker: %+v (%v), calls=%d", result, err, calls)
					}
					if outcome == "completed" {
						want := "structured terminal"
						if kind == ports.ProviderPi {
							want = "pi final"
						}
						if !result.Reported || result.Summary != want {
							t.Fatalf("vendor terminal: %+v", result)
						}
					}
					assertMigrationStreams(t, req.RuntimeDir, "stdout.jsonl", stdout, stderr)
				})
			}
		})
	}
}

func TestProviderMigrationReviewStreamsAndReadOnly(t *testing.T) {
	const secret = "synthetic-review-secret-123456789"
	for _, kind := range []ports.ProviderKind{ports.ProviderCodex, ports.ProviderClaude, ports.ProviderAGY} {
		t.Run(string(kind), func(t *testing.T) {
			member := "fixture"
			req := ports.ReviewRequest{
				Agent: ports.AgentSelection{Kind: kind}, SessionMode: "fresh_only",
				Binding: ports.ReviewerRequestBinding{MemberID: &member}, Prompt: "offline review",
				Worktree: t.TempDir(), RuntimeDir: filepath.Join(t.TempDir(), "runtime"),
			}
			calls := 0
			run := func(cmd ports.ExecRequest) (ports.ProcessResult, error) {
				calls++
				if cmd.Role != ports.ProcessReviewer || platform.EnvValue(cmd.Env, "TMPDIR") != filepath.Join(req.RuntimeDir, "tmp") ||
					kind == ports.ProviderCodex && argValue(cmd.Argv, "--sandbox") != "read-only" ||
					kind == ports.ProviderClaude && argValue(cmd.Argv, "--tools") != "Read,Glob,Grep" {
					t.Fatalf("review command: %+v", cmd)
				}
				exit := -1
				return ports.ProcessResult{ExitCode: &exit, Cleanup: ports.ProcessExited, Stdout: []byte(secret), Stderr: []byte("timeout")}, context.DeadlineExceeded
			}
			a := Adapter{Config: Config{Env: []string{"ATO_TEST_API_KEY=" + secret}, Executables: map[ports.ProviderKind]string{kind: fixtureExecutable(t)}},
				Exec: recordedExec{workerHelp: kind, run: func(_ context.Context, cmd ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
					return run(cmd)
				}},
				Sandbox: migrationSandbox{run: func(q ports.SandboxRequest, cmd ports.ExecRequest) (ports.ProcessResult, error) {
					if q.Policy.Mode != ports.SandboxReadOnly || q.Role != ports.ProcessReviewer || q.Provider != kind {
						t.Fatalf("review sandbox: %+v", q)
					}
					return run(cmd)
				}},
			}
			result, err := a.RunReview(t.Context(), req)
			if err != nil || result.OK || result.Code != processTimeout || calls != 1 {
				t.Fatalf("review: %+v (%v), calls=%d", result, err, calls)
			}
			assertMigrationStreams(t, req.RuntimeDir, "stdout.log", "[redacted]", "timeout")
			if paths, _ := filepath.Glob(filepath.Join(req.RuntimeDir, "*", "stdout.jsonl")); len(paths) != 0 {
				t.Fatalf("review wrote worker streams: %v", paths)
			}
		})
	}
}

func TestProviderMigrationCursorWorkspaceAndPiModes(t *testing.T) {
	const secret = "synthetic-api-key-123456"
	for _, kind := range []ports.ProviderKind{ports.ProviderCursor, ports.ProviderPi} {
		for _, mode := range []ports.SandboxMode{ports.SandboxWorkspaceWrite, ports.SandboxReadOnly} {
			t.Run(string(kind)+"/"+string(mode), func(t *testing.T) {
				stream := completed
				if kind == ports.ProviderPi {
					stream = string(syntheticFixture(t, "pi.jsonl"))
				}
				a, s := batchAdapter(t, kind, stream, "", 0)
				req := workerRequest(t, kind, ports.WorkerBatch)
				req.Sandbox.Mode = mode
				offline := false
				if mode == ports.SandboxReadOnly {
					req.Sandbox.NetworkAccess = &offline
				}
				model := "vendor/model:tag"
				req.Agent.Model, req.Dispatch.Worker.Model = &model, &model
				req.ControllerArgs = []string{"--worktree", "anb", "--dangerously-bypass-approvals-and-sandbox"}
				req.Prompt += " with " + secret
				req.Dispatch.PromptSHA = contract.SHA256([]byte(req.Prompt))
				origin := []string{"CODEX_THREAD_ID", "ANTIGRAVITY_CONVERSATION_ID", "ATO_SUBMISSION_KIND", "ATO_ACTOR_FILE", "CLAUDE_CODE_SESSION_ID"}
				for _, v := range origin {
					a.Config.Env = append(a.Config.Env, v+"=ambient-cross-vendor-value")
				}
				a.Config.Env = append(a.Config.Env, "CURSOR_API_KEY="+secret)
				a.Sandbox = migrationSandbox{run: func(q ports.SandboxRequest, cmd ports.ExecRequest) (ports.ProcessResult, error) {
					if q.Worktree != cmd.Directory || q.Policy.Mode != mode || q.Policy.NetworkAccess != req.Sandbox.NetworkAccess ||
						argValue(cmd.Argv, "--model") != model || !bytes.Contains(cmd.Stdin, []byte(req.Prompt)) || !bytes.Contains(cmd.Stdin, []byte("additionalProperties")) {
						t.Fatalf("launch policy or schema: %+v, %+v", q, cmd)
					}
					return s.Run(t.Context(), q, cmd, ports.ExecHooks{})
				}}
				result, err := a.RunWorker(t.Context(), req)
				if err != nil || result.Status != ports.WorkerCompleted || len(s.commands) != 1 {
					t.Fatalf("worker: %+v (%v), launches=%d", result, err, len(s.commands))
				}
				cmd := s.commands[0]
				if kind == ports.ProviderPi {
					tools := "read,grep,find,ls"
					if mode == ports.SandboxWorkspaceWrite {
						tools += ",edit,write"
					}
					if argValue(cmd.Argv, "--tools") != tools || platform.EnvValue(cmd.Env, "CTASK_AGENT_SANDBOX") != string(mode) {
						t.Fatalf("Pi mode and tools: %+v", cmd)
					}
					return
				}
				for _, name := range origin {
					if platform.EnvValue(cmd.Env, name) != "" {
						t.Fatalf("ambient origin reached Cursor: %s", name)
					}
				}
				for _, bad := range []string{"-w", "--worktree", "anb", "--dangerously-bypass-approvals-and-sandbox", secret} {
					if slices.Contains(cmd.Argv, bad) {
						t.Fatalf("inherited argument %q reached Cursor: %q", bad, cmd.Argv)
					}
				}
				if !slices.Equal(cmd.Argv[1:4], []string{"-p", "--output-format", "stream-json"}) || argValue(cmd.Argv, "--workspace") != cmd.Directory ||
					argValue(cmd.Argv, "--sandbox") != "disabled" || platform.EnvValue(cmd.Env, "CURSOR_API_KEY") != secret ||
					slices.Contains(cmd.Argv, "--trust") != (mode == ports.SandboxWorkspaceWrite) ||
					slices.Contains(cmd.Argv, "--force") != (mode == ports.SandboxWorkspaceWrite) ||
					(argValue(cmd.Argv, "--mode") == "plan") != (mode == ports.SandboxReadOnly) {
					t.Fatalf("Cursor launch arguments: %q", cmd.Argv)
				}
				assertMigrationStreams(t, req.RuntimeDir, "stdout.jsonl", stream, "")
			})
		}
	}
}

func TestProviderMigrationCursorPreflightFailures(t *testing.T) {
	for _, outcome := range []string{"missing_cli", "missing_sandbox", "launch_race", "invalid_mode"} {
		t.Run(outcome, func(t *testing.T) {
			a, _ := batchAdapter(t, ports.ProviderCursor, "", "", 0)
			req := workerRequest(t, ports.ProviderCursor, ports.WorkerBatch)
			want := ports.ErrUnsupportedCapability
			calls := 0
			a.Sandbox = migrationSandbox{run: func(_ ports.SandboxRequest, _ ports.ExecRequest) (ports.ProcessResult, error) {
				calls++
				return ports.ProcessResult{}, os.ErrNotExist
			}}
			switch outcome {
			case "missing_cli":
				a.Config.Executables[ports.ProviderCursor] = filepath.Join(t.TempDir(), "missing")
				want = noExecutable
			case "missing_sandbox":
				a.Sandbox = nil
			case "launch_race":
				want = noExecutable
			case "invalid_mode":
				req.Sandbox.Mode = "unrestricted"
			}
			out, err := a.RunWorker(t.Context(), req)
			if err != nil || out.Status != ports.WorkerBlocked || out.Blocker != string(want) || (calls == 1) != (outcome == "launch_race") {
				t.Fatalf("worker: %+v (%v), launches=%d", out, err, calls)
			}
			if outcome == "invalid_mode" {
				if _, err := os.Stat(req.RuntimeDir); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("invalid policy created runtime: %v", err)
				}
			}
		})
	}
}

func TestProviderMigrationCursorProcessGroup(t *testing.T) {
	for _, stop := range []bool{false, true} {
		name := "deadline"
		if stop {
			name = "stop"
		}
		t.Run(name, func(t *testing.T) {
			executor, inspector := platform.Executor{}, platform.Inspector{}
			req := workerRequest(t, ports.ProviderCursor, ports.WorkerBatch)
			marker := filepath.Join(req.Worktree, "ready")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var group ports.ProcessGroup
			req.Hooks.Exec.Started = func(p ports.ProcessGroup) error { group = p; return nil }
			req.Hooks.Exec.Stop = func(context.Context) (bool, error) {
				if _, err := os.Stat(marker); err != nil {
					return false, nil
				}
				return stop, nil
			}
			if !stop {
				var deadlineCancel context.CancelFunc
				ctx, deadlineCancel = context.WithTimeout(ctx, 2*time.Second)
				defer deadlineCancel()
			}
			a, _ := batchAdapter(t, ports.ProviderCursor, "", "", 0)
			a.Sandbox = migrationSandbox{runWithHooks: func(_ ports.SandboxRequest, cmd ports.ExecRequest, hooks ports.ExecHooks) (ports.ProcessResult, error) {
				cmd.Argv = []string{"/bin/sh", "-c", `trap '' TERM; /bin/sleep 20 & pid=$!; printf '%s\n' "$pid" > ready; wait "$pid"`}
				return executor.Run(ctx, cmd, hooks)
			}}
			out, err := a.RunWorker(ctx, req)
			want := processTimeout
			if stop {
				want = ports.ErrStopped
			}
			remaining, inspectErr := inspector.Members(t.Context(), group.PGID)
			if _, statErr := os.Stat(marker); statErr != nil || err != nil || out.Status != ports.WorkerBlocked || out.Blocker != string(want) ||
				group.Leader.Birth == "" || len(remaining) != 0 || inspectErr != nil {
				t.Fatalf("process group %v: worker=%+v err=%v ready=%v remaining=%v (%v)", group, out, err, statErr, remaining, inspectErr)
			}
		})
	}
}

func TestProviderMigrationCursorExecutableAndDoctor(t *testing.T) {
	root, managed := t.TempDir(), t.TempDir()
	makeExecutable := func(dir, name string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, nil, 0700); err != nil {
			t.Fatal(err)
		}
		return path
	}
	current := makeExecutable(root, "cursor-agent")
	override := makeExecutable(t.TempDir(), "current-config")
	legacy := makeExecutable(t.TempDir(), "legacy-config")
	makeExecutable(root, "agent")
	makeExecutable(root, "cursor")
	a := Adapter{Config: Config{Env: []string{"PATH=" + root, "ATO_CURSOR_BIN=" + override, "CTASK_CURSOR_BIN=" + legacy}, ManagedBin: managed}}
	for _, want := range []string{override, legacy, current} {
		if got := a.ResolveExecutable(ports.ProviderCursor); got != want {
			t.Fatalf("resolved %q, want %q", got, want)
		}
		if want != current {
			a.Config.Env = append(a.Config.Env[:1], a.Config.Env[2:]...)
		}
	}
	if err := os.Remove(current); err != nil {
		t.Fatal(err)
	}
	if got := a.ResolveExecutable(ports.ProviderCursor); got != "" {
		t.Fatalf("generic CLI or editor selected: %s", got)
	}
	current = makeExecutable(managed, "cursor-agent")
	probes := 0
	a.Exec = recordedExec{run: func(_ context.Context, cmd ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
		probes++
		if slices.Equal(cmd.Argv, []string{current, "--help"}) {
			return successfulCursorHelp(cursorHelpFixture), nil
		}
		if cmd.Role != ports.ProcessProbe || !slices.Equal(cmd.Argv, []string{current, "--version"}) {
			t.Fatalf("unexpected version command: %+v", cmd)
		}
		exit := 0
		return ports.ProcessResult{Code: ok, ExitCode: &exit, Cleanup: ports.ProcessExited, Stdout: []byte("2026.12.10-012abcd\n")}, nil
	}}
	a.Sandbox = migrationSandbox{diagnose: func(req ports.SandboxRequest) ports.CapabilityDiagnostic {
		available := req.Provider == ports.ProviderCursor && req.Role == ports.ProcessWorker
		return ports.CapabilityDiagnostic{Available: &available}
	}}
	for _, configured := range []bool{true, false} {
		if !configured {
			a.Config.Env = append(a.Config.Env, "ATO_CURSOR_BIN="+filepath.Join(root, "missing"))
		}
		doc, err := a.Diagnose(t.Context(), ports.DoctorRequest{ProbeVersions: configured})
		if err != nil {
			t.Fatal(err)
		}
		cursor := 0
		reviewers := map[ports.ProviderKind]bool{}
		pi := false
		for _, entry := range doc.Diagnostics {
			if entry.Declaration.Name == "reviewer" {
				reviewers[entry.Declaration.Provider] = true
			}
			if entry.Declaration.Name == "worker" && entry.Declaration.Provider == ports.ProviderPi {
				pi = true
			}
			if entry.Declaration.Name != "worker" || entry.Declaration.Provider != ports.ProviderCursor {
				continue
			}
			cursor++
			if entry.Declaration.Role != ports.ProcessWorker || entry.Declaration.Protocol != "batch" ||
				entry.Installed == nil || *entry.Installed != configured || entry.Available == nil || *entry.Available != configured ||
				configured && (entry.Version == nil || *entry.Version != "2026.12.10-012abcd" || entry.Path == nil || *entry.Path != current) {
				t.Fatalf("Cursor diagnostic: %+v", entry)
			}
		}
		if cursor != 1 || probes != 2 || !pi || len(reviewers) != 4 || !reviewers[ports.ProviderCodex] || !reviewers[ports.ProviderClaude] ||
			!reviewers[ports.ProviderAGY] || !reviewers[ports.ProviderACPX] {
			t.Fatalf("declarations: %v, Cursor=%d, probes=%d, Pi=%v", reviewers, cursor, probes, pi)
		}
		for _, d := range doc.Declarations {
			if d.Provider == ports.ProviderCursor && (d.Role != ports.ProcessWorker || d.Name != "worker") ||
				d.Provider == ports.ProviderKind("acp_pi") {
				t.Fatalf("unexpected provider role: %+v", d)
			}
		}
	}
}

func TestProviderMigrationCodexFrozenFlags(t *testing.T) {
	for _, mode := range []ports.SandboxMode{ports.SandboxWorkspaceWrite, ports.SandboxReadOnly} {
		t.Run(string(mode), func(t *testing.T) {
			req := workerRequest(t, ports.ProviderCodex, ports.WorkerBatch)
			offline := false
			req.Sandbox = ports.SandboxPolicy{Mode: mode, NetworkAccess: &offline, WritableRoots: []string{}}
			req.ControllerArgs = []string{"--sandbox", "danger-full-access", "-c", `approval_policy="on-request"`, "-c", `sandbox_mode="danger-full-access"`,
				"-c", "sandbox_workspace_write.network_access=true", "-c", `sandbox_workspace_write.writable_roots=["/"]`,
				"--dangerously-bypass-approvals-and-sandbox", "-c", `model="o3"`}
			a := Adapter{Config: Config{Env: []string{}, Executables: map[ports.ProviderKind]string{ports.ProviderCodex: fixtureExecutable(t)}},
				Exec: recordedExec{workerHelp: ports.ProviderCodex, run: func(_ context.Context, cmd ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
					if argValue(cmd.Argv, "--sandbox") != string(mode) || !slices.Contains(cmd.Argv, `approval_policy="never"`) ||
						!slices.Contains(cmd.Argv, `model="o3"`) || (slices.Contains(cmd.Argv, "sandbox_workspace_write.network_access=false") != (mode == ports.SandboxWorkspaceWrite)) ||
						(slices.Contains(cmd.Argv, "sandbox_workspace_write.writable_roots=[]") != (mode == ports.SandboxWorkspaceWrite)) || slices.Contains(cmd.Argv, "danger-full-access") {
						t.Fatalf("frozen flags not applied: %q", cmd.Argv)
					}
					sandboxCount := 0
					for _, arg := range cmd.Argv {
						if arg == "--sandbox" {
							sandboxCount++
						}
						for _, bad := range []string{"danger-full-access", "on-request", "network_access=true", `writable_roots=["/"]`, "--dangerously-bypass-approvals-and-sandbox"} {
							if strings.Contains(arg, bad) {
								t.Fatalf("forbidden override %q reached batch: %q", bad, cmd.Argv)
							}
						}
					}
					if sandboxCount != 1 {
						t.Fatalf("sandbox set %d times: %q", sandboxCount, cmd.Argv)
					}
					if err := os.WriteFile(argValue(cmd.Argv, "-o"), []byte(completed), 0600); err != nil {
						t.Fatal(err)
					}
					exit := 0
					return ports.ProcessResult{Code: ok, ExitCode: &exit, Cleanup: ports.ProcessExited}, nil
				}}}
			out, err := a.RunWorker(t.Context(), req)
			if err != nil || !out.Reported || out.Status != ports.WorkerCompleted {
				t.Fatalf("worker: %+v (%v)", out, err)
			}
		})
	}
}

func TestProviderMigrationACPXHostPath(t *testing.T) {
	for _, mode := range []string{"relative", "inside_worktree", "symlink_into_worktree"} {
		t.Run(mode, func(t *testing.T) {
			work := t.TempDir()
			inside := filepath.Join(work, "launcher")
			if err := os.WriteFile(inside, nil, 0700); err != nil {
				t.Fatal(err)
			}
			path := inside
			if mode == "relative" {
				path = "./launcher"
			}
			if mode == "symlink_into_worktree" {
				path = filepath.Join(t.TempDir(), "launcher alias")
				if err := os.Symlink(inside, path); err != nil {
					t.Fatal(err)
				}
			}
			a := Adapter{Config: Config{ACPX: &ACPXConfig{Node: fixtureExecutable(t), Runtime: fixtureExecutable(t), Launcher: path}}}
			if _, ok := a.acpHost(work); ok {
				t.Fatalf("unsafe launcher configuration admitted: %q", path)
			}
			out, err := a.RunReview(t.Context(), ports.ReviewRequest{Agent: ports.AgentSelection{Kind: ports.ProviderACPX}, Worktree: work,
				RuntimeDir: filepath.Join(t.TempDir(), "run"), SessionMode: "fresh_only"})
			if out.OK || out.Code != "ACPX_UNCONFIGURED" || err != nil {
				t.Fatalf("unsafe launcher reached bridge: %+v (%v)", out, err)
			}
		})
	}
}
