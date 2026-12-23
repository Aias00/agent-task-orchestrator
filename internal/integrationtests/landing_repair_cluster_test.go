package integrationtests

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/postgres"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	"github.com/Aias00/agent-task-orchestrator/internal/verification"
	"github.com/jackc/pgx/v5/pgxpool"
)

func publicationTestAuthority(t *testing.T, ctx context.Context, pool *pgxpool.Pool, f *maintenanceFixture, codec contract.Codec) *postgres.Store {
	t.Helper()
	b := f.node.Binding
	config := postgres.NodeConfig{Capacity: 1, Repositories: []ports.RepoAlias{f.repo.Alias}, TokenSHA: contract.SHA256([]byte(fixtureNodeToken))}
	nodes := map[ports.NodeID]postgres.NodeConfig{b.Node: config}
	policy, err := contract.Encode(map[string]any{
		"nodes": map[ports.NodeID]any{b.Node: map[string]any{
			"capacity": config.Capacity, "repositories": config.Repositories, "token_sha256": config.TokenSHA,
		}},
		"principals": map[string]any{
			"fixture": map[string]any{"scopes": []string{"control"}, "grants": map[ports.NodeID][]ports.RepoAlias{b.Node: {f.repo.Alias}}},
		},
	})
	must(t, err)
	a := &postgres.Store{Pool: pool, Cluster: b.Cluster, Policy: policy, PolicySHA: contract.SHA256(policy), Nodes: nodes, Codec: codec}
	_, err = a.Initialize(ctx)
	must(t, err)
	now := time.Now().UTC()
	must(t, a.BindNodeHeartbeat(ctx, ports.NodeObservation{Binding: b, Capacity: 1, Repositories: []ports.RepoAlias{f.repo.Alias},
		ObservedAt: &now, Ready: true, Current: true, Runtime: &ports.RuntimeInstance{Binding: &b,
			Declaration: ports.RuntimeDeclaration{Policy: ports.ObserverOnly, Handover: ports.RuntimeHandoverVersion}}},
		[]ports.Repository{f.repo}, nodes[b.Node].TokenSHA))
	return a
}

func TestConflictRecoveryClusterSchedulerAndHost(t *testing.T) {
	requireGitIntegration(t)
	pool, ctx := privatePostgres(t)
	f := newMaintenanceNode(t)
	git := fixtureGit(t, f.localFixture)
	git(f.repo.Root, "branch", "-M", "main")
	must(t, os.WriteFile(filepath.Join(f.repo.Root, "app.py"), []byte("# base\n"), 0600))
	git(f.repo.Root, "add", "app.py")
	git(f.repo.Root, "commit", "-m", "base for repair")
	remote, peer := filepath.Join(f.root, "remote.git"), filepath.Join(f.root, "peer")
	git(f.root, "clone", "--bare", "--", f.repo.Root, remote)
	git(f.root, "clone", "--", remote, peer)
	git(f.repo.Root, "remote", "add", "origin", remote)

	b := f.node.Binding
	codec := contract.Codec{Exec: platform.Executor{}, ATOHome: filepath.Join(f.root, "ato-state")}
	raw, err := contract.Encode(map[string]any{
		"schema_version": 1, "repo": f.repo.Alias, "base_ref": string(git(f.repo.Root, "rev-parse", "HEAD")),
		"guardrails": map[string]any{"protected_paths": []string{"upstream.py"}},
		"worker_contract": map[string]any{
			"objective": "Repair the fixture", "scope": "app.py", "authorization": "fixture files only",
			"commit_on_completion": true, "push_on_completion": true, "max_attempts": 1,
			"acceptance": []map[string]any{{"id": "fixture", "kind": "command", "description": "verify fixture", "checks": [][]string{{"fixture-check"}}}},
		},
	})
	must(t, err)
	f.spec, err = codec.NormalizeTask(ctx, ports.SpecNormalization{Repository: f.repo, Source: ports.SpecSource{RepoAlias: f.repo.Alias, RawSpec: raw}})
	must(t, err)

	a := publicationTestAuthority(t, ctx, pool, f, codec)

	local := f.node.Runtime.(cluster.LocalNodeRuntime)
	local.Git.CanonicalJSON = codec.CanonicalJSON
	var upstream ports.GitOID
	var prior ports.TaskRecord
	products := &repairRaceRepository{Repository: local.Git, beforeFirstPush: func() {
		must(t, os.WriteFile(filepath.Join(peer, "app.py"), []byte("# upstream edits\n"), 0600))
		must(t, os.WriteFile(filepath.Join(peer, "upstream.py"), []byte("# protected upstream addition\n"), 0600))
		git(peer, "add", "app.py", "upstream.py")
		git(peer, "commit", "-m", "race publication from upstream")
		upstream = ports.GitOID(git(peer, "rev-parse", "HEAD"))
		git(peer, "push", "origin", "main")
	}}
	var workers, checkCalls int
	worker := landingRepairAdapter(t, f.root, func(q ports.ExecRequest) {
		workers++
		content := "# task edits\n"
		if workers == 2 {
			prior, err = f.store.Task(ctx, taskOne)
			must(t, err)
			data, err := os.ReadFile(filepath.Join(q.Directory, "app.py"))
			must(t, err)
			prompt := string(q.Stdin)
			if !strings.Contains(string(data), "<<<<<<<") || !strings.Contains(string(data), "# upstream edits") ||
				!strings.Contains(prompt, "Resolve any text conflict markers") || !strings.Contains(prompt, "fixture files only") {
				t.Fatalf("cluster provider did not receive the repair context: %q", data)
			}
			content = "# task and upstream edits\n"
		}
		must(t, os.WriteFile(filepath.Join(q.Directory, "app.py"), []byte(content), 0600))
	})
	checks := verification.Checks{Tasks: f.store, Tx: f.store, Products: products,
		Exec: fixtureExec(func(_ context.Context, q ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
			checkCalls++
			if checkCalls == 2 {
				data, err := os.ReadFile(filepath.Join(q.Directory, "upstream.py"))
				must(t, err)
				if string(data) != "# protected upstream addition\n" {
					t.Fatalf("checks missed the upstream branch: %q", data)
				}
			}
			return ports.ProcessResult{Code: platform.OK, ExitCode: pointer(0), Cleanup: ports.ProcessExited}, nil
		})}
	engine := runtime.NewExecutor(
		runtime.TaskRuntimeDependencies{Rows: f.store, Runs: f.store, Material: f.store, Control: f.store},
		runtime.NewVerificationDeliveryDependencies(f.store, f.store, local.Git, products, f.store, checks, nil),
		runtime.HostExecutionDependencies{
			Inspector: f.process, Locks: platform.Locks{}, Codec: codec, StateRoot: f.root, RuntimeRoot: filepath.Join(f.root, "runtime"),
			Workers: map[ports.ProviderKind]ports.WorkerAdapter{ports.ProviderCodex: worker},
		},
	)
	f.app.Executor = engine
	local.Host = &host.RuntimeHost{App: f.app, Queries: f.queries, Node: &b}
	local.GitAuthority = a
	local.Launcher = launchFunc{launch: func(c context.Context, prep ports.RunPreparation) (ports.LaunchReceipt, error) {
		f.launches = append(f.launches, prep)
		return ports.LaunchReceipt{State: ports.EffectApplied}, engine.Execute(c, prep)
	}}
	f.node.Runtime, f.node.Authority = local, a

	task := f.task()
	task.RawSpec = raw
	_, err = a.AdmitCommand(ctx, ports.ClusterAdmission{Kind: ports.CommandSubmit, Task: task.Task, Frozen: &task,
		Request: ports.RequestIntent{Operation: ports.OpSubmit, Key: "submit", Digest: contract.SHA256([]byte("submit")),
			Caller: ports.Caller{Principal: "fixture", Authority: ports.ClusterAuthority, Origin: ports.OriginCLI}}})
	must(t, err)
	tick := func(owner ports.OwnerID) {
		t.Helper()
		scheduler := cluster.Scheduler{Authority: a, Nodes: f.rpc, Owner: owner, LeaseDuration: time.Minute, RPCTimeout: 30 * time.Second}
		worked, err := scheduler.Tick(ctx)
		must(t, err)
		if !worked {
			t.Fatal("scheduler found no work for the reserved task")
		}
	}
	tick("initial")
	tick("repair")
	tick("after-restart")

	row, err := f.store.Task(ctx, taskOne)
	must(t, err)
	control, err := a.ClusterTask(ctx, taskOne)
	must(t, err)
	if row.Summary.State != "completed" || control.Status != "completed" || control.Placement.Reserved ||
		len(f.launches) != 2 || f.launches[1].Kind != ports.RunResume || workers != 2 || checkCalls != 2 {
		t.Fatalf("repair did not settle on both authorities: host=%s controller=%s fault=%v workers=%d checks=%d launches=%d",
			row.Summary.State, control.Status, control.Fault, workers, checkCalls, len(f.launches))
	}
	if prior.HostGit == nil || prior.HostGit.Reason == nil || *prior.HostGit.Reason != ports.ErrLandingRepairRequired ||
		row.Product == nil || prior.Product == nil || row.Product.ID == prior.Product.ID ||
		row.Product.Run.RunID == prior.Product.Run.RunID || row.Spec.Digest != prior.Spec.Digest {
		t.Fatal("repair did not preserve the rejected witness and seal a fresh product")
	}
	git(remote, "merge-base", "--is-ancestor", string(upstream), "main")
	git(f.repo.Root, "merge-base", "--is-ancestor", string(prior.HostGit.Candidate.Commit), row.Worktree.Ref)
	if got := string(git(remote, "show", "main:app.py")); got != "# task and upstream edits" {
		t.Fatalf("wrong published tree: %q", got)
	}
}

func TestRetryHostGitClusterStopDuringPushRecovery(t *testing.T) {
	requireGitIntegration(t)
	pool, ctx := privatePostgres(t)
	f := newMaintenanceNode(t)
	git := fixtureGit(t, f.localFixture)
	git(f.repo.Root, "branch", "-M", "main")
	remote := filepath.Join(f.root, "remote.git")
	git(f.root, "clone", "--bare", "--", f.repo.Root, remote)
	git(f.repo.Root, "remote", "add", "origin", remote)
	must(t, os.MkdirAll(filepath.Join(remote, "hooks"), 0700))
	must(t, os.WriteFile(filepath.Join(remote, "hooks", "pre-receive"), []byte("#!/bin/sh\necho receive >> attempts\n"), 0700))

	b := f.node.Binding
	codec := contract.Codec{Exec: platform.Executor{}, ATOHome: filepath.Join(f.root, "ato-state")}
	raw, err := contract.Encode(map[string]any{
		"schema_version": 1, "repo": f.repo.Alias, "base_ref": string(f.spec.Base),
		"worker_contract": map[string]any{
			"objective": "Publish a fixture", "scope": "app.py", "authorization": "fixture files only",
			"commit_on_completion": true, "push_on_completion": true, "max_attempts": 1,
			"acceptance": []map[string]any{{"id": "fixture", "kind": "command", "description": "verify fixture", "checks": [][]string{{"fixture-check"}}}},
		},
	})
	must(t, err)
	f.spec, err = codec.NormalizeTask(ctx, ports.SpecNormalization{Repository: f.repo, Source: ports.SpecSource{RepoAlias: f.repo.Alias, RawSpec: raw}})
	must(t, err)
	a := publicationTestAuthority(t, ctx, pool, f, codec)
	local := f.node.Runtime.(cluster.LocalNodeRuntime)
	local.Git.CanonicalJSON = codec.CanonicalJSON
	starts := 0
	products := lostPushReply{Repository: local.Git, fault: func(c context.Context, candidate ports.GitCandidate, push ports.PublicationPush) error {
		starts++
		receipt, err := local.Git.DeliverPublication(c, candidate, push, true)
		must(t, err)
		if receipt.Push != "pushed" {
			t.Fatalf("expected the original push to succeed: %+v", receipt)
		}
		removePublicationPushFile(t, local.Git)
		return contract.Error(ports.ErrRequestUnresolved, nil)
	}}
	checks := verification.Checks{Tasks: f.store, Tx: f.store, Products: local.Git,
		Exec: fixtureExec(func(context.Context, ports.ExecRequest, ports.ExecHooks) (ports.ProcessResult, error) {
			return ports.ProcessResult{Code: platform.OK, ExitCode: pointer(0), Cleanup: ports.ProcessExited}, nil
		})}
	engine := runtime.NewExecutor(
		runtime.TaskRuntimeDependencies{Rows: f.store, Runs: f.store, Material: f.store, Control: f.store},
		runtime.NewVerificationDeliveryDependencies(f.store, f.store, local.Git, products, f.store, checks, nil),
		runtime.HostExecutionDependencies{
			Inspector: f.process, Locks: platform.Locks{}, Codec: codec, StateRoot: f.root, RuntimeRoot: filepath.Join(f.root, "runtime"),
			Workers: map[ports.ProviderKind]ports.WorkerAdapter{ports.ProviderCodex: landingRepairAdapter(t, f.root, func(q ports.ExecRequest) {
				must(t, os.WriteFile(filepath.Join(q.Directory, "app.py"), []byte("# published\n"), 0600))
			})},
		},
	)
	f.app.Executor = engine
	local.GitAuthority = a
	local.Launcher = launchFunc{launch: func(c context.Context, prep ports.RunPreparation) (ports.LaunchReceipt, error) {
		f.launches = append(f.launches, prep)
		return ports.LaunchReceipt{State: ports.EffectApplied}, engine.Execute(c, prep)
	}}
	f.node.Runtime, f.node.Authority = local, a

	task := f.task()
	task.RawSpec = raw
	intent := func(op ports.Operation, key ports.RequestKey) ports.RequestIntent {
		return ports.RequestIntent{Operation: op, Key: key, Digest: contract.SHA256([]byte(key)),
			Caller: ports.Caller{Principal: "fixture", Authority: ports.ClusterAuthority, Origin: ports.OriginCLI}}
	}
	_, err = a.AdmitCommand(ctx, ports.ClusterAdmission{Kind: ports.CommandSubmit, Task: task.Task, Frozen: &task,
		Request: intent(ports.OpSubmit, "submit")})
	must(t, err)
	scheduler := cluster.Scheduler{Authority: a, Nodes: f.rpc, Owner: "submitter", LeaseDuration: time.Minute, RPCTimeout: 30 * time.Second}
	worked, err := scheduler.Tick(ctx)
	must(t, err)
	if !worked || len(f.launches) != 1 {
		t.Fatalf("initial run was not launched: %d", len(f.launches))
	}
	claim := func(owner ports.OwnerID) ports.TaskLease {
		t.Helper()
		lease, err := a.ClaimTask(ctx, owner, time.Minute)
		must(t, err)
		if lease == nil || lease.TaskID != task.Task.ID {
			t.Fatalf("missing publication lease: %+v", lease)
		}
		return *lease
	}
	old := claim("publisher")
	_, err = f.node.Reconcile(ctx, b, old)
	requireCode(t, err, ports.ErrRequestUnresolved)
	row, err := f.store.Task(ctx, taskOne)
	must(t, err)
	if row.HostGit == nil || !row.HostGit.PushPending || string(git(remote, "rev-parse", "main")) != string(row.HostGit.Candidate.Commit) {
		t.Fatalf("expected remote success and pending SQLite state: %+v", row.HostGit)
	}
	stop := ports.ClusterAdmission{Kind: ports.CommandStop, Task: task.Task, Request: intent(ports.OpStop, "stop")}
	_, err = a.AdmitCommand(ctx, stop)
	requireCode(t, err, ports.ErrBusy)
	old, err = a.RenewTask(ctx, old, time.Minute)
	must(t, err)
	must(t, a.ReleaseLease(ctx, old))
	next := claim("replacement-publisher")
	_, err = f.node.Reconcile(ctx, b, old)
	requireCode(t, err, ports.ErrLeaseLost)
	view, err := f.node.Reconcile(ctx, b, next)
	must(t, err)
	must(t, a.SettleCommand(ctx, ports.ClusterSettlement{Lease: next, Snapshot: &view}))
	control, err := a.ClusterTask(ctx, taskOne)
	must(t, err)
	row, err = f.store.Task(ctx, taskOne)
	must(t, err)
	attempts, err := os.ReadFile(filepath.Join(remote, "attempts"))
	must(t, err)
	if control.PublishRun != nil || control.Placement.Reserved || control.Status != "completed" ||
		row.Summary.State != "completed" || row.HostGit.PushPending || row.HostGit.Landing.Push != "observed" ||
		starts != 1 || len(f.launches) != 1 || string(attempts) != "receive\n" {
		t.Fatalf("replacement lease failed to settle only the original send: host=%+v controller=%s attempts=%q", row.HostGit, control.Status, attempts)
	}
	_, err = a.AdmitCommand(ctx, stop)
	must(t, err)
}
