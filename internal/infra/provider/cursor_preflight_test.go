package provider

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

const cursorHelpFixture = "Usage: agent [options]\n\nStart the Cursor Agent\n\n--print --output-format stream-json --workspace --sandbox --mode --trust --force\n"

func successfulCursorHelp(text string) ports.ProcessResult {
	exit := 0
	return ports.ProcessResult{Stdout: []byte(text), Code: ok, ExitCode: &exit, Cleanup: ports.ProcessExited}
}

func TestCursorPreflightDoctorAndWorkerAgree(t *testing.T) {
	for _, tc := range []struct {
		name, help string
		err        error
		want       ports.ErrorCode
	}{
		{name: "wrong provider symlink", help: "Grok Build TUI\nUsage: grok [OPTIONS]\n", want: ports.ErrProviderExecutableMismatch},
		{name: "unrecognized help", help: "Usage: agent", want: ports.ErrProviderProbeFailed},
		{name: "missing batch flags", help: "Start the Cursor Agent\n--print", want: ports.ErrProviderProbeFailed},
		{name: "probe error", err: errors.New("private probe failure"), want: ports.ErrProviderProbeFailed},
		{name: "probe timeout", err: context.DeadlineExceeded, want: ports.ErrProviderProbeTimeout},
		{name: "valid explicit wrapper", help: cursorHelpFixture, want: ok},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, worker := batchAdapter(t, ports.ProviderCursor, completed, "", 0)
			exe := a.Config.Executables[ports.ProviderCursor]
			root := t.TempDir()
			link := filepath.Join(root, "cursor-agent")
			if err := os.Symlink(exe, link); err != nil {
				t.Fatal(err)
			}
			a.Config.Executables = nil
			a.Config.Env = append(a.Config.Env, "PATH="+root, "CURSOR_API_KEY=synthetic-probe-secret")
			if tc.want == ok {
				wrapper := filepath.Join(root, "wrapper")
				if err := os.WriteFile(wrapper, []byte("#!/bin/sh\n"), 0700); err != nil {
					t.Fatal(err)
				}
				a.Config.Env = append(a.Config.Env, "ATO_CURSOR_BIN="+wrapper)
				exe = wrapper
			}
			exe, err := filepath.EvalSymlinks(exe)
			if err != nil {
				t.Fatal(err)
			}
			probes := 0
			a.Exec = recordedExec{run: func(ctx context.Context, cmd ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
				probes++
				if _, bounded := ctx.Deadline(); !bounded || cmd.Role != ports.ProcessProbe || len(cmd.Stdin) != 0 ||
					cmd.MaxOutputBytes <= 0 || !slices.Equal(cmd.Argv, []string{exe, "--help"}) ||
					platform.EnvValue(cmd.Env, "CURSOR_API_KEY") != "" {
					t.Fatalf("unsafe probe invocation: %+v", cmd)
				}
				return successfulCursorHelp(tc.help), tc.err
			}}
			a.Sandbox = migrationSandbox{run: func(q ports.SandboxRequest, cmd ports.ExecRequest) (ports.ProcessResult, error) {
				return worker.Run(t.Context(), q, cmd, ports.ExecHooks{})
			}, diagnose: func(ports.SandboxRequest) ports.CapabilityDiagnostic {
				available := true
				return ports.CapabilityDiagnostic{Available: &available}
			}}
			report, err := a.Diagnose(t.Context(), ports.DoctorRequest{})
			if err != nil {
				t.Fatal(err)
			}
			out, err := a.RunWorker(t.Context(), workerRequest(t, ports.ProviderCursor, ports.WorkerBatch))
			if err != nil || probes != 2 {
				t.Fatalf("worker = %+v, err = %v, probes = %d", out, err, probes)
			}
			found := false
			for _, d := range report.Diagnostics {
				if d.Declaration.Provider != ports.ProviderCursor || d.Declaration.Name != "worker" {
					continue
				}
				found = true
				if tc.want == ok {
					if d.Available == nil || !*d.Available || out.Status != ports.WorkerCompleted || len(worker.commands) != 1 ||
						worker.commands[0].Argv[0] != exe {
						t.Fatalf("valid wrapper was not used: %+v, %+v", d, out)
					}
				} else if d.Available == nil || *d.Available || d.Reason == nil || *d.Reason != tc.want ||
					out.FailureCode == nil || *out.FailureCode != tc.want || len(worker.commands) != 0 ||
					d.Detail != out.NextStep || !strings.Contains(d.Detail, "ATO_CURSOR_BIN") || strings.Contains(d.Detail, filepath.Dir(exe)) ||
					strings.Contains(d.Detail, "private probe failure") {
					t.Fatalf("preflight disagreement or launch: %+v, %+v", d, out)
				}
			}
			if !found {
				t.Fatal("missing Cursor diagnosis")
			}
		})
	}
}
