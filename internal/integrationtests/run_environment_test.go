package integrationtests

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	goruntime "runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/provider"
	"github.com/Aias00/agent-task-orchestrator/internal/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

const fixtureWorkerResult = `{"status":"blocked","summary":"Synthetic result","blocker":"","next_step":""}`
const fixtureDSHVersion = "0.2.2-rc.2"

func TestRunEnvironment(t *testing.T) {
	if mode := os.Getenv("ATO_RUN_ENVIRONMENT_FIXTURE"); mode != "" {
		runEnvironmentAgent(mode)
		os.Exit(0)
	}
	t.Run("codex_native_and_cluster", func(t *testing.T) {
		f := newLocal(t)
		node := ports.NodeBinding{Cluster: "synthetic-cluster", Node: "edge", Instance: "node-incarnation"}
		p := seedEnvironmentRun(t, f, ports.ProviderCodex, &node)
		codexHome := os.Getenv("CODEX_HOME")
		must(t, os.MkdirAll(codexHome, 0700))
		must(t, os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte("[mcp_servers.other]\ncommand = 'synthetic-secret-config'\n"), 0600))
		worker := fixtureEnvironmentExecutable(t, f.root, "version")
		adapter := provider.Adapter{Exec: platform.Executor{}, Inspector: platform.Inspector{}, Config: provider.Config{
			Env: []string{"HOME=" + f.root, "CODEX_HOME=" + codexHome}, CodexHome: codexHome,
			Executables: map[ports.ProviderKind]string{ports.ProviderCodex: worker}, CodexDisabledMCP: []string{"basic-memory"},
			CodexLocalSockets: []string{f.root},
		}}
		executeEnvironmentRun(t, f, p, adapter)
		// Reads are projections of the finished run, including after config changes.
		must(t, os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte("[mcp_servers.basic-memory]\ncommand = 'never-start'\n"), 0600))
		got := checkClusterEnvironment(t, f, p, node)
		wantSocket := "unsampled"
		if goruntime.GOOS == "darwin" {
			wantSocket = "local_proxy_allowlist"
		}
		if got.Cleanup != "released" || got.ObservedScope != "process" || len(got.Attempts) != 1 || len(got.CleanupGroups) != 1 {
			t.Fatalf("worker or cleanup evidence missing: %+v", got)
		}
		attempt := got.Attempts[0]
		if got.Declared.Agent != ports.ProviderCodex || got.Declared.Sandbox != ports.SandboxWorkspaceWrite ||
			attempt.Launch.LocalSocketPolicy != wantSocket || attempt.Launch.BasicMemory != "not_configured" ||
			(wantSocket == "local_proxy_allowlist" && attempt.Launch.LocalSocketSource != "codex_launch_flags") ||
			attempt.Launch.Sandbox != ports.SandboxWorkspaceWrite || attempt.Witness == nil ||
			attempt.Witness.Source != "codex_thread_start" || attempt.Witness.Sandbox != ports.SandboxWorkspaceWrite || attempt.Witness.AgentVersion != "1.2.3" ||
			got.CleanupGroups[0].Source != "executor_cleanup" {
			t.Fatalf("launch was confused with protocol evidence: %+v %+v", got.Declared, attempt)
		}
	})
	t.Run("material_native_ack", func(t *testing.T) {
		f := newLocal(t)
		ctx, cancel := context.WithTimeout(f.ctx, 15*time.Second)
		defer cancel()
		p := seedEnvironmentRun(t, f, ports.ProviderCodex, nil)
		codexHome := os.Getenv("CODEX_HOME")
		must(t, os.MkdirAll(codexHome, 0700))
		adapter := provider.Adapter{Exec: platform.Executor{}, Inspector: platform.Inspector{}, Config: provider.Config{
			Env: []string{"HOME=" + f.root, "CODEX_HOME=" + codexHome}, CodexHome: codexHome,
			Executables: map[ports.ProviderKind]string{ports.ProviderCodex: fixtureEnvironmentExecutable(t, f.root, "steer")},
		}}
		executor := environmentRunExecutor(f, p, adapter)
		done := make(chan struct{})
		var runErr error
		go func() {
			runErr = executor.Execute(ctx, p)
			close(done)
		}()
		defer func() {
			cancel()
			<-done
		}()
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		cursor := ports.EventID(0)
		started := false
		for !started {
			events, err := f.store.Events(ctx, taskOne, &cursor, 200)
			must(t, err)
			for _, event := range events {
				cursor = event.Ref.ID
				started = started || event.Kind == "native_turn_started"
			}
			if started {
				break
			}
			select {
			case <-done:
				t.Fatalf("run settled before the turn started: %v", runErr)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-ticker.C:
			}
		}
		h := f.handler()
		path := "/api/v1/tasks/" + string(taskOne)
		added := replyFrom(t, h, request(ctx, "POST", path+"/inputs", `{"text":"live fixture material"}`, "runtime-steer"))
		requireReply(t, added, "")
		<-done
		must(t, runErr)
		res := replyFrom(t, h, request(ctx, "GET", path+"/surface?details=true", "", ""))
		requireReply(t, res, "")
		got := decode[presentation.TaskSurface](t, res.Data).Task.Inputs
		if got == nil || got.NativeDelivery != "runtime_acknowledged" || got.Acknowledged == nil ||
			*got.Acknowledged != 1 || got.Covered != nil || !got.Pending {
			t.Fatalf("native steer receipt failed to reach task surface: %s", res.Data)
		}
	})
	t.Run("codex_missing_version_and_explicit_override", func(t *testing.T) {
		f := newLocal(t)
		p := seedEnvironmentRun(t, f, ports.ProviderCodex, nil)
		codexHome := os.Getenv("CODEX_HOME")
		must(t, os.MkdirAll(codexHome, 0700))
		must(t, os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte("[mcp_servers.basic-memory]\ncommand = 'never-start'\n"), 0600))
		adapter := provider.Adapter{Exec: platform.Executor{}, Inspector: platform.Inspector{}, Config: provider.Config{
			Env: []string{"HOME=" + f.root, "CODEX_HOME=" + codexHome}, CodexHome: codexHome,
			Executables:      map[ports.ProviderKind]string{ports.ProviderCodex: fixtureEnvironmentExecutable(t, f.root, "no-version")},
			CodexDisabledMCP: []string{"basic-memory"},
		}}
		executeEnvironmentRun(t, f, p, adapter)
		got := localRunEnvironment(t, f, taskOne)
		if len(got.Attempts) != 1 || got.Attempts[0].Launch.BasicMemory != "disabled_by_launch" ||
			got.Attempts[0].Launch.LocalSocketPolicy != "unsampled" || got.Attempts[0].Witness == nil || got.Attempts[0].Witness.AgentVersion != "" {
			t.Fatalf("missing facts or override were misclassified: %+v", got)
		}
		row, err := f.store.Task(f.ctx, taskOne)
		must(t, err)
		resume := p
		resume.RunID, resume.Kind, resume.ExpectedRowRevision = runTwo, ports.RunResume, row.Revision
		_, err = f.store.PrepareRun(f.ctx, resume)
		must(t, err)
		adapter.Config.Executables[ports.ProviderCodex] = filepath.Join(f.root, "missing-provider")
		executeEnvironmentRun(t, f, resume, adapter)
		fresh := localRunEnvironment(t, f, taskOne)
		if fresh.RunID != runTwo || fresh.SamplingStatus != "not_sampled" || fresh.Cleanup != "unknown" || len(fresh.CleanupGroups) != 0 {
			t.Fatalf("new unissued run inherited its predecessor's facts: %+v", fresh)
		}
	})
	for _, backend := range []string{"seatbelt", "bubblewrap-apparmor"} {
		t.Run("dsh_"+backend, func(t *testing.T) {
			f := newLocal(t)
			p := seedEnvironmentRun(t, f, ports.ProviderDSH, nil)
			adapter := fixtureDSHAdapter(t, f, backend)
			executeEnvironmentRun(t, f, p, adapter)
			got := localRunEnvironment(t, f, taskOne)
			wantOS := "darwin"
			if backend == "bubblewrap-apparmor" {
				wantOS = "linux"
			}
			if got.Cleanup != "released" || got.Declared.Agent != ports.ProviderDSH || len(got.Attempts) != 1 || len(got.CleanupGroups) != 3 {
				t.Fatalf("expected two preflight groups and a distinct worker group: %+v", got)
			}
			attempt := got.Attempts[0]
			if attempt.Launch.Platform != wantOS || attempt.Launch.SandboxBackend != backend ||
				attempt.Launch.AgentVersion != fixtureDSHVersion || attempt.Launch.VersionSource != "dsh_installation_preflight" ||
				attempt.Launch.LocalSocketPolicy != "unsampled" || attempt.Witness == nil ||
				attempt.Witness.Source != "dsh_session_under_wrapper" || attempt.Witness.Sandbox != ports.SandboxWorkspaceWrite {
				t.Fatalf("wrong DSH environment: %+v", attempt)
			}
		})
	}
	t.Run("older_run_without_samples", func(t *testing.T) {
		f := newLocal(t)
		f.seed(t, taskOne, runOne, f.repo)
		binding := f.claim(t, taskOne, runOne)
		child := ports.ProcessIdentity{PID: 8100, Birth: "legacy-child"}
		must(t, f.store.RecordChild(f.ctx, binding, &child))
		_, err := f.store.RequestStop(f.ctx, ports.StopRequest{TaskID: taskOne, ExpectedRun: pointer(runOne)})
		must(t, err)
		must(t, f.store.SettleStop(f.ctx, ports.StopRequest{TaskID: taskOne, ExpectedRun: pointer(runOne)}, ports.ProcessExited))
		got := localRunEnvironment(t, f, taskOne)
		if got.Cleanup != "unknown" || got.SamplingStatus != "unavailable" || got.ObservedScope != "unknown" || len(got.CleanupGroups) != 0 || len(got.Attempts) != 0 {
			t.Fatalf("legacy settlement promoted to an observation: %+v", got)
		}
	})
	t.Run("reused_identity_does_not_signal_group", func(t *testing.T) {
		root := isolated(t)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		child, err := (platform.Executor{}).Start(ctx, ports.ExecRequest{Role: ports.ProcessProbe,
			Argv: []string{"/bin/sleep", "15"}, Directory: root, Env: []string{}, NewSession: true}, ports.ExecHooks{})
		must(t, err)
		defer platform.CloseStreams(child)
		defer func() {
			cleanup, done := context.WithTimeout(context.Background(), 5*time.Second)
			defer done()
			_, err := (platform.Inspector{}).StopOwnedGroup(cleanup, child.Group(), 100*time.Millisecond)
			must(t, err)
			_, err = child.Reap(cleanup)
			must(t, err)
		}()
		group := child.Group()
		group.Leader.Birth = strings.Repeat("0", 64)
		settlement, observation, err := (platform.Inspector{}).StopOwnedGroupEvidence(ctx, group, time.Millisecond)
		if err == nil || settlement != ports.ProcessUnknown || observation != ports.ProcessOther {
			t.Fatalf("reused group: settlement %s, observation %s, error %v", settlement, observation, err)
		}
		live, err := child.ProbeExit(ctx)
		must(t, err)
		if live != ports.ProcessLive {
			t.Fatalf("identity mismatch affected the live child: %s", live)
		}
	})
	t.Run("recovery_only_checks_identity", func(t *testing.T) {
		f := newLocal(t)
		f.seed(t, taskOne, runOne, f.repo)
		binding := f.claim(t, taskOne, runOne)
		must(t, f.store.RecordRunChild(f.ctx, binding, ports.ProcessIdentity{PID: 8100, Birth: "private-fixture-birth"}, nil))
		must(t, f.store.SaveProgress(f.ctx, ports.RunProgress{Run: binding,
			Event: &ports.Event{Kind: "worker_started", Detail: json.RawMessage(`{"attempt":1}`)}}))
		// An imported recovery snapshot can retain the child identity on a settled run.
		db, err := sql.Open("sqlite", f.path)
		must(t, err)
		defer db.Close()
		_, err = db.ExecContext(f.ctx, "UPDATE runs SET phase='settled' WHERE id=?", runOne)
		must(t, err)
		_, err = db.ExecContext(f.ctx, "UPDATE tasks SET status='blocked' WHERE id=?", taskOne)
		must(t, err)
		f.process.disposition = ports.ProcessOther
		h := f.handler()
		path := "/api/v1/tasks/" + string(taskOne)
		status := replyFrom(t, h, request(f.ctx, "GET", path, "", ""))
		requireReply(t, status, "")
		proof := decode[struct {
			Recovery struct {
				Token ports.SHA256 `json:"recovery_token"`
			} `json:"recovery"`
		}](t, status.Data)
		if !contract.ValidSHA(proof.Recovery.Token) {
			t.Fatalf("recovery token missing from authorized status: %s", status.Data)
		}
		body := fmt.Sprintf(`{"run_id":%q,"recovery_token":%q,"evidence_sha256":%q}`, runOne, proof.Recovery.Token, contract.SHA256([]byte("operator-receipt")))
		requireReply(t, replyFrom(t, h, request(f.ctx, "POST", path+"/recover", body, "recover-process")), "")
		got := localRunEnvironment(t, f, taskOne)
		if got.Cleanup != "unknown" || len(got.CleanupGroups) != 1 || got.CleanupGroups[0].Disposition != ports.ProcessUnknown ||
			got.CleanupGroups[0].RecoveryObservation == nil || got.CleanupGroups[0].RecoveryObservation.Disposition != ports.ProcessOther {
			t.Fatalf("recovery identity observation was promoted into group release: %+v", got)
		}
	})
	for _, disposition := range []ports.ProcessDisposition{ports.ProcessExited, ports.ProcessOther, ports.ProcessUnknown} {
		t.Run("stop_"+string(disposition), func(t *testing.T) {
			f := newLocal(t)
			f.seed(t, taskOne, runOne, f.repo)
			binding := f.claim(t, taskOne, runOne)
			child := ports.ProcessIdentity{PID: 8100, Birth: "private-fixture-birth"}
			must(t, f.store.RecordRunChild(f.ctx, binding, child, nil))
			f.process.disposition = disposition
			if disposition == ports.ProcessUnknown {
				f.process.inspectError = fmt.Errorf("synthetic denied observation")
			}
			h := f.handler()
			path := "/api/v1/tasks/" + string(taskOne) + "/stop"
			requireReply(t, replyFrom(t, h, request(f.ctx, "POST", path, `{}`, "stop-process")), "")
			got := localRunEnvironment(t, f, taskOne)
			wantCleanup := "unknown"
			if disposition == ports.ProcessExited {
				wantCleanup = "released"
			}
			if got.Cleanup != wantCleanup || len(got.CleanupGroups) != 1 || got.CleanupGroups[0].Disposition != disposition {
				t.Fatalf("incorrect STOP observation: %+v", got)
			}
			if disposition != ports.ProcessUnknown && got.CleanupGroups[0].Source != "stop_cleanup" {
				t.Fatalf("missing STOP attribution: %+v", got.CleanupGroups)
			}
		})
	}
}

type environmentWorktree struct{ ports.Worktrees }

func (environmentWorktree) Verify(_ context.Context, w ports.Worktree) (ports.Worktree, error) {
	return w, nil
}

// SQLite's owner is the test executor. Agent groups use the real process
// inspector and can be reaped by the same production runtime code.
type environmentInspector struct {
	platform.Inspector
	owner *fakeProcess
}

func (i environmentInspector) Identify(ctx context.Context, pid int) (ports.ProcessIdentity, error) {
	if pid == os.Getpid() {
		return i.owner.Identify(ctx, pid)
	}
	return i.Inspector.Identify(ctx, pid)
}

func seedEnvironmentRun(t *testing.T, f *localFixture, kind ports.ProviderKind, node *ports.NodeBinding) ports.RunPreparation {
	t.Helper()
	codec, _ := configureAdmission(t, f)
	agent := fmt.Sprintf(`{"kind":%q}`, kind)
	if kind == ports.ProviderCodex {
		agent = `{"kind":"codex","transport":"app_server"}`
	}
	raw := fmt.Appendf(nil, `{"schema_version":1,"repo":"demo","base_ref":"0000000000000000000000000000000000000001",
		"worker_contract":{"objective":"fixture","scope":"temporary fixture","authorization":"synthetic",
		"agent":%s,"sandbox":"workspace-write","acceptance":[{"id":"inspect","kind":"manual","description":"Inspect synthetic evidence","checks":null}]}}`, agent)
	frozen, err := codec.NormalizeTask(f.ctx, ports.SpecNormalization{
		Source: ports.SpecSource{RepoAlias: f.repo.Alias, RawSpec: raw}, Repository: f.repo,
	})
	must(t, err)
	b := ports.TaskBinding{ID: taskOne, Kind: ports.StandaloneTask, Repository: f.repo, Node: node}
	wt := ports.Worktree{Task: b, Base: frozen.Base, Path: filepath.Join(f.root, string(b.ID)), Ref: "refs/heads/ato/" + string(b.ID)}
	must(t, os.MkdirAll(wt.Path, 0700))
	p := ports.RunPreparation{Task: b, RunID: runOne, Kind: ports.RunInitial, Frozen: frozen, Worktree: &wt}
	_, err = f.store.CreateTask(f.ctx, ports.TaskCreation{Task: ports.TaskRecord{
		Summary: ports.TaskSummary{Task: b}, Spec: frozen, Worktree: &wt, Origin: ports.SubmissionOrigin{Kind: "api"},
	}, Run: &p})
	must(t, err)
	return p
}

func environmentRunExecutor(f *localFixture, p ports.RunPreparation, adapter provider.Adapter) *runtime.Executor {
	return &runtime.Executor{Rows: f.store, Runs: f.store, Control: f.store, Material: f.store, Live: f.store,
		Worktrees: environmentWorktree{}, Inspector: environmentInspector{owner: f.process}, Locks: platform.Locks{}, Codec: contract.Codec{},
		RuntimeRoot: filepath.Join(f.root, "runtime"), StateRoot: f.root, Version: "synthetic-runtime",
		Workers: map[ports.ProviderKind]ports.WorkerAdapter{p.Frozen.Contract.Agent.Kind: adapter},
	}
}

func executeEnvironmentRun(t *testing.T, f *localFixture, p ports.RunPreparation, adapter provider.Adapter) {
	t.Helper()
	executor := environmentRunExecutor(f, p, adapter)
	must(t, executor.Execute(f.ctx, p))
	if p.RunID == runOne {
		row, err := f.store.Task(f.ctx, p.Task.ID)
		must(t, err)
		if row.Summary.Blocker == nil || *row.Summary.Blocker != "WORKER_BLOCKED" {
			after := ports.EventID(0)
			events, err := f.store.Events(f.ctx, p.Task.ID, &after, 200)
			must(t, err)
			for _, event := range events {
				if event.Kind == "worker_failure_evidence" || event.Kind == "worker_finished" {
					t.Logf("%s %s", event.Kind, event.Detail)
				}
			}
			t.Fatalf("worker did not settle from its synthetic result: %+v", row.Summary.State)
		}
	}
}

func localRunEnvironment(t *testing.T, f *localFixture, task ports.TaskID) ports.RunEnvironmentEvidence {
	t.Helper()
	h := f.handler()
	path := "/api/v1/tasks/" + string(task)
	status := replyFrom(t, h, request(f.ctx, "GET", path, "", ""))
	evidence := replyFrom(t, h, request(f.ctx, "GET", path+"/evidence?section=execution", "", ""))
	requireReply(t, status, "")
	requireReply(t, evidence, "")
	statusDoc := decode[struct {
		Execution struct {
			Environment *ports.RunEnvironmentEvidence `json:"execution_environment"`
		} `json:"execution_evidence"`
	}](t, status.Data)
	public := decode[struct {
		Environment *ports.RunEnvironmentEvidence `json:"execution_environment"`
	}](t, evidence.Data)
	if public.Environment == nil || !reflect.DeepEqual(statusDoc.Execution.Environment, public.Environment) {
		t.Fatalf("missing or inconsistent public evidence: %s %s", status.Data, evidence.Data)
	}
	for _, private := range []string{f.root, "synthetic-secret-config", "private-fixture-birth", "scope_sha256", "process_sha256", "private-native-thread"} {
		if strings.Contains(string(evidence.Data), private) {
			t.Fatalf("private value in execution evidence: %q", private)
		}
	}
	return *public.Environment
}

func fixtureEnvironmentExecutable(t *testing.T, root, mode string) string {
	t.Helper()
	binary, err := os.Executable()
	must(t, err)
	path := filepath.Join(root, "fixture-"+mode)
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
	script := `#!/bin/sh
if [ "$1" = app-server ] && [ "$2" = --help ]; then
    printf '%s\n' 'Usage: codex app-server [OPTIONS] --listen stdio://'
    exit 0
fi
export ATO_RUN_ENVIRONMENT_FIXTURE=` + quote(mode) +
		"\nexec " + quote(binary) + " -test.run='^TestRunEnvironment$'\n"
	must(t, os.WriteFile(path, []byte(script), 0700))
	return path
}

func runEnvironmentAgent(mode string) {
	output := json.NewEncoder(os.Stdout)
	if mode == "dsh" {
		_, _ = io.Copy(io.Discard, os.Stdin)
		_ = output.Encode(map[string]any{"type": "session", "sessionId": "synthetic-session"})
		_ = output.Encode(map[string]any{"type": "final", "sessionId": "synthetic-session",
			"reason": map[string]string{"kind": "completed"}, "text": fixtureWorkerResult})
		return
	}
	cwd, _ := os.Getwd()
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		var row struct {
			ID     json.RawMessage
			Method string
		}
		_ = json.Unmarshal(scanner.Bytes(), &row)
		reply := func(result any) {
			_ = output.Encode(map[string]any{"id": row.ID, "result": result})
		}
		switch row.Method {
		case "initialize":
			userAgent := "fixture-without-version"
			if mode == "version" {
				userAgent = "codex_cli_rs/1.2.3 (fixture)"
			}
			reply(map[string]string{"codexHome": "/private/fixture-codex", "platformFamily": "unix", "platformOs": "fixture", "userAgent": userAgent})
		case "thread/start":
			reply(map[string]any{"cwd": cwd, "approvalPolicy": "never", "sandbox": map[string]string{"type": "workspaceWrite"},
				"thread": map[string]string{"id": "private-native-thread"}})
		case "turn/start":
			reply(map[string]any{"turn": map[string]string{"id": "synthetic-turn"}})
			if mode == "steer" {
				continue
			}
			fallthrough
		case "turn/steer":
			if row.Method == "turn/steer" {
				reply(map[string]string{"turnId": "synthetic-turn"})
			}
			_ = output.Encode(map[string]any{"method": "item/completed", "params": map[string]any{
				"threadId": "private-native-thread", "turnId": "synthetic-turn",
				"item": map[string]string{"type": "agentMessage", "phase": "final_answer", "text": fixtureWorkerResult},
			}})
			_ = output.Encode(map[string]any{"method": "turn/completed", "params": map[string]any{
				"threadId": "private-native-thread", "turn": map[string]string{"id": "synthetic-turn", "status": "completed"},
			}})
		}
	}
}

type environmentSandbox struct {
	ports.Sandbox
	executable string
	backend    string
}

func (s environmentSandbox) Prepare(_ context.Context, _ ports.SandboxRequest, command ports.ExecRequest) (ports.SandboxedExec, error) {
	command.Argv = []string{s.executable}
	return ports.SandboxedExec{Exec: command, Report: ports.CapabilityDiagnostic{
		Declaration: ports.CapabilityDeclaration{Protocol: s.backend},
	}}, nil
}

type environmentDSHExec struct {
	platform.Executor
	headless, base string
}

func (e environmentDSHExec) Run(ctx context.Context, cmd ports.ExecRequest, hooks ports.ExecHooks) (ports.ProcessResult, error) {
	var output string
	switch {
	case len(cmd.Argv) == 4 && cmd.Argv[1] == "-e":
		packageVersion := func(file string) map[string]string {
			return map[string]string{"version": fixtureDSHVersion, "file": file}
		}
		raw, err := json.Marshal(map[string]any{"node": "24.9.0",
			"packages": []any{packageVersion(e.headless), packageVersion(e.base)}})
		if err != nil {
			return ports.ProcessResult{}, err
		}
		output = string(raw)
	case slices.Contains(cmd.Argv, "--version"):
		output = fixtureDSHVersion
	default:
		return ports.ProcessResult{}, fmt.Errorf("unexpected fixture invocation")
	}
	cmd.Argv = []string{"/bin/sh", "-c", `printf '%s\n' "$1"`, "fixture", output}
	return e.Executor.Run(ctx, cmd, hooks)
}

func fixtureDSHAdapter(t *testing.T, f *localFixture, backend string) provider.Adapter {
	t.Helper()
	root := f.root
	if goruntime.GOOS == "linux" {
		var err error
		root, err = os.MkdirTemp("/var/tmp", "ato-dsh-environment-")
		must(t, err)
		t.Cleanup(func() { must(t, os.RemoveAll(root)) })
	}
	entry := filepath.Join(root, "fixture.js")
	headless := filepath.Join(root, "headless", "package.json")
	base := filepath.Join(root, "base", "package.json")
	for _, file := range []string{entry, headless, base,
		filepath.Join(root, "headless", "lib", "startup.js"), filepath.Join(root, "headless", "lib", "index.js"),
		filepath.Join(root, "headless", "cordis.patch.yml"), filepath.Join(root, "base", "cordis.patch.yml")} {
		must(t, os.MkdirAll(filepath.Dir(file), 0700))
		must(t, os.WriteFile(file, []byte("synthetic"), 0600))
	}
	config := &provider.DSHConfig{
		Executable: entry, Node: "/bin/sh", DefaultModel: "synthetic",
		Models:    map[string]provider.DSHModel{"synthetic": {Provider: "deepseek-official", Model: "synthetic-model"}},
		APIKeyEnv: "DEEPSEEK_API_KEY",
	}
	adapter := provider.Adapter{
		Exec: environmentDSHExec{headless: headless, base: base}, Inspector: platform.Inspector{},
		Sandbox: environmentSandbox{executable: fixtureEnvironmentExecutable(t, f.root, "dsh"), backend: backend},
		Config:  provider.Config{Env: []string{"HOME=" + f.root, "ATO_HOME=" + os.Getenv("ATO_HOME"), "DEEPSEEK_API_KEY=synthetic-secret-config"}, DSH: config},
	}
	diagnostics, err := adapter.Diagnose(f.ctx, ports.DoctorRequest{ProbeVersions: true})
	must(t, err)
	for _, d := range diagnostics.Diagnostics {
		if d.Declaration.Provider == ports.ProviderDSH && d.Version != nil {
			_, hash, found := strings.Cut(d.Detail, " fingerprint ")
			if found && contract.ValidSHA(ports.SHA256(hash)) {
				config.VerifiedModes = map[ports.SandboxMode]ports.SHA256{ports.SandboxWorkspaceWrite: ports.SHA256(hash)}
				return adapter
			}
		}
	}
	t.Fatal("the synthetic DSH installation did not pass its ordinary version checks")
	return provider.Adapter{}
}

type environmentAuthority struct {
	cluster.ServiceAuthority
	cluster.NodeInputAuthority
	row ports.ClusterTask
}

func (a *environmentAuthority) ClusterTask(_ context.Context, id ports.TaskID) (ports.ClusterTask, error) {
	if id != a.row.Task.ID {
		return ports.ClusterTask{}, contract.Error(ports.ErrNotFound, &id)
	}
	return a.row, nil
}

func (a *environmentAuthority) ClusterInputs(_ context.Context, id ports.TaskID) ([]ports.InputRecord, error) {
	if id != a.row.Task.ID {
		return nil, contract.Error(ports.ErrNotFound, &id)
	}
	return nil, nil
}

func (*environmentAuthority) WithTaskCommandFence(context.Context, ports.LeaseCommand, func(context.Context, ports.ClusterTask, ports.CommandRecord) error) error {
	return contract.Error(ports.ErrUnsupportedCapability, nil)
}

func (*environmentAuthority) CommandHistory(context.Context, ports.TaskID, ports.InputPage) (ports.Page[ports.CommandRecord], error) {
	return ports.Page[ports.CommandRecord]{}, nil
}

func (a *environmentAuthority) Authorize(_ context.Context, q ports.AuthorityRequest) (ports.AuthorizedScope, error) {
	if q.Task == nil || q.Task.TaskID != a.row.Task.ID || q.Operation == ports.OpRecover {
		return ports.AuthorizedScope{}, contract.Error(ports.ErrForbidden, nil)
	}
	return ports.AuthorizedScope{Task: &a.row.Task}, nil
}

type environmentNode struct {
	*cluster.Node
	foreign *ports.NodeBinding
}

func (n *environmentNode) Evidence(ctx context.Context, b ports.NodeBinding, q ports.NodeEvidenceRequest) (ports.NodeEvidence, error) {
	out, err := n.Node.Evidence(ctx, b, q)
	if n.foreign == nil || err != nil {
		return out, err
	}
	task := ports.TaskBinding{ID: taskOne, Node: n.foreign}
	if out.Evidence != nil && out.Evidence.Environment != nil {
		out.Evidence.Environment.Scope = contract.RunEnvironmentScope(task, runOne)
	}
	if out.Status != nil && out.Status.Execution.Environment != nil {
		out.Status.Execution.Environment.Scope = contract.RunEnvironmentScope(task, runOne)
	}
	return out, nil
}

func checkClusterEnvironment(t *testing.T, f *localFixture, p ports.RunPreparation, node ports.NodeBinding) ports.RunEnvironmentEvidence {
	t.Helper()
	outside := p.Task
	outside.ID = taskTwo
	snapshot := func(run ports.RunID) *ports.StatusView {
		doc, err := contract.Encode(map[string]any{"execution": map[string]any{"run_id": run}})
		must(t, err)
		return &ports.StatusView{Document: doc}
	}
	auth := &environmentAuthority{row: ports.ClusterTask{
		Task: outside, Placement: ports.Placement{Node: node, Repo: f.repo.Alias, LocalTaskID: taskOne},
		Spec: p.Frozen, Status: "blocked", Snapshot: snapshot(runOne),
	}}
	remote := &environmentNode{Node: &cluster.Node{
		Binding: node, Authority: auth, Repositories: map[ports.RepoAlias]ports.Repository{f.repo.Alias: f.repo},
		Runtime: cluster.LocalNodeRuntime{Store: f.store, Git: &gitops.Repository{WorktreesDir: f.root}, Host: &host.RuntimeHost{Queries: f.queries}},
	}}
	service := cluster.Service{Authority: auth, Auth: auth, NodesRPC: remote, RPCTimeout: 3 * time.Second}
	caller := ports.Caller{Authority: ports.ClusterAuthority, Principal: "fixture"}
	target := ports.TaskTarget{TaskID: taskTwo}
	section := ports.EvidenceExecution
	read := func(shouldHaveEnvironment bool) *ports.RunEnvironmentEvidence {
		env := "execution_environment"
		status, err := service.Status(f.ctx, caller, ports.StatusRequest{Target: target})
		must(t, err)
		evidence, err := service.Evidence(f.ctx, caller, ports.EvidenceRequest{Target: target, Section: &section})
		must(t, err)
		projector := presentation.New()
		statusPayload, _ := projector.Status(status)["execution_evidence"].(map[string]any)
		evidencePayload := projector.Evidence(evidence)
		if evidencePayload["task_id"] != taskTwo {
			t.Fatalf("wrong logical cluster task: %+v", evidencePayload)
		}
		raw, _ := evidencePayload[env].(json.RawMessage)
		if (len(raw) != 0) != shouldHaveEnvironment || !reflect.DeepEqual(statusPayload[env], evidencePayload[env]) {
			t.Fatalf("cluster status/evidence mismatch: %+v %+v", statusPayload, evidencePayload)
		}
		if len(raw) != 0 {
			got := decode[ports.RunEnvironmentEvidence](t, raw)
			return &got
		}
		return nil
	}
	proof := read(true)
	trace, err := service.Trace(f.ctx, caller, ports.TraceRequest{Target: target, Timeline: &ports.TimelineQuery{RunID: &p.RunID}})
	must(t, err)
	if trace.Timeline == nil || trace.Timeline.Environment == nil || trace.Timeline.Environment.TaskID != taskTwo {
		t.Fatalf("cluster trace lost its public run environment reference: %+v", trace)
	}
	ref := trace.Timeline.Environment
	exact := ports.EvidenceRequest{Target: target, Section: &ref.Section, RunEnvironment: &ports.RunEnvironmentSelector{
		RunID: ref.RunID, SourceInstance: &ref.SourceInstance,
	}}
	auth.row.Snapshot = snapshot(runTwo)
	read(false)
	evidence, err := service.Evidence(f.ctx, caller, exact)
	must(t, err)
	if evidence.Environment == nil || evidence.Target.ID != taskTwo ||
		jsonText(t, evidence.Environment.Evidence) != jsonText(t, *proof) {
		t.Fatalf("linked environment lost its run when the checkpoint advanced: %+v", evidence)
	}
	auth.row.Snapshot = snapshot(runOne)
	remote.foreign = &ports.NodeBinding{Cluster: node.Cluster, Node: node.Node, Instance: "other-incarnation"}
	read(false)
	_, err = service.Evidence(f.ctx, caller, exact)
	requireCode(t, err, ports.ErrBindingChanged)
	remote.foreign = nil
	read(true)
	return *proof
}
