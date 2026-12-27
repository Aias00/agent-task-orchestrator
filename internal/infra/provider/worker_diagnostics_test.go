package provider

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

func diagnosticFor(t *testing.T, r ports.DoctorReport, provider ports.ProviderKind, protocol string) ports.WorkerDiagnostic {
	t.Helper()
	for _, worker := range r.WorkerDiagnostics {
		if worker.Provider == provider && worker.Protocol == protocol {
			return worker
		}
	}
	t.Fatalf("missing diagnostics for %s/%s", provider, protocol)
	return ports.WorkerDiagnostic{}
}

func TestWorkerDiagnosticsSelection(t *testing.T) {
	for _, tc := range []struct {
		name, help, reason string
		pinned             bool
	}{
		{"implicit shadow", "Grok Build TUI", "identity_mismatch", false},
		{"pinned identity mismatch", "Grok Build TUI", "identity_mismatch", true},
		{"pinned protocol mismatch", "Start the Cursor Agent\n--print", "protocol_mismatch", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, launch := batchAdapter(t, ports.ProviderCursor, completed, "", 0)
			home := t.TempDir()
			shadow := discoveryFixture(t, filepath.Join(home, "shadow/cursor-agent"))
			want := discoveryFixture(t, filepath.Join(home, ".local/share/cursor-agent/versions/2026.12.9-abcdef0/cursor-agent"))
			a.Config.Executables = nil
			a.Config.Env = []string{"HOME=" + home, "PATH=" + filepath.Dir(shadow)}
			if tc.pinned {
				a.Config.Env = append(a.Config.Env, "ATO_CURSOR_BIN="+shadow)
			}
			var probes []string
			a.Exec = recordedExec{run: func(_ context.Context, cmd ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
				probes = append(probes, cmd.Argv[0])
				if slices.Contains(cmd.Argv, "--version") {
					if cmd.Argv[0] != want {
						t.Fatal("version probe ran a rejected candidate")
					}
					return successfulCursorHelp("2026.12.10-012abcd"), nil
				}
				if !slices.Equal(cmd.Argv[1:], []string{"--help"}) {
					t.Fatal("unexpected provider invocation")
				}
				if cmd.Argv[0] == shadow {
					return successfulCursorHelp(tc.help), nil
				}
				return successfulCursorHelp(cursorHelpFixture), nil
			}}
			a.Sandbox = migrationSandbox{run: func(q ports.SandboxRequest, cmd ports.ExecRequest) (ports.ProcessResult, error) {
				return launch.Run(t.Context(), q, cmd, ports.ExecHooks{})
			}, diagnose: func(ports.SandboxRequest) ports.CapabilityDiagnostic {
				available := true
				return ports.CapabilityDiagnostic{Available: &available}
			}}

			passive, err := a.Diagnose(t.Context(), ports.DoctorRequest{InspectOnly: true})
			d := diagnosticFor(t, passive, ports.ProviderCursor, "batch")
			if err != nil || len(probes) != 0 || d.Selection != "unverified" ||
				d.Preflight.State != ports.WorkerNotChecked || d.SelectedVersion != "" {
				t.Fatalf("passive doctor = %+v, probes = %d, error = %v", d, len(probes), err)
			}
			active, err := a.Diagnose(t.Context(), ports.DoctorRequest{ProbeVersions: true})
			if err != nil {
				t.Fatal(err)
			}
			d = diagnosticFor(t, active, ports.ProviderCursor, "batch")
			preflight := slices.Clone(probes)
			probes = nil
			result, err := a.RunWorker(t.Context(), workerRequest(t, ports.ProviderCursor, ports.WorkerBatch))
			if err != nil {
				t.Fatal(err)
			}
			source := "path"
			if tc.pinned {
				source = "environment_override"
			}
			if d.Pinned != tc.pinned || len(d.Candidates) == 0 ||
				d.Candidates[0] != (ports.WorkerCandidate{Source: source, State: "rejected", Reason: tc.reason}) {
				t.Fatalf("first candidate = %+v", d)
			}
			if tc.pinned {
				if d.Selection != "rejected" || d.Preflight.NextStep != "check_override" ||
					len(d.Candidates) != 1 || len(launch.commands) != 0 || result.FailureCode == nil ||
					!slices.Equal(preflight, []string{shadow}) || !slices.Equal(probes, preflight) {
					t.Fatalf("pin diagnosis = %+v, result = %+v", d, result)
				}
			} else if d.Selection != "selected" || d.Preflight.State != ports.WorkerPassed || len(d.Candidates) != 2 ||
				d.Candidates[1].LayoutVersion != "2026.12.9-abcdef0" || d.Candidates[1].Source != "cursor_versions" ||
				d.SelectedVersion != "2026.12.9-abcdef0" || d.VersionSource != "layout" ||
				d.MeasuredVersion != "2026.12.10-012abcd" || d.MinimumVersion != "" ||
				!slices.Equal(preflight, []string{shadow, want, want}) || !slices.Equal(probes, preflight[:2]) ||
				result.Status != ports.WorkerCompleted || len(launch.commands) != 1 || launch.commands[0].Argv[0] != want {
				t.Fatalf("selection = %+v, result = %+v", d, result)
			}
		})
	}
	t.Run("fixed file access", func(t *testing.T) {
		path := discoveryFixture(t, filepath.Join(t.TempDir(), "cursor-agent"))
		if err := os.Chmod(path, 0600); err != nil {
			t.Fatal(err)
		}
		a := Adapter{Config: Config{Env: []string{"ATO_CURSOR_BIN=" + path}}}
		report, err := a.Diagnose(t.Context(), ports.DoctorRequest{})
		d := diagnosticFor(t, report, ports.ProviderCursor, "batch")
		if err != nil || !d.Pinned || d.Selection != "unavailable" || d.SelectionReason != "access_denied" ||
			d.Installation.State != ports.WorkerFailedState || d.Preflight.State != ports.WorkerNotChecked {
			t.Fatalf("fixed path diagnosis = %+v, error = %v", d, err)
		}
	})
	t.Run("Codex protocols", func(t *testing.T) {
		root := t.TempDir()
		older := discoveryFixture(t, filepath.Join(root, "old/codex"))
		newer := discoveryFixture(t, filepath.Join(root, "new/codex"))
		a := Adapter{Config: Config{Env: []string{"HOME=" + root, "PATH=" + filepath.Dir(older) + string(os.PathListSeparator) + filepath.Dir(newer)}},
			Exec: recordedExec{run: func(_ context.Context, cmd ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
				if cmd.Argv[0] == older && slices.Contains(cmd.Argv, "app-server") {
					return successfulCursorHelp(fixtureWorkerHelp(ports.ProviderCodex, []string{"exec"})), nil
				}
				return successfulCursorHelp(fixtureWorkerHelp(ports.ProviderCodex, cmd.Argv)), nil
			}}}
		report, err := a.Diagnose(t.Context(), ports.DoctorRequest{})
		batch, app := diagnosticFor(t, report, ports.ProviderCodex, "batch"), diagnosticFor(t, report, ports.ProviderCodex, "app_server")
		if err != nil || len(batch.Candidates) != 1 || len(app.Candidates) != 2 || app.Candidates[0].Reason != "protocol_mismatch" ||
			app.Candidates[1].State != "selected" || batch.Candidates[0].State != "selected" {
			t.Fatalf("batch=%+v app=%+v err=%v", batch, app, err)
		}
	})
}

func TestWorkerDiagnosticsEvidence(t *testing.T) {
	a, launch := batchAdapter(t, ports.ProviderCursor, "", "Not logged in", 1)
	a.Sandbox = migrationSandbox{run: func(q ports.SandboxRequest, cmd ports.ExecRequest) (ports.ProcessResult, error) {
		return launch.Run(t.Context(), q, cmd, ports.ExecHooks{})
	}, diagnose: func(ports.SandboxRequest) ports.CapabilityDiagnostic {
		return ports.CapabilityDiagnostic{}
	}}
	a.Config.Env = append(a.Config.Env, "CURSOR_DESKTOP_SESSION=synthetic-desktop-account")
	report, err := a.Diagnose(t.Context(), ports.DoctorRequest{})
	d := diagnosticFor(t, report, ports.ProviderCursor, "batch")
	if err != nil || d.CLILogin.State != ports.WorkerUnknown || d.CLILogin.ObservedAt != nil ||
		d.Model.State != ports.WorkerNotChecked || d.Quota.State != ports.WorkerNotChecked || d.MeasuredVersion != "" {
		t.Fatalf("unsupported inference from local installation: %+v, %v", d, err)
	}
	dsh := diagnosticFor(t, report, ports.ProviderDSH, "headless_ndjson")
	if dsh.CLILogin.State != ports.WorkerUnsupported || dsh.Installation.State != ports.WorkerNotChecked ||
		dsh.RequiredVersion != dshVersion || dsh.MinimumNode != dshMinimumNode || dsh.SelectedVersion != "" {
		t.Fatalf("unconfigured DSH facts = %+v", dsh)
	}
	result, err := a.RunWorker(t.Context(), workerRequest(t, ports.ProviderCursor, ports.WorkerBatch))
	if err != nil || result.FailureCode == nil || *result.FailureCode != authBlocked ||
		result.AuthWitness == nil || *result.AuthWitness != "stderr" {
		t.Fatalf("missing explicit terminal login failure: %+v, %v", result, err)
	}
	now := time.Now().UTC()
	fact := contract.WorkerFact(ports.WorkerFailedState, ports.WorkerFailureSource, now, "verify_cli_login")
	if contract.WorkerFactAt(fact, now).State != ports.WorkerFailedState ||
		contract.WorkerFactAt(fact, now.Add(ports.WorkerDiagnosticTTL)).State != ports.WorkerExpired {
		t.Fatal("explicit failure state or expiration lost")
	}
	payload, err := json.Marshal(contract.PublicWorkerDiagnostics(report.WorkerDiagnostics))
	if err != nil || strings.Contains(string(payload), "synthetic-desktop-account") || strings.Contains(string(payload), a.Config.Executables[ports.ProviderCursor]) {
		t.Fatalf("sensitive installation facts: %s, %v", payload, err)
	}
}
