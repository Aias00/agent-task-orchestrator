package integrationtests

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func TestSingleControlLocalNode(t *testing.T) {

	root := isolated(t)
	home := filepath.Join(root, "home")
	must(t, os.Mkdir(home, 0700))
	t.Setenv("HOME", home)
	t.Setenv("ATO_HOME", "")
	t.Setenv("ATO_SOURCES_FILE", "")
	t.Setenv("ATO_TASK_SOURCES_FILE", "")
	t.Setenv("ATO_REPO_ROOT", "")
	t.Setenv("ATO_REPO_ALIAS", "")
	t.Setenv("ATO_INTEGRATION_GIT", "1")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	for _, role := range []string{"AUTHOR", "COMMITTER"} {
		t.Setenv("GIT_"+role+"_NAME", "Fixture")
		t.Setenv("GIT_"+role+"_EMAIL", "fixture@example.invalid")
	}
	worker := filepath.Join(root, "offline-worker")
	must(t, os.WriteFile(worker, []byte(syntheticCodex(workerOld)), 0700))
	t.Setenv("ATO_CODEX_BIN", worker)
	ctx, cancel := context.WithTimeout(t.Context(), 220*time.Second)
	defer cancel()
	repo := filepath.Join(root, "repo")
	must(t, os.Mkdir(repo, 0700))
	git := fixtureGit(t, &localFixture{ctx: ctx, root: root})
	git(repo, "init", "--object-format=sha1")
	must(t, os.WriteFile(filepath.Join(repo, "verify.sh"), []byte("test -s ready.txt\n"), 0644))
	git(repo, "add", "verify.sh")
	git(repo, "commit", "-m", "base")
	base := git(repo, "rev-parse", "HEAD")
	path := filepath.Join(root, "task.json")
	marker := filepath.Join(root, "checked")
	raw := fmt.Appendf(nil, `{"schema_version":1,"repo":"demo","base_ref":%q,
 "worker_contract":{"objective":"write ready.txt","scope":"fixture","authorization":"fixture only","max_attempts":1,
 "acceptance":[{"id":"ready","kind":"command","description":"host verifier","checks":[["/bin/sh","-ec","test -s ready.txt && echo verified >> \"$1\"","check",%q]]}]}}`, base, marker)
	must(t, os.WriteFile(path, raw, 0600))
	exe, err := os.Executable()
	must(t, err)
	bin := filepath.Join(root, "ato")
	must(t, os.WriteFile(bin, []byte("#!/bin/sh\nexec '"+strings.ReplaceAll(exe, "'", "'\\''")+"' -test.run='^TestEmbeddedCLIProcess$' -- \"$@\"\n"), 0700))
	t.Setenv("ATO_FIXTURE_EXECUTABLE", bin)
	must(t, os.WriteFile(filepath.Join(root, "release"), nil, 0600))
	startupSpec := filepath.Join(root, "startup.json")
	must(t, os.WriteFile(startupSpec, bytes.Replace(raw, []byte(marker), []byte(filepath.Join(root, "startup-checked")), 1), 0600))
	t.Run("legacy", func(t *testing.T) {
		fixture := isolated(t)
		legacyRepo := filepath.Join(fixture, "repo")
		git(fixture, "clone", "--local", repo, legacyRepo)
		l := host.LayoutFromEnv()
		_, err := host.Maintenance(t.Context(), l, "initialize", "local")
		must(t, err)
		_, err = host.InitializeDesktop(t.Context(), l)
		must(t, err)
		if l.Embedded() {
			t.Fatal("existing installation was rebound")
		}
		legacy, err := host.Bootstrap(t.Context())
		must(t, err)
		if legacy.Controller != nil || legacy.ParentEngine == nil {
			t.Fatal("legacy service binding changed")
		}
		must(t, legacy.Close())
		result := embeddedCLIReceipt(t, embeddedCLI(t, ctx, "run", "--repo", legacyRepo, "--spec", startupSpec, "--foreground", "--request-id", "fixture-legacy"))
		status := embeddedCLI(t, ctx, "status", string(result.ID))
		if !bytes.Contains(status, []byte("completed")) {
			t.Fatalf("legacy execution did not settle: %s", status)
		}
	})
	var buf bytes.Buffer
	defer os.WriteFile(filepath.Join(root, "release"), nil, 0600)
	init := func() {
		buf.Reset()
		code, handled := cli.RunStandalone(ctx, cli.Options{Out: &buf, Err: &buf}, []string{"system", "initialize", "--confirm"})
		if !handled || code != 0 {
			t.Fatalf("initialize: %d %s", code, &buf)
		}
	}
	t.Run("first-run", func(t *testing.T) {
		fixture := isolated(t)
		firstRepo := filepath.Join(fixture, "repo")
		git(fixture, "clone", "--local", repo, firstRepo)
		result := embeddedCLIReceipt(t, embeddedCLI(t, ctx, "run", "--repo", firstRepo, "--spec", startupSpec, "--foreground", "--request-id", "fixture-first-run"))

		service, err := host.Bootstrap(ctx)
		must(t, err)
		if service.Controller == nil {
			t.Fatal("first run did not initialize a controller")
		}
		nodes, err := service.Controller.NodeInventory(ctx)
		must(t, err)
		if len(nodes) != 1 || nodes[0].Binding.Instance == "" {
			t.Fatal("first startup did not enroll one node")
		}
		task, err := service.Controller.ClusterTask(ctx, result.ID)
		must(t, err)
		if task.Status != "completed" || task.Placement.Reserved || embeddedCheckpoint(t, task).Execution.Run != result.Run {
			t.Fatalf("first run did not settle: %s", task.Status)
		}
		must(t, service.Close())
	})
	var binding ports.NodeBinding
	var id ports.TaskID
	var run ports.RunID
	var command ports.CommandID
	var checkReceipt string
	// Reopen the entire host, including the node journal and controller. Only
	// the offline worker command is substituted by the process fixture.
	for i := range 2 {
		init()
		s, err := host.Bootstrap(ctx)
		must(t, err)
		submission := embeddedCLI(t, ctx, "run", "--repo", repo, "--spec", path, "--foreground", "--request-id", "fixture-local-request")
		reply := embeddedCLIReceipt(t, submission)

		cp, err := s.OpenLocalController(ctx)
		must(t, err)
		inventory, err := cp.Store.NodeInventory(ctx)
		must(t, err)
		tasks, err := cp.Store.ClusterTasks(ctx, ports.ListRequest{})
		must(t, err)
		if len(inventory) != 1 || !inventory[0].Ready || len(tasks) != 1 {
			t.Fatalf("inventory=%+v tasks=%d", inventory, len(tasks))
		}
		task := tasks[0]
		commands, err := cp.Store.CommandHistory(ctx, task.Task.ID, ports.InputPage{})
		must(t, err)
		if len(commands.Items) != 1 || commands.Items[0].State != ports.CommandAcknowledged || task.Status != "completed" || task.Placement.Reserved {
			t.Fatalf("receipt=%+v status=%s snapshot=%s", commands.Items, task.Status, task.Snapshot.Document)
		}
		if reply.ID != task.Task.ID || reply.Run == "" || task.Placement.Node != inventory[0].Binding {
			t.Fatalf("incorrect placement or run: %s", submission)
		}
		if i == 0 {
			binding, id, run, command = inventory[0].Binding, task.Task.ID, reply.Run, commands.Items[0].ID
		}
		if binding != inventory[0].Binding || id != task.Task.ID || run != reply.Run || command != commands.Items[0].ID {
			t.Fatal("identity changed on replay")
		}
		view, err := cp.Node.Runtime.InspectStandalone(ctx, task)
		must(t, err)
		if view.Run == nil || view.Run.Binding.RunID != run || len(view.Checks) == 0 {
			t.Fatalf("missing run or verification evidence: %+v", view)
		}
		check := view.Checks[0]
		if check.Criterion != "ready" || check.State != "passed" || len(check.Invocations) != 1 || !check.Invocations[0].Passed || check.Invocations[0].ExitCode != 0 || check.Proof.ReceiptID == "" {
			t.Fatalf("invalid host evidence %+v", check)
		}
		if i == 0 {
			checkReceipt = check.Proof.ReceiptID
		}
		if check.Proof.ReceiptID != checkReceipt {
			t.Fatal("verification receipt changed after restart")
		}
		caller := auth.LocalCaller()
		caller.Authority = ports.ClusterAuthority
		caller.Origin = ports.OriginREST
		_, err = cp.Service.SubmitLocal(ctx, caller, ports.SubmitRequest{SpecSource: ports.SpecSource{RawSpec: raw, LocalRepoPath: repo}}, cp.Node)
		requireCode(t, err, ports.ErrUsage)
		_, err = cp.Service.Submit(ctx, caller, ports.SubmitRequest{SpecSource: ports.SpecSource{RawSpec: raw, LocalRepoPath: repo, Node: &binding.Node}})
		requireCode(t, err, ports.ErrUsage)
		_, err = s.App.Submit(ctx, caller, ports.SubmitRequest{SpecSource: ports.SpecSource{RawSpec: raw, LocalRepoPath: repo}})
		requireCode(t, err, ports.ErrClusterTaskConfigRequired)
		untrusted := auth.LocalCaller()
		untrusted.Origin = ports.OriginREST
		_, err = s.App.Submit(ctx, untrusted, ports.SubmitRequest{SpecSource: ports.SpecSource{RawSpec: raw, LocalRepoPath: repo}})
		requireCode(t, err, ports.ErrForbidden)
		key := ports.RequestKey("fixture-local-request")
		_, err = s.App.Submit(ctx, auth.LocalCaller(), ports.SubmitRequest{Key: &key, Foreground: true, SpecSource: ports.SpecSource{SpecDirectory: root, RawSpec: bytes.Replace(raw, []byte("fixture only"), []byte("different scope"), 1), LocalRepoPath: repo}})
		requireCode(t, err, ports.ErrRequestConflict)
		t.Logf("node=%s instance=%s task=%s command=%s run=%s receipt=%s checks=%d", binding.Node, binding.Instance, id, command, run, checkReceipt, len(view.Checks))
		must(t, cp.Close())
		buf.Reset()
		if code := cli.Run(ctx, cli.Options{Host: s, Gateway: s.Gateway, Out: &buf, Err: &buf}, []string{"status", string(id)}); code != 0 || !bytes.Contains(buf.Bytes(), []byte(id)) || !bytes.Contains(buf.Bytes(), []byte("completed")) {
			t.Fatalf("status: %d %s", code, &buf)
		}
		must(t, s.Close())
	}
	args := []string{"run", "--repo", repo, "--spec", path, "--foreground", "--request-id", "fixture-local-request"}
	layout := host.LayoutFromEnv()
	controlDir := filepath.Join(layout.StateRoot, "local-controller")
	t.Run("missing-authority", func(t *testing.T) {
		pathDB := filepath.Join(controlDir, "controller.db")
		must(t, os.Rename(pathDB, pathDB+".offline"))
		embeddedCLIFails(t, ctx, args...)
		must(t, os.Rename(pathDB+".offline", pathDB))
		for _, missing := range [][]string{{controlDir}, {layout.NodeJournalDB}, {controlDir, layout.NodeJournalDB}} {
			for _, p := range missing {
				must(t, os.Rename(p, p+".offline"))
			}
			embeddedCLIFails(t, ctx, args...)
			embeddedCLIFails(t, ctx, "system", "initialize", "--confirm")
			for _, p := range missing {
				must(t, os.Rename(p+".offline", p))
			}
		}
		replay := embeddedCLIReceipt(t, embeddedCLI(t, ctx, args...))
		if replay.ID != id || replay.Run != run {
			t.Fatalf("restored deployment changed receipt: %+v", replay)
		}
		data, err := os.ReadFile(marker)
		must(t, err)
		if string(data) != "verified\n" {
			t.Fatalf("host check executions: %q", data)
		}
	})
	t.Run("async-and-protected", func(t *testing.T) {
		s, err := host.Bootstrap(ctx)
		must(t, err)
		defer s.Close()
		for _, scenario := range []struct {
			name, mode                         string
			text, protected, publish, loopback bool
			status                             ports.TaskState
			reason                             ports.ErrorCode
		}{
			{name: "git", status: "completed"},
			{name: "text", text: true, status: "completed"},
			{name: "failed", mode: "failed", status: "blocked", reason: "WORKER_FAILED"},
			{name: "blocked", mode: "blocked", status: "blocked", reason: "WORKER_BLOCKED"},
			{name: "publication", publish: true, status: "completed"},
			{name: "loopback", loopback: true, status: "completed"},
			{name: "protected", protected: true, status: "completed"},
			{name: "tamper", mode: "tamper", protected: true, status: "blocked", reason: ports.ErrGuardrailViolation},
			{name: "tamper-during-check", mode: "tamper-during-check", protected: true, status: "blocked", reason: ports.ErrGuardrailViolation},
			{name: "exit", mode: "unclaimed", protected: true, status: "blocked", reason: ports.ErrLaunchFailed},
		} {
			t.Run(scenario.name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(ctx, 24*time.Second)
				defer cancel()
				release := filepath.Join(root, "release")
				started := filepath.Join(root, "started")
				defer func() { _ = os.WriteFile(release, nil, 0600) }()
				for _, p := range []string{release, started} {
					if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
						t.Fatal(err)
					}
				}
				must(t, os.WriteFile(filepath.Join(root, "mode"), []byte(scenario.mode), 0600))
				spec := map[string]any{
					"schema_version": 1, "repo": "demo", "base_ref": string(base),
					"worker_contract": map[string]any{
						"objective": "write ready.txt", "scope": "fixture", "authorization": "fixture only", "max_attempts": 1,
						"commit_on_completion": scenario.publish,
						"acceptance": []map[string]any{{"id": "ready", "kind": "command", "description": "check ready",
							"checks": [][]string{{"/bin/sh", "verify.sh"}}}},
					},
				}
				if scenario.mode == "tamper-during-check" {
					spec["worker_contract"].(map[string]any)["acceptance"].([]map[string]any)[0]["checks"] = [][]string{{"/bin/sh", "-ec", "sh verify.sh; printf 'exit 0\\n' > verify.sh"}}
				}
				if scenario.loopback {
					criterion := spec["worker_contract"].(map[string]any)["acceptance"].([]map[string]any)[0]
					criterion["requires_loopback"] = true
					criterion["checks"] = [][]string{{bin, "system", "check-worker-test-env", "loopback"}, {"/bin/sh", "verify.sh"}}
				}
				if scenario.protected {
					spec["check_files"] = []string{"verify.sh"}
				}
				args := []string{"run", "--spec", path, "--request-id", "fixture-" + scenario.name}
				if scenario.text {
					delete(spec, "repo")
					delete(spec, "base_ref")
					spec["materials"] = []string{"offline input", "second input"}
					w := spec["worker_contract"].(map[string]any)
					delete(w, "commit_on_completion")
					w["acceptance"] = []map[string]any{{"id": "review", "kind": "manual", "description": "inspect text"}}
				} else {
					args = append(args, "--repo", repo)
				}
				must(t, os.WriteFile(path, []byte(jsonText(t, spec)), 0600))
				reply := embeddedCLIReceipt(t, embeddedCLI(t, ctx, args...))
				pending, err := s.Controller.ClusterTask(ctx, reply.ID)
				must(t, err)
				commands, err := s.Controller.CommandHistory(ctx, reply.ID, ports.InputPage{})
				must(t, err)
				if reply.Detail.Dispatch != "started" || !pending.Placement.Reserved || len(commands.Items) != 1 || commands.Items[0].State != ports.CommandAcknowledged {
					t.Fatalf("missing durable launch while worker held: reply=%+v commands=%+v", reply, commands.Items)
				}
				// Restart CLI while held. The same durable command must be returned.
				if scenario.text {
					replay := embeddedCLIReceipt(t, embeddedCLI(t, ctx, args...))
					if replay != reply {
						t.Fatalf("active replay changed launch: %+v vs %+v", reply, replay)
					}
				}
				must(t, os.WriteFile(release, nil, 0600))
				row := awaitEmbedded(t, ctx, s, reply.ID)
				t.Logf("settled status=%s reason=%s", row.Status, embeddedCheckpoint(t, row).Reason)
				checkpoint := embeddedCheckpoint(t, row)
				if row.Status != scenario.status || checkpoint.Reason != scenario.reason || checkpoint.Execution.Run == "" || !checkpoint.Execution.Verified {
					t.Fatalf("settlement: %s reason=%s run=%s verified=%v", row.Status, checkpoint.Reason, checkpoint.Execution.Run, checkpoint.Execution.Verified)
				}
				if !scenario.loopback && checkpoint.Execution.Run != reply.Run {
					t.Fatal("settlement was attached to a different run")
				}
				if scenario.loopback {
					if checkpoint.Handoff == nil || checkpoint.Handoff.OriginRun == nil || *checkpoint.Handoff.OriginRun != reply.Run ||
						checkpoint.Handoff.Receipt == 0 || checkpoint.Handoff.Run == nil || *checkpoint.Handoff.Run != checkpoint.Execution.Run || checkpoint.Execution.Run == reply.Run {
						t.Fatalf("unbound loopback handoff: %+v", checkpoint.Handoff)
					}
				}
				if scenario.text {
					inputs, err := s.Controller.ClusterInputs(ctx, reply.ID)
					must(t, err)
					prompt, err := os.ReadFile(filepath.Join(root, "prompt"))
					must(t, err)
					first, second := bytes.Index(prompt, []byte("offline input")), bytes.Index(prompt, []byte("second input"))
					if len(inputs) != 2 || inputs[1].Revision != 2 || checkpoint.Input.Covered != 2 || first < 0 || second <= first {
						t.Fatalf("text input: rows=%d checkpoint=%+v prompt order=%d,%d", len(inputs), checkpoint.Input, first, second)
					}
				}
				if scenario.publish {
					task, err := s.Local.Task(ctx, row.Placement.LocalTaskID)
					must(t, err)
					if task.HostGit == nil || task.HostGit.State != ports.EffectApplied || task.HostGit.Candidate.Commit == "" || task.Product == nil ||
						task.Product.Run.RunID != reply.Run || string(git(repo, "rev-parse", "refs/heads/ato/"+string(row.Placement.LocalTaskID))) != string(task.HostGit.Candidate.Commit) {
						t.Fatalf("unbound Git finalization: %+v", task.HostGit)
					}
				}
				var proof string
				if scenario.protected && scenario.mode != "unclaimed" {
					cp, err := s.OpenLocalController(ctx)
					must(t, err)
					view, err := cp.Node.Runtime.InspectStandalone(ctx, row)
					must(t, err)
					if row.Spec.CheckFiles == nil || view.Run == nil || view.Run.Binding.Task.Node != nil || view.Run.Launch == nil || !view.Run.Launch.Claimed {
						t.Fatalf("missing non-delegated executor identity: %+v", view.Run)
					}
					if strings.HasPrefix(scenario.mode, "tamper") {
						for _, c := range view.Checks {
							if c.State == "passed" {
								t.Fatal("tampering generated a passing proof")
							}
						}
					} else {
						if len(view.Checks) != 1 {
							t.Fatalf("expected one check, got %+v", view.Checks)
						}
						check := view.Checks[0]
						proof = check.Proof.ReceiptID
						product, err := s.Local.Task(ctx, row.Placement.LocalTaskID)
						must(t, err)
						if check.State != "passed" || check.CheckFilesSHA256 != row.Spec.CheckFiles.Digest ||
							check.Proof.ReceiptID == "" || check.Proof.Binding.TaskID != row.Task.ID || check.Proof.Binding.RunID == nil ||
							*check.Proof.Binding.RunID != reply.Run || product.Product == nil || check.Proof.Binding.ProductID == nil ||
							*check.Proof.Binding.ProductID != product.Product.ID || check.Delegated != nil {
							t.Fatalf("invalid protected proof %+v", check)
						}
						_, err = cp.Node.Validate(ctx, binding, ports.SpecSource{RepoAlias: row.Placement.Repo, RawSpec: row.RawSpec, Node: &binding.Node})
						requireCode(t, err, ports.ErrUnsupportedCapability)
					}
					must(t, cp.Close())
				}
				assertEmbeddedObservations(t, ctx, reply.ID, checkpoint.Execution.Run, row.Status, checkpoint.Reason)

				replay := embeddedCLIReceipt(t, embeddedCLI(t, ctx, args...))
				if replay != reply {
					t.Fatalf("settled replay changed receipt: %+v vs %+v", reply, replay)
				}
				if proof != "" {
					cp, err := s.OpenLocalController(ctx)
					must(t, err)
					view, err := cp.Node.Runtime.InspectStandalone(ctx, row)
					must(t, err)
					must(t, cp.Close())
					if len(view.Checks) != 1 || view.Checks[0].Proof.ReceiptID != proof {
						t.Fatalf("protected check was repeated: %+v", view.Checks)
					}
				}
				if scenario.mode != "unclaimed" {
					data, err := os.ReadFile(started)
					must(t, err)
					want := string(reply.Run) + "\n"
					if scenario.loopback {
						want += string(checkpoint.Execution.Run) + "\n"
					}
					if string(data) != want {
						t.Fatalf("worker launched more than once: %q", data)
					}
				}
			})
		}
	})

}

func awaitEmbedded(t *testing.T, ctx context.Context, s *host.Services, id ports.TaskID) ports.ClusterTask {
	t.Helper()
	for {
		row, err := s.Controller.ClusterTask(ctx, id)
		must(t, err)
		if !row.Placement.Reserved {
			return row
		}
		select {
		case <-ctx.Done():
			t.Fatalf("%v status=%s fault=%v snapshot=%.800s", ctx.Err(), row.Status, row.Fault, row.Snapshot.Document)
		case <-time.After(150 * time.Millisecond):
		}
	}
}

// Exercise the same process boundaries as cmd/ato. Only the provider adapter
// is replaced. Scheduler, launch pipe, process inspection and checks are real.
func TestEmbeddedCLIProcess(t *testing.T) {
	i := slices.Index(os.Args, "--")
	if i < 0 || os.Getenv("ATO_FIXTURE_EXECUTABLE") == "" {
		t.Skip("subprocess fixture")
	}
	args := os.Args[i+1:]
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	opts := cli.Options{Out: os.Stdout, Err: os.Stderr}
	if code, ok := cli.RunReadOnly(ctx, opts, args); ok {
		os.Exit(code)
	}
	if code, ok := cli.RunStandalone(ctx, opts, args); ok {
		os.Exit(code)
	}
	s, err := host.Bootstrap(ctx)
	if err != nil {
		if code, handled := cli.RunWithIngressOnly(ctx, opts, args, err); handled {
			os.Exit(code)
		}
		_ = json.NewEncoder(os.Stdout).Encode(envelope.FromError(err))
		os.Exit(1)
	}
	s.App.Launcher.(*runtime.Launcher).Executable = os.Getenv("ATO_FIXTURE_EXECUTABLE")
	s.Executor.Workers[ports.ProviderCodex] = workflowFixtureWorker(func(ctx context.Context, req ports.WorkerRequest) (ports.WorkerResult, error) {
		dir := filepath.Dir(os.Getenv("ATO_FIXTURE_EXECUTABLE"))
		mode, _ := os.ReadFile(filepath.Join(dir, "mode"))
		if strings.Contains(req.Prompt, "offline input") {
			must(t, os.WriteFile(filepath.Join(dir, "prompt"), []byte(req.Prompt), 0600))
		}
		flag := filepath.Join(dir, "started")
		f, e := os.OpenFile(flag, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
		if e != nil {
			return ports.WorkerResult{}, e
		}
		_, e = fmt.Fprintln(f, req.Dispatch.Run.RunID)
		f.Close()
		if e != nil {
			return ports.WorkerResult{}, e
		}
		for {
			if _, e = os.Stat(filepath.Join(dir, "release")); e == nil {
				break
			}
			select {
			case <-ctx.Done():
				return ports.WorkerResult{}, ctx.Err()
			case <-time.After(50 * time.Millisecond):
			}
		}
		switch string(mode) {
		case "tamper":
			must(t, os.WriteFile(filepath.Join(req.Worktree, "verify.sh"), []byte("exit 0\n"), 0600))
		case "failed":
			return ports.WorkerResult{Status: ports.WorkerFailed, Reported: true, Summary: "fixture failed"}, nil
		case "blocked":
			return ports.WorkerResult{Status: ports.WorkerBlocked, Reported: true, Blocker: "input needed", NextStep: "reply", Summary: "waiting"}, nil
		}
		e = os.WriteFile(filepath.Join(req.Worktree, "ready.txt"), []byte("synthetic result\n"), 0600)
		return ports.WorkerResult{Status: ports.WorkerCompleted, Reported: true}, e
	})
	if len(args) > 0 && args[0] == runtime.ExecutorArgument {
		root := filepath.Dir(os.Getenv("ATO_FIXTURE_EXECUTABLE"))
		if mode, _ := os.ReadFile(filepath.Join(root, "mode")); string(mode) == "unclaimed" {
			for {
				if _, err := os.Stat(filepath.Join(root, "release")); err == nil {
					os.Exit(1)
				}
				select {
				case <-ctx.Done():
					os.Exit(1)
				case <-time.After(50 * time.Millisecond):
				}
			}
		}
	}
	if handled, err := host.ServeInternalExecutor(ctx, args, s); handled {
		must(t, err)
		must(t, s.Close())
		os.Exit(0)
	}
	opts.Host, opts.Gateway = s, s.Gateway
	code := cli.Run(ctx, opts, args)
	must(t, s.Close())
	os.Exit(code)
}

func embeddedCLI(t *testing.T, ctx context.Context, argv ...string) []byte {
	t.Helper()
	cmd := exec.CommandContext(ctx, os.Getenv("ATO_FIXTURE_EXECUTABLE"), argv...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("CLI %v: %v %s", argv, err, output)
	}
	return output
}

type cliEmbeddedReceipt struct {
	ID     ports.TaskID `json:"task_id"`
	Run    ports.RunID  `json:"run_id"`
	Detail struct {
		Dispatch string `json:"dispatch"`
	} `json:"detail"`
}

func embeddedCLIReceipt(t *testing.T, raw []byte) cliEmbeddedReceipt {
	t.Helper()
	var r struct {
		Data cliEmbeddedReceipt `json:"data"`
	}
	must(t, json.Unmarshal(raw, &r))
	if r.Data.ID == "" || r.Data.Run == "" {
		t.Fatalf("missing submission identity: %s", raw)
	}
	return r.Data
}

func embeddedCLIFails(t *testing.T, ctx context.Context, argv ...string) {
	t.Helper()
	cmd := exec.CommandContext(ctx, os.Getenv("ATO_FIXTURE_EXECUTABLE"), argv...)
	output, err := cmd.CombinedOutput()
	var rejection struct {
		Error *ports.APIError `json:"error"`
	}
	if err == nil || ctx.Err() != nil || json.Unmarshal(output, &rejection) != nil || rejection.Error == nil {
		t.Fatalf("expected CLI rejection: %v %s", err, output)
	}
	switch rejection.Error.Code {
	case ports.ErrBindingChanged, ports.ErrNotFound, ports.ErrLocalSchemaMismatch, ports.ErrClusterSchemaMismatch, ports.ErrInternal:
	default:
		t.Fatalf("unexpected refusal: %s", output)
	}
}

func embeddedCheckpoint(t *testing.T, row ports.ClusterTask) (p struct {
	Reason    ports.ErrorCode `json:"reason"`
	Execution struct {
		Run      ports.RunID `json:"run_id"`
		Verified bool        `json:"verified"`
	}
	Input struct {
		Covered ports.Revision `json:"covered_revision"`
	}
	Handoff *ports.HostCheckGuidance `json:"host_check_guidance"`
}) {
	t.Helper()
	if row.Snapshot == nil {
		t.Fatal("missing controller checkpoint")
	}
	must(t, json.Unmarshal(row.Snapshot.Document, &p))
	return p
}

type embeddedSummary struct {
	ID     ports.TaskID    `json:"task_id"`
	Status ports.TaskState `json:"status"`
	Reason ports.ErrorCode `json:"reason"`
}

func assertEmbeddedObservations(t *testing.T, ctx context.Context, id ports.TaskID, run ports.RunID, state ports.TaskState, reason ports.ErrorCode) {
	t.Helper()
	var status struct {
		Data struct {
			embeddedSummary
			Execution struct {
				Run ports.RunID `json:"run_id"`
			}
		}
	}
	must(t, json.Unmarshal(embeddedCLI(t, ctx, "status", string(id)), &status))
	want := embeddedSummary{ID: id, Status: state, Reason: reason}
	if status.Data.embeddedSummary != want || status.Data.Execution.Run != run {
		t.Fatalf("unexpected status for %s: %+v", id, status.Data)
	}
	var list struct {
		Data struct{ Tasks []embeddedSummary }
	}
	must(t, json.Unmarshal(embeddedCLI(t, ctx, "list"), &list))
	for _, item := range list.Data.Tasks {
		if item.ID == id {
			if item != want {
				t.Fatalf("unexpected list entry for %s: %+v", id, item)
			}
			return
		}
	}
	t.Fatalf("list did not include %s", id)
}
