package integrationtests

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/platformprobe"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/verification"
)

func TestHostCheckCapabilityPlacement(t *testing.T) {
	for _, mode := range []string{"success", "denied", "wrong-instance", "wrong-digest", "changed-candidate", "lost-start", "stopped-before-receipt", "chunked", "startup"} {
		t.Run("cluster "+mode, func(t *testing.T) { testClusterHostCheckPlacement(t, mode) })
	}
	if os.Getenv("ATO_INTEGRATION_GIT") == "1" {
		t.Run("DAG retains and resumes the original member", testDAGHostCheckPlacement)
	}
	for _, tc := range []struct {
		name        string
		hostDenied  bool
		businessBad bool
		missingTool bool
		stop        bool
	}{
		{name: "sandbox denied and authorized host succeeds"},
		{name: "host probe mismatch", hostDenied: true},
		{name: "failed business assertion", businessBad: true},
		{name: "host launch rejected", missingTool: true},
		{name: "stopped during host check", stop: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLocal(t)
			f.process.children = platform.Inspector{}
			git := fixtureGit(t, f)
			must(t, os.Mkdir(f.repo.Root, 0700))
			git(f.repo.Root, "init", "--object-format=sha1")
			git(f.repo.Root, "commit", "--allow-empty", "-m", "fixture base")
			base := string(git(f.repo.Root, "rev-parse", "HEAD"))
			codec := contract.Codec{Exec: platform.Executor{}}
			repo := &gitops.Repository{WorktreesDir: filepath.Join(f.root, "worktrees"),
				FrozenSpec: func(ctx context.Context, b ports.TaskBinding) (ports.FrozenSpec, error) {
					row, err := f.store.Task(ctx, b.ID)
					return row.Spec, err
				},
			}
			helper, err := os.Executable()
			must(t, err)
			listener := []string{helper, "-test.run=^TestFixtureHostSocketProcess$", "--", "socket"}
			if tc.stop {
				listener = []string{"/bin/sleep", "60"}
			}
			if tc.missingTool {
				listener[0] = "ato-synthetic-missing-host-check-binary"
			}
			spec, err := contract.Encode(map[string]any{
				"schema_version": 1, "repo": f.repo.Alias, "base_ref": base,
				"worker_contract": map[string]any{
					"objective": "prepare synthetic candidate", "scope": "isolated checkout", "authorization": "fixture commands",
					"max_attempts": 1,
					"acceptance": []map[string]any{
						{"id": "offline", "kind": "command", "description": "offline source exists", "checks": [][]string{{"/bin/sh", "-c", "test -f fixture.txt"}}},
						{"id": "listen", "kind": "command", "description": "business assertion using loopback", "requires_loopback": true,
							"checks": [][]string{listener, {"/usr/bin/true"}}},
					},
				},
			})
			must(t, err)
			var launches []ports.RunPreparation
			launcher := launchFunc{launch: func(_ context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
				launches = append(launches, p)
				return ports.LaunchReceipt{State: ports.EffectApplied}, nil
			}}
			f.app.Codec, f.app.ResolveRepository, f.app.Worktrees, f.app.Products, f.app.Launcher = codec, codec.ResolveRepository, repo, repo, launcher
			caller := ports.Caller{Authority: ports.LocalAuthority, Origin: ports.OriginCLI, Principal: "@local"}
			start, err := f.app.Submit(f.ctx, caller, ports.SubmitRequest{SpecSource: ports.SpecSource{RepoAlias: f.repo.Alias, RawSpec: spec}})
			must(t, err)
			if start.RunID == nil || len(launches) != 1 {
				t.Fatalf("missing original launch: %+v", start)
			}
			var invoked []string
			started := make(chan struct{})
			checks := verification.Checks{Tx: f.store, Tasks: f.store, Products: repo, Handoffs: f.store,
				Exec: fixtureExec(func(ctx context.Context, q ports.ExecRequest, hooks ports.ExecHooks) (ports.ProcessResult, error) {
					if q.Role != ports.ProcessCheck || !q.NewSession || hooks.Stop == nil {
						t.Fatalf("invalid check invocation: %+v", q)
					}
					invoked = append(invoked, q.Argv[0])
					if tc.stop {
						hooks.Dispatched = func(ports.ProcessIdentity) { close(started) }
					}
					return (platform.Executor{}).Run(ctx, q, hooks)
				}),
			}
			workers := 0
			worker := workflowFixtureWorker(func(ctx context.Context, q ports.WorkerRequest) (ports.WorkerResult, error) {
				workers++
				switch workers {
				case 1:
					if len(invoked) != 0 || !strings.Contains(q.Prompt, "Continue offline implementation") || q.LoopbackProbeCommand == "" {
						t.Fatal("worker missing sandbox capability probe or launched after host acceptance")
					}
					must(t, q.Hooks.WorkerLoopbackProbe(ctx, ports.ObservationUnavailable))
					body := "ready"
					if tc.businessBad {
						body = "wrong"
					}
					must(t, os.WriteFile(filepath.Join(q.Worktree, "fixture.txt"), []byte(body), 0600))
				case 2:
					if !strings.Contains(q.Prompt, "Independent host check receipt") || !strings.Contains(q.Prompt, "receipt_sha256") {
						t.Fatal("continuation did not receive the independent receipt")
					}
				default:
					t.Fatal("unexpected extra worker execution")
				}
				return ports.WorkerResult{Status: ports.WorkerCompleted, Reported: true}, nil
			})
			hosts := 0
			executor := runtime.NewExecutor(
				runtime.TaskRuntimeDependencies{Rows: f.store, Runs: f.store, Material: f.store, Control: f.store, HostCheckHandoffs: f.store},
				runtime.NewVerificationDeliveryDependencies(f.store, f.store, repo, repo, nil, checks, nil),
				runtime.HostExecutionDependencies{
					Inspector: f.process, Locks: platform.Locks{}, Codec: codec,
					HostCheckLauncher: launcher, HostCheckProbeCommand: "ato system check-worker-test-env loopback",
					StateRoot: f.root, RuntimeRoot: filepath.Join(f.root, "runtime"),
					Workers: map[ports.ProviderKind]ports.WorkerAdapter{ports.ProviderCodex: worker},
					HostCheckSites: func(_ context.Context, task ports.TaskBinding, node ports.NodeBinding) ([]ports.HostCheckSite, error) {
						if task.ID != start.Task.ID || node.Instance != "synthetic" {
							t.Fatalf("unexpected placement: %+v %+v", task, node)
						}
						return []ports.HostCheckSite{verification.LocalCheckSite{Checks: checks,
							Identity: ports.HostCheckIdentity{Principal: "checker", Role: ports.ProcessCheck, Node: node},
							Probe: func(ctx context.Context, kind string) error {
								hosts++
								if tc.hostDenied && hosts <= 2 {
									return errors.New("fixture host prohibits bind")
								}
								return platformprobe.CheckSocket(ctx, kind)
							}}}, nil
					},
				},
			)
			f.app.Executor = executor
			if tc.stop {
				done := make(chan error, 1)
				go func() { done <- executor.Execute(f.ctx, launches[0]) }()
				select {
				case <-started:
				case err := <-done:
					t.Fatalf("host check did not start: %v", err)
				case <-time.After(20 * time.Second):
					t.Fatal("host process did not dispatch")
				}
				_, err := f.store.RequestStop(f.ctx, ports.StopRequest{TaskID: start.Task.ID, ExpectedRun: start.RunID})
				must(t, err)
				select {
				case err := <-done:
					must(t, err)
				case <-time.After(5 * time.Second):
					t.Fatal("stopped host process was not reaped")
				}
				run, err := f.store.Run(f.ctx, *start.RunID)
				must(t, err)
				h, err := f.store.ReadHostCheckHandoff(f.ctx, ports.HostCheckHandoffRef{Task: start.Task.ID})
				must(t, err)
				if run.Child != nil || h.State != ports.HostHandoffInactive || h.Receipt != nil || len(invoked) != 1 || len(launches) != 1 {
					t.Fatalf("STOP lost its cleanup fence: run=%+v handoff=%+v checks=%v", run, h, invoked)
				}
				return
			}
			must(t, executor.Execute(f.ctx, launches[0]))
			h, err := f.store.ReadHostCheckHandoff(f.ctx, ports.HostCheckHandoffRef{Task: start.Task.ID})
			must(t, err)
			if h.Plan == nil || h.Plan.WorkerProbe.State != ports.ObservationUnavailable || h.Plan.WorkerProbe.At.IsZero() ||
				h.Plan.Candidate.SourceSHA == "" || len(h.Plan.Commands) != 2 || h.Plan.Commands[0].Criterion != "listen" || hosts != 1 || workers != 1 {
				t.Fatalf("wrong work split: %+v, hosts=%d workers=%d", h, hosts, workers)
			}
			if tc.hostDenied {
				if h.State != ports.HostHandoffPending || h.Receipt != nil || len(invoked) != 0 || len(launches) != 1 {
					t.Fatalf("probe mismatch led to dispatch: %+v; %v", h, invoked)
				}
				_, err := f.app.Resume(f.ctx, caller, ports.ResumeRequest{Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: start.Task.ID}}})
				requireCode(t, err, ports.ErrHostCheckHandoffPending)
				target := ports.TaskTarget{TaskID: start.Task.ID}
				status, err := f.queries.Status(f.ctx, caller, ports.StatusRequest{Target: target})
				must(t, err)
				if status.Execution.HostCheck == nil || status.Execution.HostCheck.Missing != "host_loopback_probe" {
					t.Fatalf("missing probe not visible in status: %+v", status.Execution.HostCheck)
				}
				_, err = f.app.RetryHostCheck(f.ctx, caller, target)
				requireCode(t, err, ports.ErrHostCheckHandoffPending)
				retry, err := f.app.RetryHostCheck(f.ctx, caller, target)
				must(t, err)
				h, err = f.store.ReadHostCheckHandoff(f.ctx, ports.HostCheckHandoffRef{Task: start.Task.ID})
				must(t, err)
				if retry.RunID == nil || len(launches) != 2 || *retry.RunID != launches[1].RunID || hosts != 3 {
					t.Fatalf("retry did not advance the original task: %+v", retry)
				}
			}
			want := ports.HostCheckPassed
			if tc.businessBad || tc.missingTool {
				want = ports.HostCheckFailed
			}
			if h.State != ports.HostHandoffContinued || h.Receipt == nil || h.Input == nil || len(launches) != 2 ||
				launches[1].Task.ID != start.Task.ID || launches[1].RunID == launches[0].RunID {
				t.Fatalf("receipt did not return to original task: %+v", h)
			}
			results := h.Receipt.Report.Commands
			commandsRun := 1
			if want == ports.HostCheckPassed {
				commandsRun = 2
			}
			if len(h.Leases) != 1 || h.Leases[0].Claim.Probe.State != ports.ObservationWitnessed ||
				results[0].Result != want || len(invoked) != commandsRun {
				t.Fatalf("unexpected host evidence: %+v, argv=%v", results, invoked)
			}
			if tc.missingTool {
				if results[0].Code != ports.ErrCheckToolMissing || len(results[0].Assertions) != 0 {
					t.Fatalf("startup failure reported as business evidence: %+v", results[0])
				}
			} else if len(results[0].Assertions) != 1 || results[0].Assertions[0].Result != want {
				t.Fatalf("missing business result: %+v", results[0])
			}
			if want == ports.HostCheckFailed && results[1].Result != ports.HostCheckSkipped {
				t.Fatal("later argv was issued after the criterion failed")
			}
			must(t, executor.Execute(f.ctx, launches[1]))
			row, err := f.store.Task(f.ctx, start.Task.ID)
			must(t, err)
			if workers != 2 || invoked[len(invoked)-1] != "/bin/sh" {
				t.Fatalf("continuation duplicated delegated commands or lost offline verification: argv=%v", invoked)
			}
			if want == ports.HostCheckPassed && row.Summary.State != "completed" ||
				want == ports.HostCheckFailed && row.Summary.State != "blocked" {
				t.Fatalf("unexpected final state: %+v", row.Summary)
			}
		})
	}
}

func TestFixtureHostSocketProcess(t *testing.T) {
	if len(os.Args) < 2 || os.Args[len(os.Args)-1] != "socket" {
		return
	}
	must(t, platformprobe.CheckSocket(t.Context(), "loopback"))
	data, err := os.ReadFile("fixture.txt")
	must(t, err)
	if string(data) != "ready" {
		t.Fatal("business assertion: candidate must be ready")
	}
	fmt.Println("business assertion passed")
}

func testDAGHostCheckPlacement(t *testing.T) {
	g := newGitWorkflowFixture(t, []workflowNode{{name: "member", loopback: true}}, false)
	g.process.children = platform.Inspector{}
	checks := g.executor.Checks.(verification.Checks)
	checks.Handoffs, checks.Exec = g.store, platform.Executor{}
	*fixtureExecutorFields(g.executor).Checks, *fixtureExecutorFields(g.executor).HostCheckHandoffs = checks, g.store
	*fixtureExecutorFields(g.executor).HostCheckSites = func(_ context.Context, _ ports.TaskBinding, node ports.NodeBinding) ([]ports.HostCheckSite, error) {
		return []ports.HostCheckSite{verification.LocalCheckSite{Checks: checks,
			Identity: ports.HostCheckIdentity{Principal: "ato-check", Role: ports.ProcessCheck, Node: node}}}, nil
	}
	g.tick(t)
	first := g.launch(t, "member")
	g.finish(t, "member")
	h, err := g.store.ReadHostCheckHandoff(g.ctx, ports.HostCheckHandoffRef{Task: first.Task.ID})
	must(t, err)
	if h.Receipt == nil || h.Input != nil || len(g.launches) != 1 {
		t.Fatalf("member resumed outside the DAG authority: %+v", h)
	}
	parent := g.tick(t)
	next := g.launch(t, "member")
	if next.Task.ID != first.Task.ID || next.RunID == first.RunID || next.Kind != ports.RunResume || len(g.launches) != 2 {
		t.Fatalf("DAG did not resume the same member: %+v", parent.Children)
	}
	inputs, err := g.authority.ReadParentInputs(g.ctx, next.Task)
	must(t, err)
	h, err = g.store.ReadHostCheckHandoff(g.ctx, ports.HostCheckHandoffRef{Task: next.Task.ID})
	must(t, err)
	if len(inputs) != 1 || h.Input == nil || inputs[0].ID != h.Input.InputID || h.Continuation == nil || h.Continuation.Run != next.RunID {
		t.Fatalf("DAG and member input differ: %+v", h)
	}
	g.finish(t, "member")
	parent = g.tick(t)
	if parent.Children[0].State != "passed" || parent.Children[0].Artifact == nil {
		t.Fatalf("DAG did not accept the resumed member: %+v", parent.Children)
	}
}
