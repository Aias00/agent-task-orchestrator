package provider

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

const completed = `{"status":"completed","summary":"structured terminal","blocker":"","next_step":""}`

func syntheticFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("../../testdata/compat/provider", name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestTransportCredentialAliasesExcluded(t *testing.T) {
	env := []string{"TOKEN_REF=synthetic-transport", "ALIAS=synthetic-transport", "ALIAS2=other-protected-value",
		"CODEX_THREAD_ID=fixture-thread", "DEEPSEEK_API_KEY=synthetic-dsh", "DSH_ALIAS=synthetic-dsh", "PATH=/usr/bin"}
	if got := Environment(env, []string{"TOKEN_REF"}, []string{"other-protected-value"}); !slices.Equal(got, []string{"PATH=/usr/bin"}) {
		t.Fatalf("unexpected environment keys: %v", got)
	}
	if !containsSecret([]byte(`{"field":"synthetic\u002dtransport"}`), []string{"synthetic-transport"}) {
		t.Fatal("escaped transport credential was missed")
	}
}

func TestConflictRepairSettingsStayWithController(t *testing.T) {
	worker := "ATO_CONFLICT_REPAIR_WORKER=/fixture/repair"
	parents := "ATO_CONFLICT_REPAIR_PARENTS=fixture-parent"
	alias := "REPAIR_ALIAS=/fixture/repair"
	env := []string{worker, parents, alias, "ATO_PG_DSN=fixture-dsn", "DSN_ALIAS=fixture-dsn", "PATH=/usr/bin"}
	if got := ControllerEnvironment(env, nil); !slices.Equal(got, []string{worker, parents, alias, "PATH=/usr/bin"}) {
		t.Fatalf("unexpected controller environment: %v", got)
	}
	if got := Environment(env, nil, nil); !slices.Equal(got, []string{"PATH=/usr/bin"}) {
		t.Fatalf("unexpected provider environment: %v", got)
	}
}

func TestWorkerStreamTerminals(t *testing.T) {
	ctx := context.Background()
	data := syntheticFixture(t, "cursor.jsonl")
	doc, failed, err := cursorResult(data)
	if result, validation := contract.ValidateWorkerResult(doc); err != nil || validation != nil || failed || result.Summary != "terminal assistant answer" {
		t.Fatalf("unexpected Cursor result: %+v, failed=%v, %v, %v", result, failed, err, validation)
	}
	onlyTool := bytes.Split(data, []byte("\n"))[0]
	doc, failed, err = cursorResult(onlyTool)
	if len(doc) != 0 || failed || err != nil {
		t.Fatal("accepted a tool result as a Cursor terminal")
	}
	var samples []ports.UsageSample
	req := ports.WorkerRequest{Agent: ports.AgentSelection{Kind: ports.ProviderPi}, Hooks: ports.ProviderHooks{
		Usage: func(_ context.Context, sample ports.UsageSample) error {
			samples = append(samples, sample)
			return nil
		},
	}}
	pi := syntheticFixture(t, "pi.jsonl")
	data, _, err = piResult(ctx, req, pi)
	result, validation := contract.ValidateWorkerResult(data)
	if err != nil || validation != nil || result.Summary != "pi final" || len(samples) != 2 ||
		samples[0].Input == nil || *samples[0].Input != 10 || samples[1].Output == nil || *samples[1].Output != 8 {
		t.Fatalf("unexpected Pi terminal or samples: %v, %v, %+v, %+v", err, validation, result, samples)
	}
	if _, _, err = piResult(ctx, req, bytes.TrimSuffix(bytes.TrimSpace(pi), []byte(`{"type":"agent_end"}`))); err == nil {
		t.Fatal("accepted a Pi stream without a lifecycle terminal")
	}
	req.Agent.Kind = ports.ProviderClaude
	samples = nil
	data, _, failed, err = (Adapter{}).batchResult(ctx, req, syntheticFixture(t, "claude.jsonl"), "", ok)
	result, validation = contract.ValidateWorkerResult(data)
	if err != nil || validation != nil || failed || result.Summary != "claude terminal" || len(samples) != 1 ||
		samples[0].CachedInput == nil || *samples[0].CachedInput != 2 {
		t.Fatalf("unexpected Claude terminal or samples: %+v, %+v", result, samples)
	}
}

func TestPiRequiresTerminalForCurrentAnswer(t *testing.T) {
	first := string(bytes.TrimSpace(syntheticFixture(t, "pi.jsonl"))) + "\n"
	second := `{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"second"}]}}`
	req := ports.WorkerRequest{}
	for _, suffix := range []string{`{"type":"agent_start"}`, `{"type":"turn_start"}`, second} {
		if _, _, err := piResult(t.Context(), req, []byte(first+suffix)); err == nil {
			t.Fatalf("accepted truncated stream ending in %s", suffix)
		}
	}
	for _, end := range []string{"agent_end", "agent_settled"} {
		stream := first + second + "\n" + `{"type":"` + end + `"}` + "\n" + `{"type":"session","id":"tail"}`
		doc, _, err := piResult(t.Context(), req, []byte(stream))
		if err != nil || string(doc) != "second" {
			t.Fatalf("%s: answer=%q err=%v", end, doc, err)
		}
	}
}

func TestDSHTerminalBindsNativeSession(t *testing.T) {
	var stream dshStream
	rows := bytes.Split(bytes.TrimSpace(syntheticFixture(t, "dsh.jsonl")), []byte("\n"))
	for _, line := range rows {
		row, err := decode(line)
		if err != nil {
			t.Fatal(err)
		}
		stream.receive(row)
	}
	if stream.issue != "" || stream.session != "dsh-synthetic" || stream.final == nil {
		t.Fatalf("unexpected DSH stream: %+v", stream)
	}
	terminal := stream.final
	result, err := contract.ValidateWorkerResult([]byte(field[string](terminal, "text")))
	if err != nil || result.Summary != "dsh terminal" {
		t.Fatalf("unexpected terminal: %+v %v", result, err)
	}
	stream.receive(terminal)
	if stream.issue != "DSH_DUPLICATE_FINAL" {
		t.Fatalf("duplicate final issue: %s", stream.issue)
	}
	stream = dshStream{session: "older-session"}
	stream.receive(terminal)
	if stream.issue != "DSH_SESSION_MISMATCH" {
		t.Fatalf("cross-session final issue: %s", stream.issue)
	}
}

type recordedExec struct {
	ports.Exec
	workerHelp ports.ProviderKind
	run        func(context.Context, ports.ExecRequest, ports.ExecHooks) (ports.ProcessResult, error)
	start      func(context.Context, ports.ExecRequest, ports.ExecHooks) (ports.ChildProcess, error)
}

func (f recordedExec) Run(ctx context.Context, req ports.ExecRequest, hooks ports.ExecHooks) (ports.ProcessResult, error) {
	if f.workerHelp != "" && req.Role == ports.ProcessProbe && slices.Contains(req.Argv, "--help") {
		return successfulCursorHelp(fixtureWorkerHelp(f.workerHelp, req.Argv)), nil
	}
	return f.run(ctx, req, hooks)
}

func (f recordedExec) Start(ctx context.Context, req ports.ExecRequest, hooks ports.ExecHooks) (ports.ChildProcess, error) {
	return f.start(ctx, req, hooks)
}

func workerRequest(t *testing.T, kind ports.ProviderKind, transport ports.WorkerTransport) ports.WorkerRequest {
	t.Helper()
	task := ports.TaskID("task-0123456789abcdef0123456789abcdef")
	run := ports.RunID("run-0123456789abcdef0123456789abcdef")
	agent := ports.AgentSelection{Kind: kind, Transport: transport}
	prompt := "Frozen synthetic task"
	return ports.WorkerRequest{Agent: agent,
		Dispatch: ports.DispatchIntent{Run: ports.RunBinding{Task: ports.TaskBinding{ID: task}, RunID: run, Attempt: 1, Owner: "owner"},
			Worker: agent, PromptSHA: contract.SHA256([]byte(prompt)), Inputs: ports.InputSnapshot{Digest: contract.SHA256([]byte("[]"))},
			Ref: ports.EventRef{TaskID: task, RunID: &run, ID: 1, SourceInstance: "synthetic-instance"}},
		Sandbox: ports.SandboxPolicy{Mode: ports.SandboxWorkspaceWrite}, Prompt: prompt,
		Worktree: t.TempDir(), RuntimeDir: filepath.Join(t.TempDir(), "runtime"),
	}
}

func fixtureExecutable(t *testing.T) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "synthetic-cli")
	if err := os.WriteFile(file, nil, 0700); err != nil {
		t.Fatal(err)
	}
	return file
}

func fixtureWorkerCodexHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	doc := `[mcp_servers."present"]
command = 'synthetic-mcp'
[mcp_servers."present".env]
TEST_TOKEN = "synthetic-config-token"

[mcp_servers.inline-example.env]
TEST_TOKEN = "synthetic-config-token"

[unrelated]
example = '''
[mcp_servers.missing]
'''
`
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(doc), 0600); err != nil {
		t.Fatal(err)
	}
	return home
}

func TestCodexCompletionSurvivesTempCleanupFailure(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("private socket grants are macOS-specific")
	}
	req := workerRequest(t, ports.ProviderCodex, ports.WorkerBatch)
	a := Adapter{Config: Config{Executables: map[ports.ProviderKind]string{ports.ProviderCodex: fixtureExecutable(t)}, CodexLocalSockets: []string{}}}
	var tmp string
	a.Exec = recordedExec{workerHelp: ports.ProviderCodex, run: func(_ context.Context, cmd ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
		tmp = envValue(cmd.Env, "TMPDIR")
		if !strings.HasPrefix(filepath.Base(tmp), "ato-w-") {
			t.Fatalf("expected private worker directory, got %q", tmp)
		}
		if err := os.Rename(tmp, tmp+".original"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Remove(tmp + ".original") })
		if err := os.Mkdir(tmp, 0700); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Remove(tmp) })
		if err := os.WriteFile(cmd.Argv[slices.Index(cmd.Argv, "-o")+1], []byte(completed), 0600); err != nil {
			t.Fatal(err)
		}
		exit := 0
		return ports.ProcessResult{ExitCode: &exit, Code: "OK", Cleanup: ports.ProcessExited}, nil
	}}
	result, err := a.RunWorker(t.Context(), req)
	if err != nil || !result.Reported || result.Status != ports.WorkerCompleted || result.TempCleanupFailure == nil ||
		result.TempCleanupFailure.Directory != filepath.Base(tmp) || result.TempCleanupFailure.Reason != "worker temporary directory identity changed" {
		t.Fatalf("cleanup altered worker outcome: %+v, %v", result, err)
	}
	if _, err := os.Stat(tmp); err != nil {
		t.Fatalf("replacement directory was removed: %v", err)
	}
}

func TestCodexBatchUsesFrozenRoleAndFlags(t *testing.T) {
	req := workerRequest(t, ports.ProviderCodex, ports.WorkerBatch)
	req.ControllerArgs = []string{"-c", `model="synthetic-selected"`, "-c", `approval_policy="always"`, "-c", `mcp_servers.fake.enabled=true`}
	var calls int
	a := Adapter{Config: Config{Env: []string{"SECRET_NAME=synthetic-secret"}, TransportCredentialNames: []string{"SECRET_NAME"},
		Executables:       map[ports.ProviderKind]string{ports.ProviderCodex: fixtureExecutable(t)},
		CodexHome:         fixtureWorkerCodexHome(t),
		CodexDisabledMCP:  []string{"present", "missing", "inline-example", "injected.enabled"},
		CodexLocalSockets: []string{}}}
	network := false
	req.Sandbox.NetworkAccess = &network
	modelFlag := `model="synthetic-selected"`
	a.Exec = recordedExec{workerHelp: ports.ProviderCodex, run: func(_ context.Context, cmd ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
		calls++
		flags := strings.Join(cmd.Argv, " ")
		if cmd.Role != ports.ProcessWorker || !cmd.NewSession || string(cmd.Stdin) != req.Prompt ||
			!strings.Contains(flags, "--sandbox workspace-write") || !strings.Contains(flags, `approval_policy="never"`) ||
			!strings.Contains(flags, modelFlag) || !strings.Contains(flags, "mcp_servers.present.enabled=false") ||
			!strings.Contains(flags, "mcp_servers.inline-example.enabled=false") ||
			strings.Contains(flags, "sandbox_workspace_write.network_access=false") != (runtime.GOOS != "darwin") ||
			strings.Contains(flags, `domains={"?*"="deny"}`) != (runtime.GOOS == "darwin") ||
			strings.Contains(flags, "--strict-config") != (runtime.GOOS == "darwin") ||
			strings.Contains(flags, "missing") || strings.Contains(flags, "fake") || strings.Contains(flags, "injected") ||
			strings.Contains(flags, "synthetic-config-token") || strings.Contains(strings.Join(cmd.Env, " "), "synthetic-secret") {
			t.Fatalf("incorrect frozen execution: %+v", cmd)
		}
		if modelFlag != `model="synthetic-selected"` && slices.Contains(cmd.Argv, `model="synthetic-selected"`) {
			t.Fatalf("controller selection leaked through: %q", cmd.Argv)
		}
		if err := os.WriteFile(cmd.Argv[slices.Index(cmd.Argv, "-o")+1], []byte(completed), 0600); err != nil {
			t.Fatal(err)
		}
		exit := 0
		return ports.ProcessResult{ExitCode: &exit, Code: "OK", Cleanup: ports.ProcessExited}, nil
	}}
	result, err := a.RunWorker(context.Background(), req)
	if err != nil || result.Status != ports.WorkerCompleted || !result.Reported || calls != 1 {
		t.Fatalf("worker result: %+v (%v), calls=%d", result, err, calls)
	}
	a.Config.CodexDefaultModel = "host-model"
	modelFlag = "--model host-model"
	if result, err = a.RunWorker(t.Context(), req); err != nil || result.Status != ports.WorkerCompleted || calls != 2 {
		t.Fatalf("worker did not apply the host model: %+v (%v)", result, err)
	}
	explicit := "explicit-model"
	req.Agent.Model, req.Dispatch.Worker.Model = &explicit, &explicit
	modelFlag = "--model explicit-model"
	if result, err = a.RunWorker(t.Context(), req); err != nil || result.Status != ports.WorkerCompleted || calls != 3 {
		t.Fatalf("worker did not preserve the explicit model: %+v (%v)", result, err)
	}
	req.Prompt += "modified"
	if _, err = a.RunWorker(context.Background(), req); err == nil || calls != 3 {
		t.Fatal("unbound prompt reached a provider")
	}
}

type appChild struct {
	ports.ChildProcess
	work         string
	stdout       *bytes.Buffer
	writes       []string
	threadParams object
	quota        *appQuotaFixture
	model        string
	turnError    map[string]any
}

func (c *appChild) Group() ports.ProcessGroup {
	return ports.ProcessGroup{Leader: ports.ProcessIdentity{PID: 40, Birth: "bridge-birth"}, PGID: 40}
}

func (c *appChild) Write(_ context.Context, data []byte) error {
	row, err := decode(bytes.TrimSpace(data))
	if err != nil {
		return err
	}
	method := field[string](row, "method")
	c.writes = append(c.writes, method)
	var replies []any
	switch method {
	case "initialize":
		replies = []any{map[string]any{"id": row["id"], "result": map[string]string{
			"codexHome": "/synthetic/home", "platformFamily": "unix", "platformOs": "synthetic", "userAgent": "fixture"}}}
	case "thread/start":
		c.threadParams = field[object](row, "params")
		result := map[string]any{"cwd": c.work, "approvalPolicy": "never",
			"sandbox": map[string]string{"type": "workspaceWrite"}, "thread": map[string]string{"id": "thread-native"}}
		if c.quota != nil {
			result["model"], result["modelProvider"] = c.quota.model, "openai"
		}
		if c.model != "" {
			result["model"], result["modelProvider"] = c.model, "fixture-provider"
		}
		replies = []any{map[string]any{"id": row["id"], "result": result}}
	case "account/read":
		if c.quota != nil {
			replies = []any{map[string]any{"id": row["id"], "result": map[string]any{"account": map[string]string{
				"type": "chatgpt", "email": "same-email@fixture.invalid"}, "userId": c.quota.user}}}
		}
	case "account/rateLimits/read":
		if c.quota != nil {
			replies = []any{map[string]any{"id": row["id"], "result": map[string]any{
				"rateLimits": c.quota.limits, "accountId": c.quota.account, "ordinaryUsageAllowed": c.quota.allowed}}}
		}
	case "turn/start":
		if c.turnError != nil {
			replies = []any{map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": "thread-native",
				"turn": map[string]any{"id": "turn-native", "status": "failed", "error": c.turnError}}}}
			break
		}
		replies = []any{
			map[string]any{"method": "item/completed", "params": map[string]any{"threadId": "wrong-thread", "turnId": "turn-false",
				"item": map[string]string{"type": "agentMessage", "text": "ignored"}}},
			map[string]any{"method": "item/completed", "params": map[string]any{"threadId": "thread-native", "turnId": "turn-native",
				"item": map[string]string{"type": "agentMessage", "phase": "final_answer", "text": completed}}},
			map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": "thread-native",
				"turn": map[string]string{"id": "turn-native", "status": "completed"}}},
		}
	}
	appTestMux.Lock()
	defer appTestMux.Unlock()
	for _, reply := range replies {
		c.stdout.Write(jsonData(reply))
		c.stdout.WriteByte('\n')
	}
	return nil
}

func TestRetryLineageAppServerTerminalCauses(t *testing.T) {
	var modelBinding ports.SHA256
	for _, tt := range []struct {
		name, model, diagnostic string
		info                    any
		want                    ports.FailureCause
	}{
		{"404 first", "fixture/model", `unexpected status 404 Not Found: {"code":"model_not_found","request_id":"first-fixture-request"}`, "other", ports.FailureModelNotFound},
		{"404 retried", "fixture/model", `unexpected status 404 Not Found: {"code":"model_not_found","request_id":"second-fixture-request"}`, "other", ports.FailureModelNotFound},
		{"TLS", "fixture/model", "error sending request: TLS handshake: connection reset by peer", "responseStreamConnectionFailed", ports.FailureTLSReset},
		{"502", "fixture/model", "generic upstream failure", map[string]any{"httpConnectionFailed": map[string]int{"httpStatusCode": 502}}, ports.FailureUpstream502},
		{"unknown", "fixture/model", "unexpected status 404 Not Found: invalid route", "other", ""},
		{"other model", "fixture/other", "", "modelNotFound", ports.FailureModelNotFound},
		{"missing identity", "", "", "modelNotFound", ports.FailureModelNotFound},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := workerRequest(t, ports.ProviderCodex, ports.WorkerAppServer)
			work, err := filepath.EvalSymlinks(req.Worktree)
			if err != nil {
				t.Fatal(err)
			}
			child := &appChild{work: work, stdout: &bytes.Buffer{}, model: tt.model,
				turnError: map[string]any{"message": tt.diagnostic, "codexErrorInfo": tt.info}}
			req.Hooks.Event = func(context.Context, ports.ProviderEvent) error { return nil }
			a := Adapter{Exec: recordedExec{workerHelp: ports.ProviderCodex, start: func(context.Context, ports.ExecRequest, ports.ExecHooks) (ports.ChildProcess, error) {
				return child, nil
			}}, Inspector: noSignals{}, Config: Config{Env: []string{}, Executables: map[ports.ProviderKind]string{ports.ProviderCodex: fixtureExecutable(t)}}}
			got, err := a.RunWorker(t.Context(), req)
			if err != nil || got.FailureCause != tt.want || got.Status != ports.WorkerBlocked {
				t.Fatalf("terminal failure = %+v, %v", got, err)
			}
			if strings.Contains(string(got.Metadata), "fixture-request") || strings.Contains(string(got.Metadata), "fixture/model") {
				t.Fatalf("diagnostic leaked into metadata: %s", got.Metadata)
			}
			switch tt.model {
			case "fixture/model":
				if modelBinding == "" {
					modelBinding = got.FailureBinding
				}
				if !contract.ValidSHA(got.FailureBinding) || got.FailureBinding != modelBinding {
					t.Fatalf("unstable model witness: %s, want %s", got.FailureBinding, modelBinding)
				}
			case "fixture/other":
				if !contract.ValidSHA(got.FailureBinding) || got.FailureBinding == modelBinding {
					t.Fatalf("different model shares witness %s", got.FailureBinding)
				}
			default:
				if got.FailureBinding != "" {
					t.Fatalf("unwitnessed model got bound: %s", got.FailureBinding)
				}
			}
		})
	}
}

func (c *appChild) CloseInput() error { return nil }

func (c *appChild) ReadStdout(ctx context.Context, out []byte) (int, error) {
	for {
		appTestMux.Lock()
		if c.stdout.Len() != 0 {
			n, err := c.stdout.Read(out)
			appTestMux.Unlock()
			return n, err
		}
		appTestMux.Unlock()
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(time.Millisecond):
		}
	}
}

func (c *appChild) ReadStderr(context.Context, []byte) (int, error) { return 0, io.EOF }

func (c *appChild) Reap(_ context.Context) (ports.ProcessResult, error) {
	return ports.ProcessResult{Cleanup: ports.ProcessExited}, nil
}

var appTestMux sync.Mutex

type noSignals struct{ ports.ProcessInspector }

func TestAppServerTerminalBeforeReply(t *testing.T) {
	testSocketAppServer(t, nil)
}

func TestLocalSocketAppServerOffline(t *testing.T) {
	testSocketAppServer(t, new(false))
}

func testSocketAppServer(t *testing.T, network *bool) {
	t.Helper()
	req := workerRequest(t, ports.ProviderCodex, ports.WorkerAppServer)
	req.Sandbox.NetworkAccess = network
	work, err := filepath.EvalSymlinks(req.Worktree)
	if err != nil {
		t.Fatal(err)
	}
	child := &appChild{work: work, stdout: &bytes.Buffer{}}
	req.ControllerArgs = []string{"-c", `model="controller-model"`, "-c", `model_reasoning_effort="high"`}
	var events []ports.ProviderEvent
	req.Hooks.Event = func(_ context.Context, event ports.ProviderEvent) error {
		events = append(events, event)
		return nil
	}
	var shortTmp string
	a := Adapter{Exec: recordedExec{workerHelp: ports.ProviderCodex, start: func(_ context.Context, cmd ports.ExecRequest, _ ports.ExecHooks) (ports.ChildProcess, error) {
		if cmd.Argv[1] != "app-server" || !slices.Equal(cmd.Argv[len(cmd.Argv)-2:], []string{"--listen", "stdio://"}) ||
			!slices.Contains(cmd.Argv, "mcp_servers.present.enabled=false") || strings.Contains(strings.Join(cmd.Argv, " "), "synthetic-config-token") {
			t.Fatalf("unexpected transport argv: %v", cmd.Argv)
		}
		if runtime.GOOS == "darwin" {
			shortTmp = envValue(cmd.Env, "TMPDIR")
			if !strings.HasPrefix(shortTmp, "/private/tmp/ato-w-") || !slices.Contains(cmd.Argv, "--strict-config") ||
				!slices.Contains(cmd.Argv, "sandbox_workspace_write.network_access=true") || strings.Contains(strings.Join(cmd.Argv, " "), `domains={"?*"="deny"}`) != (network != nil) ||
				!slices.Contains(cmd.Argv, `shell_environment_policy.set.GOCACHE="`+filepath.Join(shortTmp, "go-build")+`"`) {
				t.Fatalf("native worker did not receive the local proxy settings: %v", cmd.Argv)
			}
		} else if slices.Contains(cmd.Argv, "--strict-config") {
			t.Fatal("macOS socket settings were applied on another OS")
		}
		return child, nil
	}}, Inspector: noSignals{}, Config: Config{Env: []string{}, Executables: map[ports.ProviderKind]string{ports.ProviderCodex: fixtureExecutable(t)},
		CodexHome: fixtureWorkerCodexHome(t), CodexDefaultModel: "host-native", CodexDisabledMCP: []string{"present"}, CodexLocalSockets: []string{}}}
	out, err := a.RunWorker(context.Background(), req)
	native := ports.NativeTurn{ThreadID: "thread-native", TurnID: "turn-native"}
	if err != nil || out.Status != ports.WorkerCompleted || out.Native == nil || *out.Native != native ||
		!slices.Equal(child.writes, []string{"initialize", "initialized", "thread/start", "turn/start"}) {
		t.Fatalf("unexpected native evidence: %+v, events %+v, writes %v, error %v", out, events, child.writes, err)
	}
	assertAppServerTurnEvents(t, events, req.Dispatch, native, "stream_ended", "completed")
	if field[string](child.threadParams, "model") != "host-native" || field[object](child.threadParams, "config")["model_reasoning_effort"] != nil {
		t.Fatalf("native model precedence was not applied: %v", child.threadParams)
	}
	cfg := field[object](child.threadParams, "config")
	if string(cfg["sandbox_workspace_write.network_access"]) == "false" && shortTmp != "" {
		t.Fatal("thread/start disabled the managed proxy")
	}
	if shortTmp != "" {
		if _, err := os.Stat(shortTmp); !os.IsNotExist(err) {
			t.Fatalf("native worker temporary directory was not removed: %v", err)
		}
	}
}

func assertAppServerTurnEvents(t *testing.T, events []ports.ProviderEvent, dispatch ports.DispatchIntent, native ports.NativeTurn, endPhase, terminalStatus string) {
	t.Helper()
	wantCount := 3
	if terminalStatus != "" {
		wantCount++
	}
	if len(events) != wantCount {
		t.Fatalf("turn events = %s, want %d events", jsonData(events), wantCount)
	}
	start := events[1].Activity
	if start == nil || !start.Valid() {
		t.Fatalf("invalid stream start: %s", jsonData(events[1]))
	}
	activity := func(sequence int, phase string) ports.ProviderEvent {
		return ports.ProviderEvent{Kind: ports.WorkerProtocolActivityEvent, Run: dispatch.Run, Activity: &ports.WorkerProtocolActivity{
			Attempt: dispatch.Run.Attempt, Dispatch: dispatch.Ref.ID, Sequence: sequence,
			Transport: ports.WorkerAppServer, Stream: start.Stream, Phase: phase,
		}}
	}
	want := []ports.ProviderEvent{
		{Kind: "native_turn_started", Run: dispatch.Run, Native: &native,
			Detail: jsonData(map[string]string{"thread_id": native.ThreadID, "turn_id": native.TurnID})},
		activity(1, "stream_started"),
		activity(2, endPhase),
	}
	if terminalStatus != "" {
		want = append(want, ports.ProviderEvent{Kind: "native_turn_terminal", Run: dispatch.Run, Native: &native,
			Detail: jsonData(map[string]string{"thread_id": native.ThreadID, "turn_id": native.TurnID, "status": terminalStatus})})
	}
	for i, event := range events {
		if !reflect.DeepEqual(event, want[i]) {
			t.Fatalf("turn event %d = %s, want %s", i+1, jsonData(event), jsonData(want[i]))
		}
	}
}

type ackJournal struct {
	ports.ACPJournal
	seen   []string
	reject bool
}

func (j *ackJournal) WithACPAck(ctx context.Context, dispatch ports.ACPDispatch, stage string, write func(context.Context) error) error {
	j.seen = append(j.seen, stage+":"+dispatch.LaunchID)
	if j.reject {
		return errors.New("fence revoked")
	}
	return write(ctx)
}

func TestACPAcknowledgmentUsesFence(t *testing.T) {
	const launchID = "01111111-2222-4333-8444-555555555555"
	child := &appChild{stdout: &bytes.Buffer{}}
	journal := &ackJournal{reject: true}
	s := acpExchange{wire: &stdio{child: child, limit: 1024}, req: ports.ReviewRequest{ACP: journal}}
	d := ports.ACPDispatch{LaunchID: launchID}
	if err := s.ack(context.Background(), d, "launch"); err == nil || len(child.writes) != 0 ||
		!reflect.DeepEqual(journal.seen, []string{"launch:" + launchID}) {
		t.Fatal("bridge ACK escaped the ACP journal fence")
	}
	journal.reject = false
	if err := s.ack(context.Background(), d, "dispatch"); err != nil || len(child.writes) != 1 {
		t.Fatalf("expected the authorized ACK write, got error %v", err)
	}
}

func TestACPCorrelatedReceiptRejectsCrossLaunch(t *testing.T) {
	ctx := context.Background()
	launchID := "01111111-2222-4333-8444-555555555555"
	secondID := "11111111-2222-4333-8444-555555555555"
	intent := ports.ACPIntent{RequestID: "review-synthetic"}
	identity := map[string]any{"type": "receipt", "request_id": intent.RequestID, "record_id": intent.RequestID,
		"turn_id": "21111111-2222-4333-8444-555555555555", "session_sha256": strings.Repeat("a", 64), "rpc_id": 7,
		"launch_id": secondID, "delivery": "finished", "transport": "response", "turn_status": "completed",
		"cancel_requested": false, "cancel_written": false, "cancel_acknowledged": false}
	row, err := decode(jsonData(identity))
	if err != nil {
		t.Fatal(err)
	}
	s := acpExchange{intent: intent, launch: &ports.ACPLaunchWitness{LaunchID: launchID},
		dispatch: &ports.ACPDispatch{LaunchID: launchID}}
	if err := s.onReceipt(ctx, row); err == nil || s.receipt != nil {
		t.Fatal("accepted an ACP receipt from a different launch")
	}
}

type steerFixture struct {
	ports.NativeInput
	offer   ports.LiveInputOffer
	settled []ports.LiveInputReceipt
}

func (f *steerFixture) Offer(context.Context, ports.RunBinding, ports.NativeTurn) (*ports.LiveInputOffer, error) {
	return &f.offer, nil
}

func (f *steerFixture) BeginDelivery(context.Context, ports.LiveInputOffer) (ports.LiveInputReceipt, error) {
	return ports.LiveInputReceipt{Offer: f.offer, State: ports.EffectPrepared, Ref: &ports.EventRef{ID: 2}}, nil
}

func (f *steerFixture) SettleDelivery(_ context.Context, receipt ports.LiveInputReceipt) error {
	f.settled = append(f.settled, receipt)
	return nil
}

func TestSteerWrongTurnKeepsUnknownWithoutAck(t *testing.T) {
	req := workerRequest(t, ports.ProviderCodex, ports.WorkerAppServer)
	native := ports.NativeTurn{ThreadID: "thread-native", TurnID: "turn-native"}
	records := []ports.InputRecord{{ID: "input-0123456789abcdef0123456789abcdef", TaskID: req.Dispatch.Run.Task.ID,
		Revision: 1, Text: "Synthetic appended material", Actor: "fixture", Origin: ports.OriginCLI}}
	prompt, err := inputPrompt(records)
	if err != nil {
		t.Fatal(err)
	}
	delivery := &steerFixture{offer: ports.LiveInputOffer{Run: req.Dispatch.Run, Native: native, Records: records, Through: 1,
		PayloadSHA: contract.SHA256([]byte(prompt))}}
	req.LiveInput = delivery
	child := &appChild{stdout: &bytes.Buffer{}}
	frames := make(chan protocolFrame, 1)
	frames <- protocolFrame{data: []byte(`{"id":1,"result":{"turnId":"wrong-turn"}}`)}
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	s := appServer{req: req, native: native, ticker: ticker, wire: &stdio{child: child, frames: frames, limit: 4096}}
	paused, err := s.steer(context.Background())
	var api *ports.APIError
	if !errors.As(err, &api) || api.Code != ports.ErrInputDeliveryUnknown || !paused || len(delivery.settled) != 1 ||
		delivery.settled[0].State != ports.EffectUnknown || !slices.Equal(child.writes, []string{"turn/steer"}) {
		t.Fatalf("mismatched turn received ACK: paused=%v, err=%v, journal=%+v", paused, err, delivery.settled)
	}
}

type ownershipRows struct {
	ports.TaskRows
	ports.LocalRunTx
	row    ports.RunRecord
	clears int
}

func (o *ownershipRows) Run(context.Context, ports.RunID) (ports.RunRecord, error) { return o.row, nil }

func (o *ownershipRows) RecordChild(_ context.Context, _ ports.RunBinding, child *ports.ProcessIdentity) error {
	o.row.Child = child
	if child == nil {
		o.clears++
	}
	return nil
}

type ownershipInspector struct {
	ports.ProcessInspector
	state   ports.ProcessDisposition
	members []ports.ProcessIdentity
}

func (i *ownershipInspector) Inspect(_ context.Context, prior ports.ProcessIdentity) (ports.ProcessObservation, error) {
	return ports.ProcessObservation{Identity: prior, Disposition: i.state}, nil
}

func (i *ownershipInspector) Members(context.Context, int) ([]ports.ProcessIdentity, error) {
	return i.members, nil
}

func TestChildOwnershipRetiresOnlyEmptyProcessGroup(t *testing.T) {
	ctx := context.Background()
	req := workerRequest(t, ports.ProviderCodex, ports.WorkerBatch)
	old := ports.ProcessIdentity{PID: 40, Birth: "old"}
	rows := &ownershipRows{row: ports.RunRecord{Binding: req.Dispatch.Run, State: ports.RunRunning, Child: &old}}
	inspector := &ownershipInspector{state: ports.ProcessOther, members: []ports.ProcessIdentity{{PID: 40, Birth: "reused"}}}
	owner := ChildOwnership{Run: req.Dispatch.Run, Tasks: rows, Runtime: rows, Inspector: inspector}
	next := ports.ProcessGroup{Leader: ports.ProcessIdentity{PID: 41, Birth: "new"}, PGID: 41}
	start := owner.Hooks(ctx, ports.ExecHooks{}).Started
	if err := start(next); err == nil || rows.clears != 0 || rows.row.Child == nil || *rows.row.Child != old {
		t.Fatal("ownership moved while the prior group was unresolved")
	}
	inspector.state, inspector.members = ports.ProcessAbsent, nil
	if err := start(next); err != nil || rows.clears != 1 || rows.row.Child == nil || *rows.row.Child != next.Leader {
		t.Fatalf("ownership did not move after verified absence: %v", err)
	}
}
