package provider

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type panelSandbox struct {
	ports.Sandbox
	run func(ports.SandboxRequest, ports.ExecRequest) (ports.ProcessResult, error)
}

func (s panelSandbox) Run(_ context.Context, policy ports.SandboxRequest, req ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
	return s.run(policy, req)
}

func TestPanelsNativeReviewSchemasAndSessionBinding(t *testing.T) {
	const verdict = `{"verdict":"approve","summary":"checked","findings":[],"checked_items":[],"residual_risks":[]}`
	const session = "native-fixture-session"
	for _, kind := range []ports.ProviderKind{ports.ProviderAGY, ports.ProviderCodex} {
		t.Run(string(kind), func(t *testing.T) {
			raw := verdict
			returnedSession := session
			req := ports.ReviewRequest{
				Agent: ports.AgentSelection{Kind: kind}, Binding: ports.ReviewerRequestBinding{MemberID: new("member-1"), Phase: ports.ReviewInitial},
				Worktree: t.TempDir(), Prompt: "frozen prompt", RuntimeDir: filepath.Join(t.TempDir(), "review"),
				SessionMode: "fresh_only",
			}
			exec := func(cmd ports.ExecRequest) (ports.ProcessResult, error) {
				if cmd.Directory != req.Worktree || cmd.Role != ports.ProcessReviewer || !cmd.NewSession {
					t.Fatalf("incorrect reviewer process: %+v", cmd)
				}
				for _, entry := range cmd.Env {
					if strings.HasPrefix(entry, "CODEX_THREAD_ID=") || strings.HasPrefix(entry, "ANTIGRAVITY_CONVERSATION_ID=") {
						t.Fatalf("parent conversation environment escaped: %s", entry)
					}
				}
				arg := func(flag string) string {
					i := slices.Index(cmd.Argv, flag)
					if i < 0 || i+1 >= len(cmd.Argv) {
						t.Fatalf("missing %s argument: %v", flag, cmd.Argv)
					}
					return cmd.Argv[i+1]
				}
				var stdout []byte
				flag, resume := "--json-schema", "--conversation"
				if kind == ports.ProviderCodex {
					flag, resume = "--output-schema", "resume"
					if !strings.Contains(strings.Join(cmd.Argv, " "), "read-only") || string(cmd.Stdin) != req.Prompt {
						t.Fatalf("incorrect Codex reviewer policy: %v", cmd.Argv)
					}
					if err := os.WriteFile(arg("-o"), []byte(raw), 0600); err != nil {
						t.Fatal(err)
					}
					stdout = jsonData(map[string]string{"type": "thread.started", "thread_id": returnedSession})
				} else {
					if !slices.Contains(cmd.Argv, "--disable-slash-commands") || arg("-p") != req.Prompt || len(cmd.Stdin) != 0 {
						t.Fatalf("incorrect AGY reviewer invocation: %v", cmd.Argv)
					}
					stdout = jsonData(map[string]any{"status": "SUCCESS", "conversation_id": returnedSession, "structured_output": json.RawMessage(raw)})
				}
				if req.ResumeSessionID == nil {
					if slices.Contains(cmd.Argv, resume) {
						t.Fatal("fresh review resumed a conversation")
					}
				} else if arg(resume) != *req.ResumeSessionID {
					t.Fatal("review resumed the wrong conversation")
				}
				schema, err := os.ReadFile(arg(flag))
				want, wantErr := contract.ReviewSchema(req.Binding.Phase == ports.ReviewResponse, false)
				var actualDoc, expectedDoc any
				if err != nil || wantErr != nil || json.Unmarshal(schema, &actualDoc) != nil || json.Unmarshal(want, &expectedDoc) != nil ||
					!reflect.DeepEqual(actualDoc, expectedDoc) {
					t.Fatalf("incorrect review schema: %s %v %v", schema, err, wantErr)
				}
				properties := actualDoc.(map[string]any)["properties"].(map[string]any)
				if _, response := properties["responses"]; response != (req.Binding.Phase == ports.ReviewResponse) {
					t.Fatalf("schema published wrong turn fields: %s", schema)
				}
				return ports.ProcessResult{ExitCode: new(0), Code: "OK", Cleanup: ports.ProcessExited, Stdout: stdout}, nil
			}
			a := Adapter{Config: Config{Env: []string{"CODEX_THREAD_ID=parent-codex", "ANTIGRAVITY_CONVERSATION_ID=parent-agy"},
				Executables: map[ports.ProviderKind]string{kind: fixtureExecutable(t)}},
				Exec: recordedExec{workerHelp: kind, run: func(_ context.Context, cmd ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
					if kind != ports.ProviderCodex {
						t.Fatal("AGY bypassed the outer sandbox")
					}
					return exec(cmd)
				}},
				Sandbox: panelSandbox{run: func(policy ports.SandboxRequest, cmd ports.ExecRequest) (ports.ProcessResult, error) {
					if kind != ports.ProviderAGY || policy.Policy.Mode != ports.SandboxReadOnly || policy.Worktree != req.Worktree ||
						policy.Role != ports.ProcessReviewer {
						t.Fatalf("incorrect outer sandbox: %+v", policy)
					}
					return exec(cmd)
				}},
			}
			call := func(code ports.ErrorCode) ports.ReviewResult {
				t.Helper()
				result, err := a.RunReview(t.Context(), req)
				if err != nil || result.Code != code || result.OK != (code == "OK") {
					t.Fatalf("review result %+v, %v, want %s", result, err, code)
				}
				return result
			}
			if result := call("OK"); result.Verdict.Summary != "checked" || *result.SessionID != session {
				t.Fatalf("wrong initial receipt: %+v", result)
			}
			req.SessionMode, req.ResumeSessionID, req.Binding.Phase = "resume_if_supported", new(session), ports.ReviewResponse
			req.RuntimeDir = filepath.Join(req.RuntimeDir, "response")
			raw = `{"responses":[{"finding_id":"F1","disposition":"agree","rationale":"verified"}],"verdict":` + verdict + "}"
			if result := call("OK"); len(result.Responses) != 1 || result.Responses[0].FindingID != "F1" {
				t.Fatalf("wrong response receipt: %+v", result)
			}
			raw = strings.Replace(raw, `"rationale":"verified"`, `"rationale":"verified","unknown":true`, 1)
			call("INVALID_PROTOCOL")
			returnedSession = "foreign-fixture-session"
			call("SESSION_MISMATCH")
		})
	}
}
