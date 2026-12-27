package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/google/jsonschema-go/jsonschema"
)

// Inject the process at the sandbox boundary while exercising RunWorker's normal dispatch.
type batchSandboxFixture struct {
	ports.Sandbox
	process  ports.ProcessResult
	commands []ports.ExecRequest
}

func (s *batchSandboxFixture) Run(_ context.Context, _ ports.SandboxRequest, cmd ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
	s.commands = append(s.commands, cmd)
	return s.process, nil
}

func batchAdapter(t *testing.T, kind ports.ProviderKind, stdout, stderr string, exit int) (Adapter, *batchSandboxFixture) {
	t.Helper()
	code := ok
	if exit != 0 {
		code = processError
	}
	s := &batchSandboxFixture{process: ports.ProcessResult{Stdout: []byte(stdout), Stderr: []byte(stderr), ExitCode: &exit, Code: code, Cleanup: ports.ProcessExited}}
	return Adapter{Exec: recordedExec{workerHelp: kind}, Sandbox: s, Config: Config{Env: []string{"HOME=" + t.TempDir()}, Executables: map[ports.ProviderKind]string{kind: fixtureExecutable(t)}}}, s
}

func TestPiBatchLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name, stdout, stderr string
		exit                 int
		want                 ports.WorkerStatus
		blocker              ports.ErrorCode
	}{
		{"completed", string(syntheticFixture(t, "pi.jsonl")), "", 0, ports.WorkerCompleted, ""},
		{"authentication", "", "not logged in", 1, ports.WorkerBlocked, authBlocked},
		{"malformed", "not JSON", "", 0, ports.WorkerFailed, badProtocol},
		{"missing_cli", "", "", 0, ports.WorkerBlocked, noExecutable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, s := batchAdapter(t, ports.ProviderPi, tc.stdout, tc.stderr, tc.exit)
			if tc.name == "missing_cli" {
				a.Config.Executables[ports.ProviderPi] = filepath.Join(t.TempDir(), "missing-pi")
			}
			req := workerRequest(t, ports.ProviderPi, ports.WorkerBatch)
			result, err := a.RunWorker(t.Context(), req)
			if err != nil || result.Status != tc.want || result.Blocker != string(tc.blocker) {
				t.Fatalf("result = %+v, err = %v", result, err)
			}
			if tc.name == "missing_cli" {
				if len(s.commands) != 0 {
					t.Fatal("unavailable CLI was dispatched")
				}
				return
			}
			if len(s.commands) != 1 {
				t.Fatalf("dispatch count = %d", len(s.commands))
			}
			cmd := s.commands[0]
			if i := slices.Index(cmd.Argv, "--mode"); i < 0 || i+1 >= len(cmd.Argv) || cmd.Argv[i+1] != "json" {
				t.Fatalf("missing JSON mode: %q", cmd.Argv)
			}
			if tc.want == ports.WorkerCompleted && result.Summary != "pi final" {
				t.Fatalf("summary = %q", result.Summary)
			}
		})
	}
}

func TestCodexBatchLoopGuardWorkerResult(t *testing.T) {
	payload := syntheticFixture(t, "codex-loop-guard.txt")
	a := Adapter{Config: Config{Env: []string{"HOME=" + t.TempDir()},
		Executables: map[ports.ProviderKind]string{ports.ProviderCodex: fixtureExecutable(t)}}}
	a.Exec = recordedExec{workerHelp: ports.ProviderCodex, run: func(_ context.Context, cmd ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
		output := slices.Index(cmd.Argv, "-o")
		if output < 0 || output+1 >= len(cmd.Argv) {
			t.Fatal("Codex batch command did not provide an output path")
		}
		if err := os.WriteFile(cmd.Argv[output+1], payload, 0600); err != nil {
			t.Fatal(err)
		}
		exit := 0
		return ports.ProcessResult{
			Stdout:   []byte(`{"type":"thread.started","thread_id":"fixture-thread"}` + "\n" + `{"type":"turn.completed"}`),
			Stderr:   []byte("fixture stderr"),
			ExitCode: &exit,
			Code:     ok,
			Cleanup:  ports.ProcessExited,
		}, nil
	}}

	result, err := a.RunWorker(t.Context(), workerRequest(t, ports.ProviderCodex, ports.WorkerBatch))
	if err != nil || result.Status != ports.WorkerFailed || result.Blocker != string(ports.ErrWorkerLoopDetected) ||
		result.Termination == nil || result.Termination.Code != ports.ErrWorkerLoopDetected ||
		result.Termination.Reason != strings.TrimSpace(string(payload)) || result.Termination.Execution != "unknown" ||
		result.Termination.SideEffects != "unknown" {
		t.Fatalf("result = %+v, err = %v", result, err)
	}
}

func TestCursorAcceptedFinalEnvelopes(t *testing.T) {
	assistant := func(value string) string {
		return string(jsonData(map[string]any{"type": "assistant", "message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": value}}}}))
	}
	event := func(value any) string { return string(jsonData(map[string]any{"type": "result", "result": value})) }
	fenced := "```json\n" + completed + "\n```"
	for name, stream := range map[string]string{
		"raw": completed, "multiline": strings.ReplaceAll(completed, ",", ",\n"), "fenced": fenced,
		"terminal_string": event(completed), "terminal_object": event(json.RawMessage(completed)), "terminal_fence": event(fenced),
		"progress_before_final":           `{"type":"system","subtype":"init"}` + "\n" + assistant("working") + "\n" + event(completed),
		"narration_then_fenced_assistant": assistant("Working.") + "\n" + assistant(fenced) + "\n" + event("Working.\n\n"+fenced),
	} {
		t.Run(name, func(t *testing.T) {
			a, _ := batchAdapter(t, ports.ProviderCursor, stream, "", 0)
			result, err := a.RunWorker(t.Context(), workerRequest(t, ports.ProviderCursor, ports.WorkerBatch))
			if err != nil || !result.Reported || result.Status != ports.WorkerCompleted || result.Summary != "structured terminal" {
				t.Fatalf("result = %+v, err = %v", result, err)
			}
		})
	}
}

func TestCursorGitCredentialFieldNames(t *testing.T) {
	const prose = "Only username= and password= lines go back to Git."
	for _, tc := range []struct {
		summary string
		want    string
	}{
		{prose, "Only username and password lines go back to Git."},
		{"Read password= and username= fields.", "Read password and username fields."},
		{"password=fixture-value", ""},
		{"password= fixture-value", ""},
		{"username= and password= lines-secret", ""},
		{prose + " token=fixture-value", ""},
		{prose + " Authorization: Basic fixture", ""},
	} {
		t.Run(tc.summary, func(t *testing.T) {
			doc := strings.Replace(completed, "structured terminal", tc.summary, 1)
			// Cursor repeats the final assistant document after earlier progress text.
			fenced := "```json\n" + doc + "\n```"
			assistant := jsonData(map[string]any{"type": "assistant", "message": map[string]any{"content": fenced}})
			result := jsonData(map[string]any{"type": "result", "subtype": "success", "result": "Working.\n" + fenced})
			a, _ := batchAdapter(t, ports.ProviderCursor, string(assistant)+"\n"+string(result), "", 0)
			got, err := a.RunWorker(t.Context(), workerRequest(t, ports.ProviderCursor, ports.WorkerBatch))
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == "" {
				if got.Reported || got.Blocker != string(badProtocol) {
					t.Fatal("accepted sensitive text")
				}
			} else if !got.Reported || got.Status != ports.WorkerCompleted || got.Summary != tc.want {
				t.Fatalf("unexpected result: %+v", got)
			}
		})
	}
}

func TestCursorCredentialSuppression(t *testing.T) {
	const secret = "synthetic-cursor-secret-12345"
	escaped := ""
	for _, r := range secret {
		escaped += fmt.Sprintf("\\u%04x", r)
	}
	payload := strings.Replace(completed, "structured terminal", secret, 1)
	for _, tc := range []struct{ name, stdout, stderr string }{
		{"stdout", payload, "diagnostic"}, {"stderr", completed, secret}, {"escaped", strings.Replace(payload, secret, escaped, 1), ""}, {"argv", completed, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, s := batchAdapter(t, ports.ProviderCursor, tc.stdout, tc.stderr, 0)
			a.Config.Env = append(a.Config.Env, "CURSOR_API_KEY="+secret)
			req := workerRequest(t, ports.ProviderCursor, ports.WorkerBatch)
			if tc.name == "argv" {
				model := secret
				req.Agent.Model = &model
				req.Dispatch.Worker.Model = &model
			}
			res, err := a.RunWorker(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			if tc.name == "argv" {
				if len(s.commands) != 0 || res.Status != ports.WorkerBlocked || res.Blocker != "SECRET_IN_ARGUMENTS" {
					t.Fatalf("dispatches = %d, result = %+v", len(s.commands), res)
				}
				return
			}
			if len(s.commands) != 1 || res.Status != ports.WorkerFailed || res.Blocker != "SECRET_IN_WORKER_OUTPUT" || strings.Contains(fmt.Sprint(res), secret) {
				t.Fatalf("incorrect handling for %s", tc.name)
			}
			for _, name := range []string{"stdout.jsonl", "stderr.log"} {
				paths, err := filepath.Glob(filepath.Join(req.RuntimeDir, "worker-*", name))
				if err != nil || len(paths) != 1 {
					t.Fatalf("%s paths = %v, err = %v", name, paths, err)
				}
				data, err := os.ReadFile(paths[0])
				if err != nil || string(data) != "[REDACTED]\n" {
					t.Fatalf("%s was not fully suppressed", name)
				}
			}
		})
	}
}

func TestWorkerBlockerRejectsSensitiveDetails(t *testing.T) {
	t.Run("unconfigured GitLab PAT", func(t *testing.T) {
		body := `{"status":"blocked","summary":"fixture","blocker":"","next_step":"","blocker_details":{"version":1,"category":"missing_evidence","evidence":[{"path":"config.toml","observation":"glpat-` + strings.Repeat("x", 20) + `"}]}}`
		a, _ := batchAdapter(t, ports.ProviderCursor, body, "", 0)
		out, err := a.RunWorker(t.Context(), workerRequest(t, ports.ProviderCursor, ports.WorkerBatch))
		if err != nil || out.Reported || out.BlockerDetails != nil || out.Blocker != "SECRET_IN_WORKER_OUTPUT" {
			t.Fatalf("credential in receipt was accepted: code=%s err=%v", out.Blocker, err)
		}
	})

	for name, secret := range map[string]string{
		"CURSOR_API_KEY":            "synthetic-inline-credential",
		"ATO_DSH_PROVIDER_TEST_KEY": "providerFixture69qN2",
		"ATO_DSH_PROVIDER_KEY":      "providerFixture52kR8",
		"ATO_FEISHU_ENCRYPT_KEY":    "encryptFixture84sV6",
	} {
		t.Run(name, func(t *testing.T) {
			body := `{"status":"blocked","summary":"fixture","blocker":"","next_step":"","blocker_details":{"version":1,"category":"missing_evidence","missing":["` + secret + `"]}}`
			a, _ := batchAdapter(t, ports.ProviderCursor, body, "", 0)
			a.Config.Env = append(a.Config.Env, name+"="+secret)
			out, err := a.RunWorker(t.Context(), workerRequest(t, ports.ProviderCursor, ports.WorkerBatch))
			if err != nil || out.Reported || out.BlockerDetails != nil || out.Blocker != "SECRET_IN_WORKER_OUTPUT" {
				t.Fatalf("credential in receipt was accepted: code=%s err=%v", out.Blocker, err)
			}
		})
	}

	for name, observation := range map[string]string{
		"credential_assignment":    "password=synthetic-inline-credential",
		"service_token_assignment": "ATO_SERVER_TOKEN_OPERATOR_2=zU4PVcR2mSDY8VkL6qF0xJQn5RkC3wTa",
		"cluster_token_assignment": "ATO_CLUSTER_FIXTURE_NODE=w5F4Ts9qP8rZ2mY6sD3kL1XcV7nJ0uHb",
		"dsh_key_assignment":       "export ATO_DSH_PROVIDER_TEST_KEY=providerFixture69qN2",
		"dsh_short_key_assignment": "ATO_DSH_PROVIDER_KEY: 'providerFixture52kR8'",
		"feishu_key_assignment":    "ATO_FEISHU_ENCRYPT_KEY='encryptFixture84sV6'",
		"basic_authorization":      "Authorization: Basic Zml4dHVyZTpwYXNz",
		"cookie_header":            "Cookie: sessionid=fixture-request-session",
		"set_cookie_header":        "Set-Cookie: sessionid=fixture-response-session; HttpOnly",
	} {
		t.Run(name, func(t *testing.T) {
			body := `{"status":"blocked","summary":"fixture","blocker":"","next_step":"","blocker_details":{"version":1,"category":"missing_evidence","evidence":[{"path":"config.toml","observation":"` + observation + `"}]}}`
			a, _ := batchAdapter(t, ports.ProviderCursor, body, "", 0)
			out, err := a.RunWorker(t.Context(), workerRequest(t, ports.ProviderCursor, ports.WorkerBatch))
			if err != nil || out.Reported || out.BlockerDetails != nil || out.Blocker != string(badProtocol) {
				t.Fatalf("sensitive receipt was accepted: code=%s err=%v", out.Blocker, err)
			}
		})
	}

	const variableNames = "Check whether ATO_DSH_PROVIDER_TEST_KEY, ATO_DSH_PROVIDER_KEY and ATO_FEISHU_ENCRYPT_KEY are set"
	for _, tc := range []struct {
		name, observation, want string
	}{
		{"variable names", variableNames, variableNames},
		{"compiler include", "Compiler used -I/Users/fixture/private-include", "Compiler used -I[redacted]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"status":"blocked","summary":"fixture","blocker":"","next_step":"","blocker_details":{"version":1,"category":"missing_evidence","evidence":[{"path":"config.toml","observation":"` + tc.observation + `"}]}}`
			a, _ := batchAdapter(t, ports.ProviderCursor, body, "", 0)
			out, err := a.RunWorker(t.Context(), workerRequest(t, ports.ProviderCursor, ports.WorkerBatch))
			if err != nil || !out.Reported || out.Status != ports.WorkerBlocked || out.BlockerDetails == nil ||
				len(out.BlockerDetails.Evidence) != 1 || out.BlockerDetails.Evidence[0].Observation != tc.want {
				t.Fatalf("unexpected public diagnostic: %+v, err=%v", out, err)
			}
		})
	}
}

func TestBatchWorkerPublishesProviderResultSchema(t *testing.T) {
	for _, kind := range []ports.ProviderKind{ports.ProviderCodex, ports.ProviderClaude, ports.ProviderCursor, ports.ProviderPi} {
		t.Run(string(kind), func(t *testing.T) {
			a, sandbox := batchAdapter(t, kind, completed, "", 0)
			var wire []byte
			if kind == ports.ProviderCodex {
				a.Exec = recordedExec{workerHelp: kind, run: func(_ context.Context, cmd ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
					i := slices.Index(cmd.Argv, "--output-schema")
					if i < 0 || i+1 >= len(cmd.Argv) {
						t.Fatal("Codex schema argument missing")
					}
					var err error
					wire, err = os.ReadFile(cmd.Argv[i+1])
					return ports.ProcessResult{Code: ok}, err
				}}
			}
			if _, err := a.RunWorker(t.Context(), workerRequest(t, kind, ports.WorkerBatch)); err != nil {
				t.Fatal(err)
			}
			if kind != ports.ProviderCodex {
				if len(sandbox.commands) != 1 {
					t.Fatalf("dispatch count = %d", len(sandbox.commands))
				}
				cmd := sandbox.commands[0]
				_, promptSchema, found := strings.Cut(string(cmd.Stdin), "schema:\n")
				if !found {
					t.Fatal("worker schema missing from prompt")
				}
				wire = []byte(promptSchema)
				if kind == ports.ProviderClaude {
					i := slices.Index(cmd.Argv, "--json-schema")
					if i < 0 || i+1 >= len(cmd.Argv) || cmd.Argv[i+1] != promptSchema {
						t.Fatal("Claude flag and prompt must publish the same schema")
					}
				}
			}
			var schema jsonschema.Schema
			if err := json.Unmarshal(wire, &schema); err != nil {
				t.Fatal(err)
			}
			resolved, err := schema.Resolve(nil)
			if err != nil {
				t.Fatal(err)
			}
			const base = `{"status":"blocked","summary":"fixture","blocker":"","next_step":"","acceptance_suggestions":[]`
			for _, tc := range []struct {
				name, doc   string
				allowStrict bool
			}{
				{"legacy", base + "}", false},
				{"minimum details", base + `,"blocker_details":{"version":1,"category":"other"}}`, false},
				{"null details", base + `,"blocker_details":null}`, true},
				{"all details", base + `,"blocker_details":{"version":1,"category":"other","missing":[],"evidence":[],"affected":[],"suggested_owner":"","next_step":""}}`, true},
			} {
				var result any
				if err := json.Unmarshal([]byte(tc.doc), &result); err != nil {
					t.Fatal(err)
				}
				want := kind != ports.ProviderCodex || tc.allowStrict
				if err := resolved.Validate(result); (err == nil) != want {
					t.Errorf("%s accepted = %t, want %t (%v)", tc.name, err == nil, want, err)
				}
			}
		})
	}
}

func TestCursorFailureDiagnostics(t *testing.T) {
	for _, tc := range []struct{ diagnostic, blocker string }{
		{"Not logged in", "AUTH_BLOCKED"},
		{"authentication required", "AUTH_BLOCKED"},
		{"Auth required", "AUTH_BLOCKED"},
		{"quota exhausted", "PROVIDER_UNAVAILABLE"},
		{"rate limit exceeded", "PROVIDER_UNAVAILABLE"},
		{"Too many requests", "PROVIDER_UNAVAILABLE"},
		{"sandbox-exec: sandbox_init: Operation not permitted", "UNSUPPORTED_CAPABILITY"},
	} {
		t.Run(tc.diagnostic, func(t *testing.T) {
			for _, stream := range []struct {
				stdout, stderr string
				exit           int
				want           ports.WorkerStatus
				blocker        string
			}{
				{"", tc.diagnostic, 1, ports.WorkerBlocked, tc.blocker},
				{tc.diagnostic, "", 1, ports.WorkerFailed, "PROCESS_ERROR"},
				{string(jsonData(map[string]any{"type": "result", "is_error": true, "result": tc.diagnostic})), "", 0, ports.WorkerFailed, "PROCESS_ERROR"},
			} {
				a, _ := batchAdapter(t, ports.ProviderCursor, stream.stdout, stream.stderr, stream.exit)
				r, err := a.RunWorker(t.Context(), workerRequest(t, ports.ProviderCursor, ports.WorkerBatch))
				if err != nil || r.Status != stream.want || r.Blocker != stream.blocker {
					t.Fatalf("stream %+v: result %+v, err %v", stream, r, err)
				}
			}
		})
	}
	a, _ := batchAdapter(t, ports.ProviderCursor, strings.Replace(completed, "structured terminal", "fixed quota handling", 1), "", 0)
	r, err := a.RunWorker(t.Context(), workerRequest(t, ports.ProviderCursor, ports.WorkerBatch))
	if err != nil || r.Status != ports.WorkerCompleted {
		t.Fatalf("ordinary result mention was classified as quota failure: %+v, %v", r, err)
	}
}

func TestCursorRefusesInvalidAndNonzeroResults(t *testing.T) {
	terminal := string(jsonData(map[string]any{"type": "result", "result": completed}))
	assistant := string(jsonData(map[string]any{"type": "assistant", "message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": completed}}}}))
	for name, stream := range map[string]string{
		"empty": "", "plain": "done", "prefix": "prefix " + completed, "fence_trailer": "```json\n" + completed + "\n```\nextra",
		"array": "[]", "extra_field": strings.Replace(completed, "{", `{"extra":true,`, 1),
		"blank_summary": strings.Replace(completed, "structured terminal", " ", 1), "invalid_status": strings.Replace(completed, "completed", "failed", 1),
		"number_in_string_field": strings.Replace(completed, `"next_step":""`, `"next_step":3`, 1),
		"oversize_summary":       strings.Replace(completed, "structured terminal", strings.Repeat("a", 8193), 1),
		"duplicate_key":          strings.Replace(completed, "{", `{"status":"blocked",`, 1), "nonfinite": strings.Replace(completed, `"structured terminal"`, "NaN", 1),
		"assistant_only": assistant, "missing_terminal_result": assistant + "\n" + `{"type":"result","subtype":"success"}`,
		"tool_only": string(jsonData(map[string]any{"type": "tool_result", "result": completed})),
		"bad_final": terminal + "\n" + `{"type":"result","result":"bad final result"}`, "error_after_final": terminal + "\n" + `{"type":"error","message":"failed"}`,
		"trailing_non_json": terminal + "\nnot json", "terminal_error": string(jsonData(map[string]any{"type": "result", "is_error": true, "result": completed})),
		"nonzero": terminal,
	} {
		t.Run(name, func(t *testing.T) {
			exit := 0
			if name == "nonzero" {
				exit = 7
			}
			a, _ := batchAdapter(t, ports.ProviderCursor, stream, "", exit)
			r, err := a.RunWorker(t.Context(), workerRequest(t, ports.ProviderCursor, ports.WorkerBatch))
			if err != nil || r.Status != ports.WorkerFailed {
				t.Fatalf("unexpected result: %+v, %v", r, err)
			}
		})
	}
}

func TestDSHVersionMismatch(t *testing.T) {
	for name, versions := range map[string][2]string{"old_cli": {"0.2.1-rc.2", dshVersion}, "old_headless": {dshVersion, "0.2.1-rc.2"}} {
		t.Run(name, func(t *testing.T) {
			cfg := DSHConfig{Executable: filepath.Join(t.TempDir(), "bin.js"), Node: fixtureExecutable(t)}
			a := Adapter{Config: Config{Env: []string{}}}
			a.Exec = recordedExec{run: func(_ context.Context, cmd ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
				out := versions[0]
				if slices.Contains(cmd.Argv, "-e") {
					out = string(jsonData(map[string]any{"node": "24.9.0", "packages": []any{map[string]string{"version": versions[1], "file": "/unused"}, map[string]string{"version": dshVersion, "file": "/unused"}}}))
				}
				exit := 0
				return ports.ProcessResult{Code: ok, ExitCode: &exit, Cleanup: ports.ProcessExited, Stdout: []byte(out)}, nil
			}}
			var facts ports.DSHCapabilityFacts
			fingerprint, err := a.dshFingerprint(t.Context(), cfg, workerRequest(t, ports.ProviderDSH, ports.WorkerBatch), &facts)
			if err == nil || fingerprint != "" || facts.Version == nil || *facts.Version != versions[0] || facts.HeadlessVersion == nil || *facts.HeadlessVersion != versions[1] {
				t.Fatalf("fingerprint %q, facts %+v, err %v", fingerprint, facts, err)
			}
		})
	}
}

func TestDSHProviderEnvironmentDropsCredentialAliases(t *testing.T) {
	env := []string{"ATO_DSH_PROVIDER_TEST_KEY=synthetic-secret", "ALIAS=synthetic-secret", "KEEP=value"}
	if got := Environment(env, nil, nil); !slices.Equal(got, []string{"KEEP=value"}) {
		t.Fatalf("unexpected retained environment: %q", got)
	}
}

func TestWorkerOutputRedactionPreservesBinaryData(t *testing.T) {
	const secret = "synthetic-worker-secret"
	// Simulate bytes outside UTF-8, an embedded NUL, and distinct line endings on each stream.
	// The second line encodes the first character of the credential with a JSON escape.
	stdout := "\xff" + secret + "\x00\r\n" + `{"text":"\u0073ynthetic-worker-secret"}` + "\n"
	req := workerRequest(t, ports.ProviderPi, ports.WorkerBatch)
	a, _ := batchAdapter(t, ports.ProviderPi, stdout, "\xfe"+secret+"\r", 0)
	a.Config.Env = append(a.Config.Env, "ATO_TEST_API_KEY="+secret)
	if _, err := a.RunWorker(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"stdout.jsonl": "\xff[redacted]\x00\r\n[redacted]\n", "stderr.log": "\xfe[redacted]\r"} {
		files, err := filepath.Glob(filepath.Join(req.RuntimeDir, "worker-*", name))
		if err != nil || len(files) != 1 {
			t.Fatalf("expected one file %s, got %v: %v", name, files, err)
		}
		got, err := os.ReadFile(files[0])
		if err != nil || string(got) != want {
			t.Fatalf("%s: unexpected redacted bytes %q, err %v", name, got, err)
		}
	}
}

func TestPiEmbeddedPathGuard(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node is required to execute the embedded Pi extension")
	}
	dir := t.TempDir()
	guard, err := asset(dir, "pi-path-guard.mjs")
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, ".ato", ".codex", "repo")
	if err = os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(root, "source.go"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	const check = `
import assert from 'node:assert/strict';
import path from 'node:path';
import {pathToFileURL} from 'node:url';
const [guard, root] = process.argv.slice(1);
const {allowed} = await import(pathToFileURL(guard));
for (const name of ['source.go',path.join(root,'source.go')]) assert.ok(allowed(root,name,'read',true),name);
assert.equal(allowed(root,'source.go','write',true),false);
for (const name of ['.git/config','../outside','nested/.Claude','nested/.GEMINI','nested/.Mcp.Json','nested/.ENV.Production','nested/.EnvRc']) {
  assert.equal(allowed(root,path.resolve(root,name),'read',false),false,name);
  assert.equal(allowed(root,name,'write',false),false,name);
}`
	cmd := exec.CommandContext(t.Context(), node, "--input-type=module", "-e", check, guard, root)
	cmd.Dir = dir
	cmd.Env = []string{"HOME=" + dir}
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("embedded guard: %v\n%s", err, output)
	}
}
