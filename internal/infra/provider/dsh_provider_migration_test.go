package provider

import (
	"context"
	"encoding/json"

	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

const migrationDSHSecret = "synthetic-offline-dsh-value"

func TestProviderMigrationDSHStream(t *testing.T) {
	for _, test := range []struct {
		name, text string
		code       ports.ErrorCode
		status     ports.WorkerStatus
	}{
		{"long", completed, "", ports.WorkerCompleted},
		{"blocked", strings.Replace(completed, `"completed"`, `"blocked"`, 1), "", ports.WorkerBlocked},
		{"needs_input", strings.Replace(completed, `"completed"`, `"needs_input"`, 1), "", ports.WorkerNeedsInput},
		{"spoof", completed, "DSH_MISSING_FINAL", ports.WorkerFailed},
		{"mismatch", completed, "DSH_SESSION_MISMATCH", ports.WorkerFailed},
		{"duplicate", completed, "DSH_DUPLICATE_FINAL", ports.WorkerFailed},
		{"partial", completed, "DSH_OUTPUT_TRUNCATED", ports.WorkerFailed},
		{"large_line", completed, "DSH_OUTPUT_TRUNCATED", ports.WorkerFailed},
		{"after", completed, "DSH_EVENT_AFTER_FINAL", ports.WorkerFailed},
		{"fence", "```json\n" + completed + "\n```", "DSH_INVALID_FINAL_RESULT", ports.WorkerFailed},
		{"duplicate_key", strings.Replace(completed, `"completed"`, `"completed","status":"blocked"`, 1), "DSH_INVALID_FINAL_RESULT", ports.WorkerFailed},
		{"blank_summary", strings.Replace(completed, "structured terminal", "", 1), "DSH_INVALID_FINAL_RESULT", ports.WorkerFailed},
		{"extra_property", strings.Replace(completed, "{", `{"extra":true,`, 1), "DSH_INVALID_FINAL_RESULT", ports.WorkerFailed},
		{"credential", strings.Replace(completed, "structured terminal", migrationDSHSecret, 1), "DSH_RESULT_CREDENTIAL", ports.WorkerFailed},
		{"nonzero", completed, processError, ports.WorkerFailed},
		{"stop", completed, ports.ErrStopped, ports.WorkerBlocked},
		{"deadline", completed, processTimeout, ports.WorkerBlocked},
		{"cleanup_unknown", completed, ports.ErrCleanupBlocked, ports.WorkerBlocked},
	} {
		t.Run(test.name, func(t *testing.T) {
			executor, inspector := platform.Executor{}, platform.Inspector{}
			req := workerRequest(t, ports.ProviderDSH, ports.WorkerBatch)
			if err := os.Mkdir(req.RuntimeDir, 0700); err != nil {
				t.Fatal(err)
			}
			cfg := DSHConfig{Executable: "/synthetic/bin.js", Node: "/synthetic/node", APIKeyEnv: "ATO_DSH_PROVIDER_TEST_KEY", BaseURL: dshBaseURL,
				Models: map[string]DSHModel{"flash": {Provider: dshProvider, Model: "deepseek-flash"}, "pro": {Provider: dshProvider, Model: "deepseek-v4-pro"}}}
			session := "session-fixture"
			finalSession := session
			if test.name == "mismatch" {
				finalSession = "session-other"
			}
			final := string(jsonData(map[string]any{"type": "final", "sessionId": finalSession, "reason": map[string]string{"kind": "completed"}, "text": test.text}))
			cmdScript := `prompt=$(cat)
case "$prompt" in
  *additionalProperties*) ;;
  *) exit 9 ;;
esac
printf '%s\n' '{"type":"session","sessionId":"session-fixture"}'
case "$1" in
  long) /usr/bin/awk 'BEGIN { s=""; for(j=0;j<16384;j++) s=s"x";
      for(i=0;i<600;i++) {
        printf "{\"type\":\"tool_result\",\"result\":\"%s\"}\n", s;
        printf "%s\n", s > "/dev/stderr"
      }}' ;;
  large_line) /usr/bin/awk 'BEGIN { printf "{\"type\":\"tool_result\",\"result\":\""; for(i=0;i<300000;i++) printf "x"; print "\"}" }' ;;
  spoof) printf '%s\n' "{\"type\":\"tool_result\",\"result\":$2}"; exit 0 ;;
  partial) printf '%s' "$2"; exit 0 ;;
esac
printf '%s\n' "$2"
case "$1" in
  duplicate) printf '%s\n' "$2" ;;
  after) printf '%s\n' '{"type":"text","text":"late"}' ;;
  nonzero) exit 1 ;;
  stop|deadline) : > ready; exec /bin/sleep 20 ;;
esac
`
			a := Adapter{Exec: executor, Inspector: inspector, Sandbox: migrationSandbox{prepare: func(q ports.SandboxRequest, cmd ports.ExecRequest) (ports.SandboxedExec, error) {
				patch := argValue(cmd.Argv, "--patch")
				want := []string{cfg.Node, cfg.Executable, "--profile", "headless", "--patch", patch, "--json", "--permission-mode", "workspace-write", "--approval-policy", "never", "-"}
				if q.Role != ports.ProcessWorker || q.Provider != ports.ProviderDSH || !slices.Equal(cmd.Argv, want) || platform.EnvValue(cmd.Env, cfg.APIKeyEnv) != migrationDSHSecret || platform.EnvValue(cmd.Env, "ATO_HOME") != "" {
					t.Fatalf("DSH command: %+v, %+v", q, cmd)
				}
				if entries, err := os.ReadDir(platform.EnvValue(cmd.Env, "DSH_HOME")); err != nil || len(entries) != 0 {
					t.Fatalf("DSH home not fresh: %v (%v)", entries, err)
				}
				data, err := os.ReadFile(patch)
				if err != nil || strings.Contains(string(data), migrationDSHSecret) {
					t.Fatalf("invalid generated overlay: %v", err)
				}
				var raw []object
				if err := json.Unmarshal(data, &raw); err != nil {
					t.Fatal(err)
				}
				index := map[string]object{}
				for _, item := range raw {
					index[field[string](item, "id")] = item
				}
				for _, tool := range []string{"tool-agent-team", "tool-subagent", "tool-bash"} {
					if !field[bool](index[tool], "disabled") {
						t.Fatalf("overlay did not disable %s", tool)
					}
				}
				if index["bash-sandbox"] != nil || field[string](field[object](index["permission"], "config"), "defaultPreset") != "workspace-write" ||
					field[DSHModel](index["agent-default-model"], "config") != cfg.Models["pro"] {
					t.Fatalf("unexpected overlay: %s", data)
				}
				cmd.Argv = []string{"/bin/sh", "-c", cmdScript, "dsh-fixture", test.name, final}
				return ports.SandboxedExec{Exec: cmd}, nil
			}}}
			if test.name == "cleanup_unknown" {
				a.Exec = recordedExec{start: func(ctx context.Context, cmd ports.ExecRequest, hooks ports.ExecHooks) (ports.ChildProcess, error) {
					child, err := executor.Start(ctx, cmd, hooks)
					if err != nil {
						return nil, err
					}
					t.Cleanup(func() { _ = platform.CloseStreams(child) })
					return unverifiedMigrationChild{ChildProcess: child}, nil
				}}
				a.Inspector = unverifiedMigrationInspector{ProcessInspector: inspector}
			}
			var child ports.ProcessGroup
			req.Hooks.Exec.Started = func(group ports.ProcessGroup) error { child = group; return nil }
			if test.name == "stop" {
				req.Hooks.Exec.Stop = func(context.Context) (bool, error) {
					_, err := os.Stat(filepath.Join(req.Worktree, "ready"))
					return err == nil, nil
				}
			}
			limit := 12 * time.Second
			if test.name == "deadline" {
				limit = 2 * time.Second
			}
			ctx, cancel := context.WithTimeout(t.Context(), limit)
			defer cancel()
			out, err := a.executeDSH(ctx, req, cfg, cfg.Models["pro"], migrationDSHSecret)
			if err != nil || out.Status != test.status || out.Blocker != string(test.code) && test.code != "" {
				t.Fatalf("DSH %s: %+v (%v)", test.name, out, err)
			}
			if test.code == "" {
				meta, err := decode(out.Metadata)
				if err != nil || !out.Reported || out.Summary != "structured terminal" || field[string](meta, "provider") != dshProvider ||
					field[string](meta, "model") != "deepseek-v4-pro" || field[string](meta, "version") != dshVersion ||
					field[string](meta, "session_id") != session || field[string](meta, "terminal_kind") != "completed" {
					t.Fatalf("DSH terminal: %+v %s (%v)", out, out.Metadata, err)
				}
			} else if out.Reported {
				t.Fatalf("accepted failed protocol as a worker report: %+v", out)
			}
			if test.name == "stop" || test.name == "deadline" {
				if _, err := os.Stat(filepath.Join(req.Worktree, "ready")); err != nil {
					t.Fatalf("fixture never sent a final: %v", err)
				}
			}
			if members, err := inspector.Members(t.Context(), child.PGID); child.Leader.Birth == "" || err != nil || len(members) != 0 {
				t.Fatalf("DSH group %v not settled: %v (%v)", child, members, err)
			}
			wantEntries := 0
			if test.name == "cleanup_unknown" {
				wantEntries = 1
			}
			if entries, err := os.ReadDir(req.RuntimeDir); err != nil || len(entries) != wantEntries {
				t.Fatalf("DSH privacy cleanup: %v (%v)", entries, err)
			}
		})
	}
}

func TestProviderMigrationDSHDoctorAndDispatch(t *testing.T) {
	root := t.TempDir()
	// The Linux provider deliberately rejects installations under /tmp or /run.
	if runtime.GOOS == "linux" {
		dir, err := os.MkdirTemp("/var/tmp", "ato-dsh-fixture-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		root = dir
	}
	files := []string{"node", "bin.js", "headless/package.json", "base/package.json", "headless/lib/startup.js", "headless/lib/index.js", "headless/cordis.patch.yml", "base/cordis.patch.yml"}
	for _, name := range files {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0700); err != nil {
			t.Fatal(err)
		}
	}
	cfg := &DSHConfig{Executable: filepath.Join(root, "bin.js"), Node: filepath.Join(root, "node"), APIKeyEnv: "ATO_DSH_PROVIDER_TEST_KEY",
		DefaultModel: "flash", Models: map[string]DSHModel{"flash": {Provider: dshProvider, Model: "deepseek-flash"}, "pro": {Provider: dshProvider, Model: "deepseek-v4-pro"}},
		VerifiedModes: map[ports.SandboxMode]ports.SHA256{}}
	probeCalls, workerCalls := 0, 0
	a := Adapter{Config: Config{DSH: cfg, Env: []string{cfg.APIKeyEnv + "=" + migrationDSHSecret}}, Inspector: platform.Inspector{},
		Exec: recordedExec{run: func(_ context.Context, cmd ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
			probeCalls++
			if cmd.Role != ports.ProcessProbe || platform.EnvValue(cmd.Env, cfg.APIKeyEnv) != "" || cmd.Argv[0] != cfg.Node {
				t.Fatalf("nonlocal probe: %+v", cmd)
			}
			body := dshVersion
			switch cmd.Argv[1] {
			case "-e":
				body = string(jsonData(map[string]any{"node": "24.9.0", "packages": []map[string]string{
					{"file": filepath.Join(root, "headless/package.json"), "version": dshVersion}, {"file": filepath.Join(root, "base/package.json"), "version": dshVersion}}}))
			case cfg.Executable:
				if !slices.Contains(cmd.Argv, "--version") {
					t.Fatalf("unexpected probe: %+v", cmd)
				}
			default:
				t.Fatalf("unexpected probe: %+v", cmd)
			}
			exit := 0
			return ports.ProcessResult{Code: ok, ExitCode: &exit, Cleanup: ports.ProcessExited, Stdout: []byte(body)}, nil
		}},
		Sandbox: migrationSandbox{
			prepare: func(ports.SandboxRequest, ports.ExecRequest) (ports.SandboxedExec, error) {
				workerCalls++
				return ports.SandboxedExec{}, errors.New("synthetic execution boundary")
			},
			diagnose: func(q ports.SandboxRequest) ports.CapabilityDiagnostic {
				if q.Provider != ports.ProviderDSH || q.Role != ports.ProcessWorker {
					t.Fatalf("wrong provider probe: %+v", q)
				}
				yes := true
				return ports.CapabilityDiagnostic{Available: &yes, Declaration: ports.CapabilityDeclaration{Protocol: "synthetic"}}
			},
		},
	}
	if _, err := a.Diagnose(t.Context(), ports.DoctorRequest{}); err != nil || probeCalls != 0 {
		t.Fatalf("passive doctor: %v calls=%d", err, probeCalls)
	}
	normalized, err := a.dshSettings("", "")
	if err != nil {
		t.Fatal(err)
	}
	fingerprint, err := a.dshFingerprint(t.Context(), normalized, ports.WorkerRequest{}, nil)
	if err != nil || fingerprint == "" {
		t.Fatalf("DSH installation: %s (%v)", fingerprint, err)
	}
	cfg.VerifiedModes[ports.SandboxWorkspaceWrite] = fingerprint
	report, err := a.dshCapabilities(t.Context())
	if err != nil || report.ProtocolCompatible == nil || !*report.ProtocolCompatible || !report.Modes[ports.SandboxWorkspaceWrite].Available ||
		report.Modes[ports.SandboxReadOnly].Available || len(report.Models) != 2 || workerCalls != 0 {
		t.Fatalf("DSH doctor: %+v (%v)", report, err)
	}
	for _, test := range []struct {
		name, model       string
		mode              ports.SandboxMode
		offline, dispatch bool
	}{
		{"default", "", ports.SandboxWorkspaceWrite, false, true}, {"registered", "pro", ports.SandboxWorkspaceWrite, false, true},
		{"unregistered", "old", ports.SandboxWorkspaceWrite, false, false}, {"unverified", "pro", ports.SandboxReadOnly, false, false},
		{"offline", "pro", ports.SandboxWorkspaceWrite, true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			req := workerRequest(t, ports.ProviderDSH, ports.WorkerBatch)
			req.Sandbox.Mode = test.mode
			if test.model != "" {
				req.Agent.Model, req.Dispatch.Worker.Model = &test.model, &test.model
			}
			if test.offline {
				offline := false
				req.Sandbox.NetworkAccess = &offline
			}
			before := workerCalls
			spec := ports.FrozenSpec{Contract: ports.WorkerContract{Agent: req.Agent, Sandbox: req.Sandbox}}
			admitted := a.ValidatePlacement(t.Context(), spec, false)
			if test.dispatch && admitted != nil || !test.dispatch && !isMigrationCode(admitted, ports.ErrUnsupportedCapability) {
				t.Fatalf("DSH placement admission: %v", admitted)
			}
			out, err := a.RunWorker(t.Context(), req)
			if err != nil || out.Blocker != string(ports.ErrUnsupportedCapability) || (workerCalls > before) != test.dispatch {
				t.Fatalf("DSH admission: %+v (%v), calls before=%d now=%d", out, err, before, workerCalls)
			}
		})
	}
}

func isMigrationCode(err error, code ports.ErrorCode) bool {
	var api *ports.APIError
	return errors.As(err, &api) && api.Code == code
}

type unverifiedMigrationChild struct{ ports.ChildProcess }

func (c unverifiedMigrationChild) Reap(ctx context.Context) (ports.ProcessResult, error) {
	result, err := c.ChildProcess.Reap(ctx)
	result.Cleanup = ports.ProcessUnknown
	return result, errors.Join(err, platform.ErrProcessUnknown)
}

type unverifiedMigrationInspector struct{ ports.ProcessInspector }

func (unverifiedMigrationInspector) StopOwnedGroup(context.Context, ports.ProcessGroup, time.Duration) (ports.ProcessDisposition, error) {
	return ports.ProcessUnknown, platform.ErrProcessUnknown
}
