package integrationtests

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/provider"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

type providerMigrationSandbox struct {
	ports.Sandbox
	run func(ports.SandboxRequest, ports.ExecRequest, ports.ExecHooks) (ports.ProcessResult, error)
}

func (s providerMigrationSandbox) Run(_ context.Context, q ports.SandboxRequest, cmd ports.ExecRequest, hooks ports.ExecHooks) (ports.ProcessResult, error) {
	return s.run(q, cmd, hooks)
}

func cursorWorkerSpec(worker map[string]any) {
	worker["agent"] = map[string]any{"kind": "cursor"}
}

func TestProviderMigrationCursorTaskOutcomes(t *testing.T) {
	for _, mode := range []string{"answer", "malformed", "nonzero", "auth", "quota", "missing", "mismatch"} {
		t.Run(mode, func(t *testing.T) {
			r := newReviewRegression(t, nil, nil, cursorWorkerSpec)
			binary := filepath.Join(r.root, "cursor-agent")
			if mode != "missing" {
				help := "Start the Cursor Agent\n--print --output-format stream-json --workspace --sandbox --mode --trust --force"
				target := binary
				if mode == "mismatch" {
					help = "Grok Build TUI"
					target = filepath.Join(r.root, "agent-host")
					must(t, os.Symlink(target, binary))
				}
				must(t, os.WriteFile(target, []byte("#!/bin/sh\nprintf '%s\\n' '"+help+"'\n"), 0700))
			}
			executor := platform.Executor{}
			r.process.children = platform.Inspector{}
			*fixtureExecutorFields(r.engine).Inspector = r.process
			r.app.Worktrees = r.engine.Worktrees
			r.app.Launcher = launchFunc{launch: func(ctx context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
				return ports.LaunchReceipt{State: ports.EffectApplied}, r.engine.Execute(ctx, p)
			}}
			calls, checks := 0, 0
			r.onCheck = func(ports.ExecRequest) int { checks++; return 0 }
			fixtureExecutorFields(r.engine).Workers[ports.ProviderCursor] = provider.Adapter{Exec: executor, Config: provider.Config{
				Env:         []string{"CODEX_THREAD_ID=ambient-thread", "ANTIGRAVITY_CONVERSATION_ID=ambient-conversation"},
				Executables: map[ports.ProviderKind]string{ports.ProviderCursor: binary},
			}, Sandbox: providerMigrationSandbox{run: func(q ports.SandboxRequest, cmd ports.ExecRequest, hooks ports.ExecHooks) (ports.ProcessResult, error) {
				calls++
				if q.Provider != ports.ProviderCursor || q.Role != ports.ProcessWorker || q.Policy.Mode != ports.SandboxWorkspaceWrite ||
					!slices.Contains(cmd.Argv, "--force") || strings.Contains(strings.Join(cmd.Env, " "), "ambient-") || strings.Contains(string(cmd.Stdin), "Worker failed:") {
					t.Fatalf("unexpected Cursor launch: q=%+v cmd=%+v", q, cmd)
				}
				result, diagnostic, exit := `{"status":"completed","summary":"done","blocker":"","next_step":""}`, "", "0"
				switch mode {
				case "answer":
					if calls == 1 {
						result = `{"status":"needs_input","summary":"Use tabs or spaces?","blocker":"Style choice","next_step":""}`
					}
				case "malformed":
					result = "{broken"
				case "nonzero":
					exit = "7"
				case "auth":
					diagnostic, exit = "Not logged in", "1"
				case "quota":
					diagnostic, exit = "Quota exhausted", "1"
				}
				script := `cat > "$1"; printf '%s\n' "$2"; printf '%s' "$3" >&2; exit "$4"`
				if mode == "answer" && calls == 2 {
					if !strings.Contains(string(cmd.Stdin), "Use 4 spaces") {
						t.Fatalf("resumed prompt lost the answer: %s", cmd.Stdin)
					}
					script = `printf 'Use 4 spaces' > answer.txt; ` + script
				}
				cmd.Argv = []string{"/bin/sh", "-c", script, "fixture", filepath.Join(r.root, "cursor-prompt-"+exit), result, diagnostic, exit}
				return executor.Run(r.ctx, cmd, hooks)
			}}}
			expected := map[string]ports.ErrorCode{"malformed": ports.ErrExecutionUnknown, "nonzero": ports.ErrExecutionUnknown, "auth": "AUTH_BLOCKED",
				"quota": ports.ErrExecutionUnknown, "missing": "EXECUTABLE_UNAVAILABLE", "mismatch": ports.ErrProviderExecutableMismatch}
			if mode != "answer" {
				r.run(t, "blocked", expected[mode])
				if mode == "mismatch" {
					status := r.gw.Call(r.ctx, auth.LocalCaller(), ports.OpStatus, map[string]any{"task_id": string(taskOne)})
					requireReply(t, status, "")
					doc := decode[struct {
						Reason   ports.ErrorCode `json:"reason"`
						NextStep string          `json:"next_step"`
					}](t, status.Data)
					if doc.Reason != ports.ErrProviderExecutableMismatch || !strings.Contains(doc.NextStep, "ATO_CURSOR_BIN") {
						t.Fatalf("missing actionable status: %+v", doc)
					}
				}
				want := 1
				if mode == "missing" || mode == "mismatch" {
					want = 0
				}
				row, err := r.store.Run(r.ctx, r.prep.RunID)
				must(t, err)
				if calls != want || checks != 0 || row.Child != nil {
					t.Fatalf("launch=%d checks=%d child=%+v", calls, checks, row.Child)
				}
				if mode == "malformed" || mode == "nonzero" || mode == "quota" {
					_, err = r.app.Resume(r.ctx, auth.LocalCaller(), ports.ResumeRequest{Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: taskOne}}})
					requireCode(t, err, ports.ErrExecutionUnknown)
					if calls != 1 {
						t.Fatal("uncertain launch was replayed")
					}
				}
				return
			}
			must(t, r.engine.Execute(r.ctx, r.prep))
			row, err := r.store.Task(r.ctx, taskOne)
			must(t, err)
			if row.Summary.State != "waiting_input" || calls != 1 || checks != 0 {
				t.Fatalf("question outcome: %+v calls=%d checks=%d", row.Summary, calls, checks)
			}
			open := "open"
			requireReply(t, r.gw.Call(r.ctx, auth.LocalCaller(), ports.OpInbox, map[string]any{"task_id": string(taskOne)}), "")
			questions, err := r.store.Questions(r.ctx, pointer(taskOne), &open)
			must(t, err)
			if len(questions) != 1 || questions[0].Text != "Use tabs or spaces?" {
				t.Fatalf("wrong inbox question: %+v", questions)
			}
			mutation := ports.Mutation{Target: ports.TaskTarget{TaskID: taskOne}}
			_, err = r.app.Resume(r.ctx, auth.LocalCaller(), ports.ResumeRequest{Mutation: mutation})
			requireCode(t, err, ports.ErrNotResumable)
			_, err = r.app.Answer(r.ctx, auth.LocalCaller(), ports.AnswerRequest{Mutation: mutation, QuestionID: questions[0].ID, Answer: "Use 4 spaces"})
			must(t, err)
			receipt, err := r.app.Resume(r.ctx, auth.LocalCaller(), ports.ResumeRequest{Mutation: mutation})
			must(t, err)
			done, err := r.store.Task(r.ctx, taskOne)
			must(t, err)
			content, err := os.ReadFile(filepath.Join(done.Worktree.Path, "answer.txt"))
			must(t, err)
			if receipt.RunID == nil || done.Summary.State != "completed" || string(content) != "Use 4 spaces" || calls != 2 || checks != 1 {
				t.Fatalf("answer resume: %+v launches=%d checks=%d worktree=%q", done.Summary, calls, checks, content)
			}
		})
	}
}

func TestProviderMigrationGuestPrompt(t *testing.T) {
	for _, test := range []struct {
		name          string
		configured    bool
		mode          string
		offline, want bool
	}{
		{"workspace", true, "workspace-write", false, true},
		{"offline", true, "workspace-write", true, false}, {"read_only", true, "read-only", false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := newReviewRegression(t, nil, nil, func(worker map[string]any) {
				worker["sandbox"] = test.mode
				if test.offline {
					worker["permissions"] = map[string]any{"network_access": false}
				}
			})
			*fixtureExecutorFields(r.engine).GuestTestConfigured = test.configured
			r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
				if strings.Contains(req.Prompt, "ato guest-test -- COMMAND") != test.want || string(req.Sandbox.Mode) != test.mode ||
					(req.Sandbox.NetworkAccess != nil && !*req.Sandbox.NetworkAccess) != test.offline || contract.SHA256([]byte(req.Prompt)) != req.Dispatch.PromptSHA {
					t.Fatalf("wrong guest guidance or frozen policy: %+v", req)
				}
				return ports.WorkerResult{Reported: true, Status: ports.WorkerBlocked}
			}
			r.run(t, "blocked", "WORKER_BLOCKED")
		})
	}
}

func TestProviderMigrationWorkerAndReviewerSpec(t *testing.T) {
	r := newReviewRegression(t, nil, nil)
	codec := contract.Codec{Exec: platform.Executor{}, ATOHome: os.Getenv("ATO_HOME")}
	base := r.prep.Frozen.Base
	work := map[string]any{"objective": "fixture", "scope": "fixture", "authorization": "fixture", "acceptance": []map[string]string{
		{"id": "review", "kind": "manual", "description": "inspect fixture"},
	}}
	spec := map[string]any{"schema_version": 1, "repo": r.repo.Alias, "base_ref": base, "worker_contract": work}
	normalize := func() (ports.FrozenSpec, error) {
		raw, err := contract.Encode(spec)
		must(t, err)
		return codec.NormalizeTask(r.ctx, ports.SpecNormalization{Repository: r.repo, Source: ports.SpecSource{RepoAlias: r.repo.Alias, RawSpec: raw}})
	}
	for _, model := range []string{"auto", "vendor/model:tag", strings.Repeat("a", 256), "model[context=1m]"} {
		work["agent"] = map[string]any{"kind": "cursor", "model": model}
		res, err := normalize()
		must(t, err)
		got := contract.EffectiveWorker(res.Contract)
		if got.Kind != ports.ProviderCursor || got.Model == nil || *got.Model != model {
			t.Fatalf("wrong model: %+v", got)
		}
	}
	for _, model := range []string{"-model", "model fast", "model\tfast", "model\n", "model\x00", `model"`, "model'", "model;id", "model$(id)", "model" + string(rune(96)) + "id" + string(rune(96)),
		"model[]", "model[x=]", "model[x=1,]", "model[x=1]tail", "model[x=[1]]", strings.Repeat("a", 257)} {
		work["agent"] = map[string]any{"kind": "cursor", "model": model}
		_, err := normalize()
		requireCode(t, err, ports.ErrInvalidSpec)
	}
	for _, kind := range []string{"cursor", "dsh"} {
		work["agent"] = map[string]any{"kind": kind}
		res, err := normalize()
		must(t, err)
		if string(contract.EffectiveWorker(res.Contract).Kind) != kind {
			t.Fatalf("lost worker kind: %s", kind)
		}
	}
	ops, err := contract.Operations(false, false)
	must(t, err)
	i := slices.IndexFunc(ops, func(op contract.OperationDescription) bool { return op.Operation == ports.OpSubmit })
	if i < 0 {
		t.Fatal("submission schema missing")
	}
	schema := decode[map[string]any](t, ops[i].Schema)
	props := schema["properties"].(map[string]any)["spec"].(map[string]any)["properties"].(map[string]any)["worker_contract"].(map[string]any)["properties"].(map[string]any)
	agent := props["agent"].(map[string]any)["properties"].(map[string]any)["kind"].(map[string]any)
	if kinds := agent["enum"].([]any); !slices.Contains(kinds, any("cursor")) || !slices.Contains(kinds, any("dsh")) {
		t.Fatalf("worker schema: %+v", agent)
	}
	work["agent"] = map[string]any{"kind": "codex_acpx"}
	_, err = normalize()
	requireCode(t, err, ports.ErrInvalidSpec)
	work["agent"] = map[string]any{"kind": "codex"}
	spec["reviewer"] = map[string]any{"agent": map[string]any{"kind": "codex_acpx"}, "session_mode": "require_resume"}
	_, err = normalize()
	requireCode(t, err, ports.ErrInvalidSpec)
	spec["reviewer"] = map[string]any{"agent": map[string]any{"kind": "cursor"}}
	_, err = normalize()
	requireCode(t, err, ports.ErrInvalidSpec)
	t.Setenv("ATO_SUBMISSION_KIND", "cursor")
	t.Setenv("CODEX_THREAD_ID", session)
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "ambient")
	origin, err := host.SubmissionOrigin(r.ctx, auth.LocalCaller())
	must(t, err)
	if origin.Kind != "cursor" || origin.SessionID != nil {
		t.Fatalf("Cursor inherited a native session: %+v", origin)
	}
}

func TestProviderMigrationMixedPlacement(t *testing.T) {
	r := newReviewRegression(t, nil, nil)
	criteria := []map[string]string{{"id": "inspect", "kind": "manual", "description": "inspect fixture"}}
	worker := func(kind string) map[string]any {
		return map[string]any{"agent": map[string]any{"kind": kind}, "objective": "fixture", "scope": "fixture", "authorization": "fixture", "acceptance": criteria}
	}
	children := []map[string]any{
		{"child_key": "first", "depends_on": []string{}, "execution_node_id": "alpha", "worker_contract": worker("dsh")},
		{"child_key": "second", "depends_on": []string{}, "execution_node_id": "beta", "worker_contract": worker("codex")},
	}
	spec := map[string]any{"schema_version": 1, "repo": r.repo.Alias, "base_ref": r.prep.Frozen.Base, "integration_node_id": "alpha", "final_node_id": "beta",
		"worker_contract": worker("codex"), "children": children, "max_parallel": 2}
	for _, site := range []ports.NodeID{"alpha", "beta"} {
		t.Run(string(site), func(t *testing.T) {
			var applications []ports.ProviderKind
			node := cluster.Node{Binding: ports.NodeBinding{Node: site, Instance: "synthetic-instance", Cluster: "synthetic-cluster"},
				Repositories: map[ports.RepoAlias]ports.Repository{r.repo.Alias: r.repo},
				Codec:        contract.Codec{Exec: platform.Executor{}, ATOHome: os.Getenv("ATO_HOME")},
			}
			node.Observation = func(context.Context) (ports.NodeObservation, error) {
				return ports.NodeObservation{Binding: node.Binding, Ready: true, Runtime: &ports.RuntimeInstance{
					Declaration: ports.RuntimeDeclaration{Policy: ports.ObserverOnly},
				}}, nil
			}
			available := ports.ProviderCodex
			if site == "alpha" {
				available = ports.ProviderDSH
			}
			node.ValidatePlacement = func(_ context.Context, spec ports.FrozenSpec, verificationOnly bool) error {
				if verificationOnly {
					return nil
				}
				kind := contract.EffectiveWorker(spec.Contract).Kind
				applications = append(applications, kind)
				if kind != available {
					return contract.Error(ports.ErrUnsupportedCapability, nil)
				}
				return nil
			}
			source := func() ports.SpecSource {
				data, err := contract.Encode(spec)
				must(t, err)
				return ports.SpecSource{RepoAlias: r.repo.Alias, RawSpec: data}
			}
			got, err := node.ValidateParent(r.ctx, node.Binding, source())
			must(t, err)
			if len(got.Definition.Children) != 2 || !slices.Equal(applications, []ports.ProviderKind{available}) {
				t.Fatalf("site %s validated wrong worker(s): %v, %+v", site, applications, got.Definition.Children)
			}
			available = ports.ProviderPi
			_, err = node.ValidateParent(r.ctx, node.Binding, source())
			requireCode(t, err, ports.ErrUnsupportedCapability)
		})
	}
}
