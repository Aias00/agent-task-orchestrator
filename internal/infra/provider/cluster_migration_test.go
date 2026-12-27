package provider

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"golang.org/x/sys/unix"
)

type clusterReviewSandbox struct {
	ports.Sandbox
	run func(ports.ExecRequest) (ports.ProcessResult, error)
}

func (s clusterReviewSandbox) Run(_ context.Context, _ ports.SandboxRequest, cmd ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
	return s.run(cmd)
}

func TestClusterAGYPromptLimitBeforeAndDuringLaunch(t *testing.T) {
	a, _ := batchAdapter(t, ports.ProviderAGY, "", "", 0)
	calls := 0
	a.Sandbox = clusterReviewSandbox{run: func(ports.ExecRequest) (ports.ProcessResult, error) {
		calls++
		return ports.ProcessResult{Cleanup: ports.ProcessExited}, &os.PathError{Op: "exec", Path: "fixture", Err: unix.E2BIG}
	}}
	req := ports.ReviewRequest{Agent: ports.AgentSelection{Kind: ports.ProviderAGY}, SessionMode: "fresh_only",
		Worktree: t.TempDir(), RuntimeDir: filepath.Join(t.TempDir(), "runtime"), Prompt: strings.Repeat("é", 65536)}
	for i, prompt := range []string{req.Prompt, "synthetic prompt"} {
		req.Prompt = prompt
		res, err := a.RunReview(t.Context(), req)
		if err != nil || res.OK || res.Code != "REVIEW_PROMPT_TOO_LARGE" || calls != i {
			t.Fatalf("prompt %d: %+v, %v, %d launches", i, res, err, calls)
		}
	}
}

func TestClusterReviewEnvironmentAndWorkerDiagnostics(t *testing.T) {
	origin := []string{"CODEX_THREAD_ID", "ANTIGRAVITY_CONVERSATION_ID", "ATO_SUBMISSION_KIND", "ATO_ACTOR_FILE", "CLAUDE_CODE_SESSION_ID"}
	var env []string
	for _, key := range origin {
		env = append(env, key+"=synthetic-origin")
	}
	assertEnv := func(cmd ports.ExecRequest) {
		t.Helper()
		for _, key := range origin {
			if platform.EnvValue(cmd.Env, key) != "" {
				t.Errorf("provider inherited origin %s", key)
			}
		}
		if platform.EnvValue(cmd.Env, "LANG") != "C" {
			t.Error("provider lost LANG")
		}
	}
	env = append(env, "LANG=C")
	for _, member := range []*string{nil, new(string)} {
		if member != nil {
			*member = "synthetic-member"
		}
		a, s := batchAdapter(t, ports.ProviderAGY, "", "", 1)
		a.Config.Env = append(a.Config.Env, env...)
		req := ports.ReviewRequest{Agent: ports.AgentSelection{Kind: ports.ProviderAGY}, SessionMode: "fresh_only",
			Binding: ports.ReviewerRequestBinding{MemberID: member}, Worktree: t.TempDir(), RuntimeDir: filepath.Join(t.TempDir(), "runtime"), Prompt: "test"}
		if _, err := a.RunReview(t.Context(), req); err != nil || len(s.commands) != 1 {
			t.Fatalf("review launch = %v, %d", err, len(s.commands))
		}
		assertEnv(s.commands[0])
	}

	const secret = `fixture-token-"quoted"`
	forms := []string{`fixture-token-\"quoted\"`, "ghp_1234567890abcdef1234567890abcdef", "sk-1234567890abcdef1234",
		"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0In0.syntheticSignature"}
	for _, form := range forms {
		if !containsSecret([]byte(form), []string{secret}) {
			t.Errorf("credential form was not recognized")
		}
	}
	diagnostic := strings.Join(forms, " ") + " failure"
	for _, kind := range []ports.ProviderKind{ports.ProviderCodex, ports.ProviderClaude, ports.ProviderPi} {
		t.Run(string(kind), func(t *testing.T) {
			a, s := batchAdapter(t, kind, "", diagnostic, 1)
			a.Config.Env = append(a.Config.Env, env...)
			a.Config.Env = append(a.Config.Env, "FIXTURE_API_KEY="+secret)
			a.Config.CodexHome = fixtureWorkerCodexHome(t)
			a.Exec = recordedExec{workerHelp: kind, run: func(_ context.Context, cmd ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
				s.commands = append(s.commands, cmd)
				return s.process, nil
			}}
			req := workerRequest(t, kind, ports.WorkerBatch)
			res, err := a.RunWorker(t.Context(), req)
			if err != nil || len(s.commands) != 1 || res.Blocker != string(processError) || !strings.Contains(res.Summary, "failed") {
				t.Fatalf("worker result = %+v, %v, %d launches", res, err, len(s.commands))
			}
			assertEnv(s.commands[0])
			stderr, err := filepath.Glob(filepath.Join(req.RuntimeDir, "*", "stderr.log"))
			if err != nil || len(stderr) != 1 {
				t.Fatalf("stderr witness: %v, %v", stderr, err)
			}
			data, err := os.ReadFile(stderr[0])
			if err != nil || strings.TrimSpace(string(data)) != strings.Repeat("[redacted] ", len(forms))+"failure" {
				t.Fatalf("redacted stderr witness: %q, %v", data, err)
			}
			a.Config.Executables[kind] = filepath.Join(t.TempDir(), "absent")
			res, err = a.RunWorker(t.Context(), req)
			if err != nil || res.Blocker != string(noExecutable) || len(s.commands) != 1 {
				t.Fatalf("missing worker = %+v, %v, %d launches", res, err, len(s.commands))
			}
		})
	}
}

func TestClusterWorkerDropsDatabaseCredentialsAndSession(t *testing.T) {
	keys := []string{"PGPASSWORD", "PGPASSFILE", "PGSSLKEY", "PGSSLCERT"}
	for _, tc := range []struct {
		name       string
		configured []string
	}{
		{"default", nil},
		{"configured", keys},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, s := batchAdapter(t, ports.ProviderPi, "", "", 1)
			a.Config.TransportCredentialNames = tc.configured
			a.Config.Env = append(a.Config.Env, "KEEP=fixture", "CLAUDE_CODE_SESSION_ID=synthetic-session")
			for _, key := range keys {
				value := "synthetic-" + key
				a.Config.Env = append(a.Config.Env, key+"="+value, "COPIED_"+key+"="+value)
			}
			_, err := a.RunWorker(t.Context(), workerRequest(t, ports.ProviderPi, ports.WorkerBatch))
			if err != nil || len(s.commands) != 1 {
				t.Fatalf("worker launch = %v, %d", err, len(s.commands))
			}
			got := s.commands[0].Env
			if !slices.Contains(got, "KEEP=fixture") {
				t.Fatal("ordinary environment entry lost")
			}
			for _, entry := range got {
				name, _, _ := strings.Cut(entry, "=")
				if name == "CLAUDE_CODE_SESSION_ID" || slices.Contains(keys, strings.TrimPrefix(name, "COPIED_")) {
					t.Errorf("worker inherited private environment variable %s", name)
				}
			}
		})
	}
}

func TestClusterACPXRejectionRetainsDispatchReceipt(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js required to execute the embedded ACPX bridge")
	}
	runtime, err := filepath.Abs("../../../testdata/compat/cluster/acpx-rejecting-runtime.mjs")
	if err != nil {
		t.Fatal(err)
	}
	for _, failed := range []string{"result", "output"} {
		t.Run(failed, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			dir := t.TempDir()
			bridge, err := asset(dir, "acpx_bridge.mjs")
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(ctx, node, bridge)
			in, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			out, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if cmd.ProcessState == nil {
					cancel()
					_ = cmd.Wait()
				}
			}()
			send := func(value map[string]any) {
				t.Helper()
				if err := json.NewEncoder(in).Encode(value); err != nil {
					t.Fatal(err)
				}
			}
			scanner := bufio.NewScanner(out)
			receive := func(kind string) map[string]any {
				t.Helper()
				var data map[string]any
				if !scanner.Scan() || json.Unmarshal(scanner.Bytes(), &data) != nil || data["type"] != kind {
					t.Fatalf("expected %s frame, got %s (%v, %v)", kind, scanner.Bytes(), scanner.Err(), ctx.Err())
				}
				return data
			}
			send(map[string]any{"type": "start", "cwd": dir, "runtime": runtime,
				"request_id": "fixture-request", "prompt": failed, "timeout_ms": 1000})
			for _, stage := range []string{"launch", "dispatch"} {
				receive(stage)
				send(map[string]any{"type": "ack", "for": stage, "ok": true})
			}
			r := receive("receipt")
			if r["delivery"] != "finished" || r["request_id"] != "fixture-request" || r["launch_id"] != "fixture-launch" {
				t.Fatal(fmt.Sprint(r))
			}
			receive("cleanup")
			if done := receive("done"); done["code"] != "ACPX_REVIEW_FAILED" {
				t.Fatalf("unexpected terminal frame: %v", done)
			}
			if err := cmd.Wait(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
