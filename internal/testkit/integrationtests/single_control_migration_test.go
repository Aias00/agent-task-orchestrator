package integrationtests

import (
	"bytes"
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/postgres"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestSingleControlMigration(t *testing.T) {
	t.Run("desktop", testSingleControlDesktopMigration)
	t.Run("sqlite_controller", func(t *testing.T) { testSingleControlControllerMigration(t, false) })
	if os.Getenv("ATO_INTEGRATION_POSTGRES") == "1" {
		t.Run("postgres_controller", func(t *testing.T) { testSingleControlControllerMigration(t, true) })
	} else {
		t.Log("PostgreSQL rehearsal is selected by ATO_INTEGRATION_POSTGRES=1 on the independent execution host.")
	}
}

func testSingleControlDesktopMigration(t *testing.T) {
	f := newLocal(t)
	t.Setenv("ATO_HOME", f.root)
	ctx := f.ctx
	must(t, os.WriteFile(filepath.Join(f.root, "settings.json"), []byte(`{"action_policy":{"version":1,"actions":{"task_admission":"DENY","host_check":"DENY","git_publication":"ASK"}}}`), 0600))
	row := f.seed(t, taskOne, runOne, f.repo)
	run := f.claim(t, taskOne, runOne)
	key := ports.RequestKey("historical-input")
	material, err := f.store.AppendInput(ctx, row.Summary.Task, "@local", ports.OriginCLI,
		ports.InputAddRequest{Mutation: ports.Mutation{Key: &key}, Text: "historical synthetic material"})
	must(t, err)
	input, err := f.store.FreezeInputs(ctx, run)
	must(t, err)
	row, err = f.store.Task(ctx, taskOne)
	must(t, err)
	_, err = f.store.SettleRun(ctx, ports.RunOutcome{Run: run, ExpectedRevision: row.Revision, ExpectedInputs: input, State: "blocked"})
	must(t, err)
	question, err := f.store.OpenQuestion(ctx, ports.Question{TaskID: taskOne, Kind: "manual", Text: "Can the historical fixture proceed?", Reason: "fixture"}, nil)
	must(t, err)
	if question.Occurrence == nil {
		t.Fatal("historical question has no occurrence")
	}
	must(t, f.store.SetTaskFailureMuted(ctx, taskOne, true))
	must(t, f.journal.EnsureIngress(ctx))
	ingressID, err := contract.NewID("ingress")
	must(t, err)
	admission := ports.IngressAttempt{ID: ingressID, Transport: "cli", Operation: ports.OpSubmit,
		Principal: "@local", Authority: ports.LocalAuthority, Repository: f.repo.Alias, TaskID: taskOne, RunID: runOne, Outcome: "completed"}
	must(t, f.journal.StartIngress(ctx, admission))
	must(t, f.journal.FinishIngress(ctx, admission))

	// Generate a historically valid local DAG with an actual checkout, a
	// dependency, durable member identities and a blocked checkpoint.
	git := fixtureGit(t, f)
	must(t, os.MkdirAll(f.repo.Root, 0700))
	git(f.repo.Root, "init", "--object-format=sha1")
	git(f.repo.Root, "commit", "--allow-empty", "-m", "legacy fixture")
	base := strings.TrimSpace(string(git(f.repo.Root, "rev-parse", "HEAD")))
	worker := map[string]any{"objective": "Historical fixture", "scope": "temporary repository", "authorization": "synthetic",
		"acceptance": []any{map[string]any{"id": "fixture", "kind": "manual", "description": "Inspect the fixture outcome"}}}
	raw, err := contract.Encode(map[string]any{"schema_version": 1, "repo": f.repo.Alias, "base_ref": base, "worker_contract": worker,
		"max_parallel": 1, "children": []any{
			map[string]any{"child_key": "prepare", "depends_on": []string{}, "worker_contract": worker},
			map[string]any{"child_key": "finish", "depends_on": []string{"prepare"}, "worker_contract": worker},
		}})
	must(t, err)
	codec := contract.Codec{Exec: platform.Executor{}, ATOHome: f.root}
	definition, err := codec.NormalizeParent(ctx, ports.SpecNormalization{Repository: f.repo, Source: ports.SpecSource{RepoAlias: f.repo.Alias, RawSpec: raw}})
	must(t, err)
	must(t, sqlite.InitializeParents(ctx, f.path))
	oldParents, err := sqlite.OpenParents(ctx, f.path, codec, false)
	must(t, err)
	defer oldParents.Close()
	must(t, oldParents.EnsureLifecycle(ctx))
	graphBefore, err := oldParents.CreateParent(ctx, ports.ParentAdmission{Definition: definition, Request: ports.RequestIntent{
		Caller: auth.LocalCaller(), Operation: ports.OpSubmit, Key: "historical-parent", Digest: contract.SHA256(raw),
	}})
	must(t, err)
	graphBefore = updateWorkflowFixture(t, oldParents, graphBefore, func(doc map[string]any) {
		doc["nodes"].(map[string]any)["prepare"].(map[string]any)["state"] = "blocked"
	})
	repair := ports.GraphRepair{Target: ports.TeamTaskTarget{TaskID: graphBefore.Task.ID, ChildTaskID: new(graphBefore.Children[0].Task.ID)},
		Reason: "Historical graph repair", RepairChild: "repair-prepare"}
	engine := parent.Engine{Authority: oldParents, LocalLeases: oldParents}
	graphReceipt, err := engine.GraphRepairLocal(ctx, auth.LocalCaller(), "legacy-repair", repair, true)
	must(t, err)
	graphBefore, err = oldParents.Parent(ctx, graphBefore.Task.ID)
	must(t, err)
	graphBefore = updateWorkflowFixture(t, oldParents, graphBefore, func(doc map[string]any) { doc["status"] = "blocked" })

	acceptedID := ports.TaskID("task-00000000000000000000000000000003")
	acceptedRun := ports.RunID("run-00000000000000000000000000000003")
	acceptedBinding := ports.TaskBinding{ID: acceptedID, Repository: f.repo, Kind: ports.StandaloneTask}
	acceptedSpec := definition.Spec
	f.queries.Git = &gitops.Repository{WorktreesDir: filepath.Join(f.root, "worktrees"), ArtifactsDir: filepath.Join(f.root, "artifacts"),
		FrozenSpec: func(context.Context, ports.TaskBinding) (ports.FrozenSpec, error) { return acceptedSpec, nil }}
	checkout, err := f.queries.Git.Create(ctx, acceptedBinding, acceptedSpec)
	must(t, err)
	_, err = f.store.CreateTask(ctx, ports.TaskCreation{Task: ports.TaskRecord{Summary: ports.TaskSummary{Task: acceptedBinding}, Spec: acceptedSpec, Worktree: &checkout},
		Run: &ports.RunPreparation{Task: acceptedBinding, RunID: acceptedRun, Kind: ports.RunInitial, Frozen: acceptedSpec}})
	must(t, err)
	finishDecisionProduct(t, &maintenanceFixture{localFixture: f}, f.claim(t, acceptedID, acceptedRun))
	accepted, err := f.store.Task(ctx, acceptedID)
	must(t, err)
	approval, err := f.store.RecordAcceptance(ctx, accepted, ports.AcceptRequest{Actor: auth.LocalCaller()})
	must(t, err)
	superseded, err := f.store.RecordTaskHistory(ctx, "@local", ports.TaskHistoryRequest{Task: acceptedID, Action: ports.HistorySupersede,
		By: taskOne, Reason: "historical replacement", Key: new(ports.RequestKey("legacy-history"))})
	must(t, err)
	_, err = f.store.RecordTaskHistory(ctx, "@local", ports.TaskHistoryRequest{Task: acceptedID, Action: ports.HistoryArchive, Reason: "historical archive"})
	must(t, err)
	pendingID := ports.TaskID("task-00000000000000000000000000000005")
	pendingRun := ports.RunID("run-00000000000000000000000000000005")
	pendingBinding := ports.TaskBinding{ID: pendingID, Repository: f.repo, Kind: ports.StandaloneTask}
	pendingCheckout, err := f.queries.Git.Create(ctx, pendingBinding, acceptedSpec)
	must(t, err)
	_, err = f.store.CreateTask(ctx, ports.TaskCreation{Task: ports.TaskRecord{Summary: ports.TaskSummary{Task: pendingBinding}, Spec: acceptedSpec,
		Worktree: &pendingCheckout, Origin: ports.SubmissionOrigin{Kind: "cli"}},
		Run: &ports.RunPreparation{Task: pendingBinding, RunID: pendingRun, Kind: ports.RunInitial, Frozen: acceptedSpec}})
	must(t, err)
	finishDecisionProduct(t, &maintenanceFixture{localFixture: f}, f.claim(t, pendingID, pendingRun))
	awaiting, err := f.store.Task(ctx, pendingID)
	must(t, err)
	acceptance := task.ProductDecision(awaiting, &pendingRun)
	if acceptance == nil {
		t.Fatal("historical product has no acceptance occurrence")
	}

	plan := host.ControlMigrationPlan{Version: 1, Source: host.ControlMigrationSource{ID: "old-desktop", Kind: "desktop", Home: f.root},
		Target: host.ControlMigrationTarget{Directory: filepath.Join(filepath.Dir(f.root), "candidate")}}
	// The additional run has no terminal receipt. Migration must refuse it.
	running := createMigrationTask(t, f, taskTwo, runTwo, "cursor")
	report, err := host.ControlMigration(ctx, "inspect", plan, false, "")
	must(t, err)
	if len(report.Blockers) != 1 || report.Blockers[0].ID != string(runTwo) {
		t.Fatalf("in-flight execution was not inventoried: %+v", report.Blockers)
	}
	_, err = host.ControlMigration(ctx, "migrate", plan, true, report.SourceSHA256)
	requireCode(t, err, ports.ErrBusy)
	assertNoMigrationTarget(t, plan)
	runtime := f.claim(t, taskTwo, runTwo)
	running, err = f.store.Task(ctx, taskTwo)
	must(t, err)
	_, err = f.store.SettleRun(ctx, ports.RunOutcome{Run: runtime, ExpectedRevision: running.Revision, State: "blocked"})
	must(t, err)
	agyID := ports.TaskID("task-00000000000000000000000000000004")
	agyRun := ports.RunID("run-00000000000000000000000000000004")
	createMigrationTask(t, f, agyID, agyRun, "agy")
	claimed := f.claim(t, agyID, agyRun)
	agy, err := f.store.Task(ctx, agyID)
	must(t, err)
	_, err = f.store.SettleRun(ctx, ports.RunOutcome{Run: claimed, ExpectedRevision: agy.Revision, State: "blocked"})
	must(t, err)
	followID := ports.TaskID("task-00000000000000000000000000000006")
	_, err = f.store.CreateTask(ctx, ports.TaskCreation{Task: ports.TaskRecord{Summary: ports.TaskSummary{Task: ports.TaskBinding{ID: followID,
		Kind: ports.StandaloneTask, Repository: f.repo}}, Spec: acceptedSpec}, Followup: &ports.FollowupIntent{After: taskTwo,
		Run: ports.RunID("run-00000000000000000000000000000006"), Version: "historical-runtime", Spec: acceptedSpec.Digest, Repo: f.repo.Key, Root: f.repo.Root}})
	must(t, err)
	followReport, err := host.ControlMigration(ctx, "inspect", plan, false, "")
	must(t, err)
	assertMigrationBlocker(t, followReport, "old-desktop/tasks:queued_followup", string(followID))
	_, err = host.ControlMigration(ctx, "migrate", plan, true, followReport.SourceSHA256)
	requireCode(t, err, ports.ErrBusy)
	assertNoMigrationTarget(t, plan)
	localDB := openSQLite(t, f.path)
	_, err = localDB.ExecContext(ctx, `DELETE FROM events WHERE task_id=?`, followID)
	must(t, err)
	_, err = localDB.ExecContext(ctx, `DELETE FROM tasks WHERE id=?`, followID)
	must(t, err)
	_, err = f.store.CommitDrain(ctx, "@local", ports.Drain)
	must(t, err)
	parentDB := openSQLite(t, sqlite.ParentPath(f.path))
	_, err = parentDB.ExecContext(ctx, `UPDATE workflows SET state_json=json_set(state_json,'$.nodes.prepare.run_id',?) WHERE id=?`, runTwo, graphBefore.Task.ID)
	must(t, err)
	broken, err := host.ControlMigration(ctx, "inspect", plan, false, "")
	must(t, err)
	assertMigrationBlocker(t, broken, "missing_workflow_member_execution", string(record.StableTaskID(graphBefore.Task.ID, "prepare")))
	_, err = host.ControlMigration(ctx, "migrate", plan, true, broken.SourceSHA256)
	requireCode(t, err, ports.ErrBusy)
	assertNoMigrationTarget(t, plan)
	_, err = parentDB.ExecContext(ctx, `UPDATE workflows SET state_json=json_remove(state_json,'$.nodes.prepare.run_id') WHERE id=?`, graphBefore.Task.ID)
	must(t, err)
	_, err = parentDB.ExecContext(ctx, `UPDATE workflows SET state_json=json_set(state_json,'$.nodes.prepare.history',
		json_array(json_object('generation',0,'run_id',?))) WHERE id=?`, runTwo, graphBefore.Task.ID)
	must(t, err)
	broken, err = host.ControlMigration(ctx, "inspect", plan, false, "")
	must(t, err)
	assertMigrationBlocker(t, broken, "missing_workflow_member_execution", string(record.StableTaskID(graphBefore.Task.ID, "prepare"))+":"+string(runTwo))
	_, err = parentDB.ExecContext(ctx, `UPDATE workflows SET state_json=json_set(state_json,'$.nodes.prepare.history',json('[]')) WHERE id=?`, graphBefore.Task.ID)
	must(t, err)

	planPath := filepath.Join(filepath.Dir(f.root), "desktop-plan.json")
	encoded, err := json.Marshal(plan)
	must(t, err)
	must(t, os.WriteFile(planPath, encoded, 0600))
	inventory := migrationCLI(t, "inspect", planPath)
	if len(inventory.Mappings) != 10 || len(inventory.Blockers) != 0 || inventory.Source["old-desktop/tasks"].Tables["runs"].Rows != 5 {
		t.Fatalf("unexpected source accounting: %+v", inventory)
	}
	rawSource, err := os.ReadFile(f.path)
	must(t, err)

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := host.ControlMigration(cancelled, "migrate", plan, true, inventory.SourceSHA256); err == nil {
		t.Fatal("cancelled migration unexpectedly published a candidate")
	}
	assertNoMigrationTarget(t, plan)
	first := migrationCLI(t, "migrate", planPath, "--offline", "--expect", string(inventory.SourceSHA256))
	if first.State != "ready" || first.Target["controller"].Tables["tasks"].Rows != 5 ||
		first.Target["controller"].Tables["workflow_tasks"].Rows != 4 ||
		first.Target["tasks"].Tables["checks"] != inventory.Source["old-desktop/tasks"].Tables["checks"] ||
		first.Target["tasks"].Tables["events"] != inventory.Source["old-desktop/tasks"].Tables["events"] {
		t.Fatalf("candidate reconciliation failed: %+v", first)
	}
	second := migrationCLI(t, "migrate", planPath, "--offline", "--expect", string(inventory.SourceSHA256))
	if second.State != "verified" || !reflect.DeepEqual(first.Target, second.Target) {
		t.Fatal("retry changed the target")
	}
	rollback := migrationCLI(t, "rollback", planPath, "--offline")
	if rollback.State != "rollback_ready" {
		t.Fatalf("clean rollback: %+v", rollback)
	}
	t.Logf("desktop source=%s mappings=%d tasks=%d workflow_tasks=%d retry=%s rollback=%s",
		inventory.SourceSHA256, len(inventory.Mappings), first.Target["controller"].Tables["tasks"].Rows,
		first.Target["controller"].Tables["workflow_tasks"].Rows, second.State, rollback.State)
	candidateDB := openSQLite(t, filepath.Join(plan.Target.Directory, "data", "v2", "local-controller", "controller.db"))
	var retainedInput string
	must(t, candidateDB.QueryRowContext(ctx, `SELECT record FROM task_inputs WHERE task=? AND revision=1`, taskOne).Scan(&retainedInput))
	_, err = candidateDB.ExecContext(ctx, `UPDATE task_inputs SET record=json_set(record,'$.text','corrupt payload') WHERE task=? AND revision=1`, taskOne)
	must(t, err)
	_, err = host.ControlMigration(ctx, "verify", plan, true, "")
	requireCode(t, err, ports.ErrStateCorrupt)
	_, err = candidateDB.ExecContext(ctx, `UPDATE task_inputs SET record=? WHERE task=? AND revision=1`, retainedInput, taskOne)
	must(t, err)
	after, err := os.ReadFile(f.path)
	must(t, err)
	if !bytes.Equal(rawSource, after) {
		t.Fatal("source SQLite file changed during migration")
	}

	// Ordinary CLI and controller reads use the candidate's authority. Old
	// addresses are resolved through the same grants before reading evidence.
	t.Setenv("ATO_HOME", filepath.Join(plan.Target.Directory, "data"))
	layout := host.LayoutFromEnv()
	execBinding := filepath.Join(layout.StateRoot, "migration-execution-root.json")
	bindBytes, err := os.ReadFile(execBinding)
	must(t, err)
	must(t, os.Remove(execBinding))
	_, err = host.ControlMigration(ctx, "verify", plan, true, "")
	requireCode(t, err, ports.ErrBindingChanged)
	_, err = host.Bootstrap(ctx)
	requireCode(t, err, ports.ErrBindingChanged)
	wrong, err := json.Marshal(filepath.Dir(f.root))
	must(t, err)
	must(t, os.WriteFile(execBinding, wrong, 0600))
	_, err = host.Bootstrap(ctx)
	requireCode(t, err, ports.ErrBindingChanged)
	must(t, os.WriteFile(execBinding, bindBytes, 0600))
	settingsPath := filepath.Join(layout.StateRoot, "settings.json")
	settingsBytes, err := os.ReadFile(settingsPath)
	must(t, err)
	must(t, os.WriteFile(settingsPath, []byte(`{}`), 0600))
	_, err = host.ControlMigration(ctx, "rollback", plan, true, "")
	requireCode(t, err, ports.ErrBindingChanged)
	must(t, os.WriteFile(settingsPath, settingsBytes, 0600))
	svc, err := host.Bootstrap(ctx)
	must(t, err)
	defer svc.Close()
	var out bytes.Buffer
	_, err = svc.App.Submit(ctx, auth.LocalCaller(), ports.SubmitRequest{SpecSource: ports.SpecSource{RawSpec: raw, LocalRepoPath: f.repo.Root},
		Key: new(ports.RequestKey("denied-migration-submission"))})
	requireCode(t, err, ports.ErrForbidden)
	if svc.Executor.ActionPolicy.Decide(ports.PolicyHostCheck) != ports.PolicyDeny || svc.App.ActionPolicy.Decide(ports.PolicyGitPublication) != ports.PolicyAsk {
		t.Fatal("the booted candidate lost its host check or publication policy")
	}
	status := cli.Run(ctx, cli.Options{Out: &out, Err: &out, Host: svc, Gateway: svc.Gateway}, []string{"status", "old-desktop:" + string(taskOne)})
	if status != 0 {
		t.Fatalf("qualified CLI link failed: %s", out.Bytes())
	}
	res := decode[envelope.Result](t, out.Bytes())
	requireReply(t, res, "")
	requireReply(t, svc.Gateway.Call(ctx, auth.LocalCaller(), ports.OpStatus, map[string]any{"task_id": string(graphBefore.Task.ID)}), "")
	for _, granted := range []bool{true, false} {
		principal := auth.Principal{Name: "historical-reader", Authority: ports.LocalAuthority,
			Scopes: map[ports.Scope]bool{ports.ScopeRead: true}, Repos: map[ports.RepoAlias]bool{"demo": granted}}
		cfg := auth.Config{Repositories: map[ports.RepoAlias]ports.Repository{"demo": f.repo}}
		call := auth.WithPrincipal(auth.WithConfig(ctx, cfg), principal)
		result := svc.Gateway.Call(call, auth.NetworkCaller(principal, ports.OriginREST, ports.LocalAuthority), ports.OpStatus,
			map[string]any{"source": "old-desktop", "task_id": string(acceptedID)})
		if granted {
			requireReply(t, result, "")
		} else {
			requireReply(t, result, ports.ErrNotFound)
		}
	}
	connection, err := svc.OpenLocalController(ctx)
	must(t, err)
	candidate, err := connection.Store.ClusterTask(ctx, taskOne)
	must(t, err)
	if candidate.Task.Owner != "@local" || candidate.Placement.LocalTaskID != taskOne || candidate.Status != "waiting_input" {
		t.Fatalf("wrong standalone binding or status: %+v", candidate.Task)
	}
	for _, id := range []ports.TaskID{taskTwo, agyID} {
		legacy, err := connection.Store.ClusterTask(ctx, id)
		must(t, err)
		if legacy.Task.Owner != "@local" {
			t.Fatalf("local historical task %s lost the OS operator", id)
		}
	}
	muted, err := connection.Store.TaskFailureMuted(ctx, taskOne)
	must(t, err)
	if !muted {
		t.Fatal("historical failure notification policy was lost")
	}
	history, err := connection.Store.TaskHistorySummary(ctx, acceptedID, nil)
	must(t, err)
	if history == nil || !history.Archived || history.Intent == nil || history.Intent.ID != superseded.ID || history.Intent.By != taskOne {
		t.Fatalf("archive or replacement history was lost: %+v", history)
	}
	trace, err := connection.Store.Ingress().ReadIngress(ctx, ingressID)
	must(t, err)
	if trace.Principal != admission.Principal || trace.Authority != admission.Authority || trace.TaskID != taskOne || trace.RunID != runOne {
		t.Fatalf("historical ingress binding was lost: %+v", trace)
	}
	graph, err := connection.Store.Parent(ctx, graphBefore.Task.ID)
	must(t, err)
	if graph.Task.Owner != graphBefore.Task.Owner || graph.Definition.Children[2].DependsOn[0] != "prepare" ||
		graph.Children[2].Task.ID != graphBefore.Children[2].Task.ID || len(graph.Graph) != 1 ||
		graph.Graph[0].Receipt.Digest != graphReceipt.Digest {
		t.Fatalf("workflow topology or attribution changed: %+v", graph.Children)
	}
	byRun, err := connection.Store.LifecycleRunTask(ctx, acceptedRun)
	must(t, err)
	if byRun != acceptedID {
		t.Fatalf("historical run linked to %s", byRun)
	}
	dag, found, err := connection.Store.MigratedDAGHistory(ctx, graphBefore.Task.ID, "", nil, 0, 10)
	must(t, err)
	if !found || len(dag.Entries) == 0 || dag.Entries[0].TaskID != graphBefore.Task.ID {
		t.Fatalf("historical DAG events differ: %+v", dag)
	}
	prefix, err := connection.Store.ClusterInputs(ctx, taskOne)
	must(t, err)
	if len(prefix) != 1 || prefix[0].ID != material.ID {
		t.Fatalf("controller input prefix was lost: %+v", prefix)
	}
	runtimeStatus, err := connection.Store.RuntimeInventory(ctx)
	must(t, err)
	nodeDraining, err := svc.Local.IsDraining(ctx)
	must(t, err)
	sourceDraining, err := f.store.IsDraining(ctx)
	must(t, err)
	if !runtimeStatus.Draining || nodeDraining || !sourceDraining {
		t.Fatal("the original drain gate was not transferred to the new controller")
	}
	must(t, connection.Close())
	completed, err := svc.Local.Task(ctx, acceptedID)
	must(t, err)
	if completed.Product == nil || completed.Product.ID != accepted.Product.ID || completed.Acceptance == nil ||
		!bytes.Equal(completed.Acceptance.Detail, approval.Detail) || completed.Worktree == nil || completed.Worktree.Path != checkout.Path {
		t.Fatal("historical product, approval or checkout reference changed")
	}
	stored, err := svc.Local.StoredInputs(ctx, taskOne)
	must(t, err)
	if len(stored) != 1 || stored[0].ID != material.ID {
		t.Fatalf("input prefix was lost: %+v", stored)
	}
	pending, err := svc.Local.Question(ctx, question.ID)
	must(t, err)
	if pending.State != "open" {
		t.Fatalf("question was consumed during migration: %+v", pending)
	}
	samples, err := svc.Local.BoardObservations(ctx, "")
	must(t, err)
	if len(samples) == 0 || samples[0].TaskID != taskOne || len(samples[0].Questions) != 1 || samples[0].Questions[0].ID != question.ID {
		t.Fatalf("node board observation omitted the migrated question: %+v", samples)
	}
	answer := map[string]any{"source": "old-desktop", "task_id": string(taskOne), "question_id": string(question.ID),
		"answer": "Continue this isolated rehearsal", "request_id": "historical-answer"}
	requireReply(t, svc.Gateway.Call(ctx, auth.LocalCaller(), ports.OpAnswer, answer), ports.ErrUsage)
	out.Reset()
	status = cli.Run(ctx, cli.Options{Out: &out, Err: &out, Host: svc, Gateway: svc.Gateway}, []string{"accept", "old-desktop:" + string(pendingID)})
	if status == 0 {
		t.Fatal("bare historical acceptance was admitted")
	}
	requireReply(t, decode[envelope.Result](t, out.Bytes()), ports.ErrUsage)
	remigrate := host.ControlMigrationPlan{Version: 1, Source: host.ControlMigrationSource{Kind: "sqlite", ID: "previous-migration", Home: layout.Home},
		Target: host.ControlMigrationTarget{Directory: filepath.Join(filepath.Dir(f.root), "next-candidate")}}
	recheck, err := host.ControlMigration(ctx, "inspect", remigrate, false, "")
	must(t, err)
	if len(recheck.Blockers) != 0 {
		t.Fatalf("already migrated history did not reconcile: %+v", recheck.Blockers)
	}
	_, err = host.ControlMigration(ctx, "migrate", remigrate, true, recheck.SourceSHA256)
	must(t, err)
	requireReply(t, svc.Gateway.Call(ctx, auth.LocalCaller(), ports.OpRuntimeDrain, map[string]any{
		"mode": "open", "request_id": "reopen-target",
	}), "")
	answer["occurrence_id"] = question.Occurrence.ID
	requireReply(t, svc.Gateway.Call(ctx, auth.LocalCaller(), ports.OpAnswer, answer), "")
	cp, err := svc.OpenLocalController(ctx)
	must(t, err)
	defer cp.Close()
	live, err := cp.Store.ClusterTask(ctx, taskOne)
	must(t, err)
	view, err := cp.Node.Runtime.InspectStandalone(ctx, live)
	if err != nil {
		row, readErr := svc.Local.Task(ctx, taskOne)
		must(t, readErr)
		bound := live.Task
		owner, ownerErr := svc.Local.MigratedExecutionOwner(ctx, bound)
		_, _, hostErr := svc.Runtime.Inspect(ctx, bound)
		t.Fatalf("inspect through production node runtime: %v (migrated=%t, owner=%q want=%q, owner read=%v, spec=%t, repo=%t, intra-node=%v)",
			err, live.MigratedHistory, owner, live.Task.Owner, ownerErr, row.Spec.Digest == live.Spec.Digest,
			row.Spec.Repo.Root == live.Spec.Repo.Root && row.Spec.Repo.Key == live.Spec.Repo.Key, hostErr)
	}
	if view.Task.Task.ID != taskOne {
		t.Fatal("node runtime returned the wrong task")
	}
	latestInputs, err := cp.Store.ClusterInputs(ctx, taskOne)
	must(t, err)
	if err := cp.Node.Runtime.SyncStandalone(ctx, live, latestInputs, ports.TaskLease{}); err != nil {
		t.Fatalf("synchronize migrated inputs through production node runtime: %v", err)
	}
	if cp.Node.Repositories[live.Placement.Repo] != live.Spec.Repo {
		t.Fatalf("registered repository differs from task placement: alias=%s, registered=%t", live.Placement.Repo, cp.Node.Repositories[live.Placement.Repo].Alias != "")
	}
	for deadline := time.Now().Add(4 * time.Second); time.Now().Before(deadline); {
		_, err = cp.Scheduler.TickTask(ctx, taskOne)
		must(t, err)
		pending, err = svc.Local.Question(ctx, question.ID)
		must(t, err)
		if pending.State == "answered" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if pending.State != "answered" || pending.Decision == nil || pending.Decision.Occurrence.ID != question.Occurrence.ID {
		commands, err := cp.Store.CommandHistory(ctx, taskOne, ports.InputPage{})
		must(t, err)
		for _, cmd := range commands.Items {
			t.Logf("answer command %s %s %s", cmd.Kind, cmd.State, cmd.Result)
		}
		state, err := cp.Store.ClusterTask(ctx, taskOne)
		must(t, err)
		if state.Fault != nil {
			t.Logf("controller fault: %s", *state.Fault)
		}
		t.Fatalf("bound answer did not persist its decision receipt: state=%s", pending.State)
	}
	requireReply(t, svc.Gateway.Call(ctx, auth.LocalCaller(), ports.OpAccept, map[string]any{
		"source": "old-desktop", "task_id": string(pendingID), "occurrence_id": acceptance.ID, "request_id": "finish-historical-acceptance",
	}), "")
	_, err = cp.Scheduler.TickTask(ctx, pendingID)
	must(t, err)
	approved, err := svc.Local.Task(ctx, pendingID)
	must(t, err)
	if approved.Acceptance == nil || approved.Product == nil || approved.Product.ID != awaiting.Product.ID {
		t.Fatal("the migrated CLI product did not receive bound acceptance")
	}
	requireReply(t, svc.Gateway.Call(ctx, auth.LocalCaller(), ports.OpInputAdd, map[string]any{
		"task_id": string(taskOne), "text": "target-only synthetic write", "request_id": "target-only",
	}), "")
	_, err = host.ControlMigration(ctx, "rollback", plan, true, "")
	requireCode(t, err, ports.ErrStaleRequest)

	bad := filepath.Join(filepath.Dir(f.root), "corrupt")
	must(t, os.Mkdir(bad, 0700))
	must(t, os.WriteFile(filepath.Join(bad, "tasks.db"), []byte("invalid historical ledger"), 0600))
	plan.Source.Home = bad
	plan.Target.Directory = filepath.Join(filepath.Dir(f.root), "rejected")
	_, err = host.ControlMigration(ctx, "inspect", plan, false, "")
	requireCode(t, err, ports.ErrStateCorrupt)
	assertNoMigrationTarget(t, plan)
}

func createMigrationTask(t *testing.T, f *localFixture, id ports.TaskID, run ports.RunID, origin string) ports.TaskRecord {
	t.Helper()
	binding := ports.TaskBinding{ID: id, Repository: f.repo, Kind: ports.StandaloneTask}
	spec := fixtureWorkerSpec("0000000000000000000000000000000000000001")
	spec.Repo = f.repo
	worktree := ports.Worktree{Task: binding, Path: filepath.Join(f.root, string(id)), Ref: "ato/" + string(id), Base: spec.Base}
	row, err := f.store.CreateTask(f.ctx, ports.TaskCreation{Task: ports.TaskRecord{Summary: ports.TaskSummary{Task: binding},
		Spec: spec, Worktree: &worktree, Origin: ports.SubmissionOrigin{Kind: origin}}, Run: &ports.RunPreparation{Task: binding, RunID: run, Kind: ports.RunInitial, Frozen: spec}})
	must(t, err)
	return row
}

func migrationCLI(t *testing.T, action, path string, flags ...string) host.ControlMigrationReport {
	t.Helper()
	var out bytes.Buffer
	args := append([]string{"system", "control-migration", action, "--plan", path}, flags...)
	code, handled := cli.RunStandalone(t.Context(), cli.Options{Out: &out, Err: &out}, args)
	if code != 0 || !handled {
		t.Fatalf("migration %s failed: %s", action, out.Bytes())
	}
	return decode[host.ControlMigrationReport](t, decode[envelope.Result](t, out.Bytes()).Data)
}

func assertNoMigrationTarget(t *testing.T, p host.ControlMigrationPlan) {
	t.Helper()
	if _, err := os.Lstat(p.Target.Directory); !os.IsNotExist(err) {
		t.Fatalf("failed attempt published target: %v", err)
	}
}

type migrationController interface {
	ports.ControllerAuthority
	cluster.NodeAuthority
	BindNodeHeartbeat(context.Context, ports.NodeObservation, []ports.Repository, ports.SHA256) error
	ClaimGraphRepair(context.Context, ports.TaskID, ports.OwnerID, time.Duration) (ports.TaskLease, error)
	ReleaseParent(context.Context, ports.TaskLease) error
}

func testSingleControlControllerMigration(t *testing.T, shared bool) {
	f := newLocal(t)
	root := f.root
	ctx := t.Context()
	t.Setenv("ATO_HOME", root)
	nodeLayout := host.LayoutFromEnv()
	must(t, sqlite.InitializeNode(ctx, nodeLayout.NodeJournalDB))
	codec := contract.Codec{Exec: platform.Executor{}, ATOHome: filepath.Join(root, "ato")}
	journal, err := sqlite.OpenNode(ctx, nodeLayout.NodeJournalDB, codec, false)
	must(t, err)
	defer journal.Close()
	binding, err := journal.BindNode(ctx, "fixture", "edge")
	must(t, err)

	git := initGitFixture(t, f)
	repo := f.repo
	git(repo.Root, "commit", "--allow-empty", "-m", "historical controller checkout")
	base := ports.GitOID(git(repo.Root, "rev-parse", "HEAD"))
	raw, err := contract.Encode(map[string]any{"schema_version": 1, "repo": repo.Alias, "base_ref": base,
		"worker_contract": map[string]any{"objective": "retain a historical run", "scope": "fixture checkout", "authorization": "synthetic",
			"acceptance": []map[string]any{{"id": "review", "kind": "manual", "description": "Review result"}}}})
	must(t, err)
	spec, err := codec.NormalizeTask(ctx, ports.SpecNormalization{Repository: repo, Source: ports.SpecSource{RawSpec: raw, RepoAlias: repo.Alias}})
	must(t, err)

	token := contract.SHA256([]byte("private fixture node token"))
	nodes := map[ports.NodeID]postgres.NodeConfig{"edge": {Capacity: 1, TokenSHA: token, Repositories: []ports.RepoAlias{repo.Alias}}}
	wire, err := json.Marshal(map[string]any{"nodes": nodes, "principals": map[string]any{"owner": map[string]any{
		"scopes": []ports.Scope{ports.ScopeRead, ports.ScopeControl}, "grants": map[ports.NodeID][]ports.RepoAlias{"edge": {repo.Alias}},
	}}})
	must(t, err)
	policy, err := contract.CanonicalJSON(wire)
	must(t, err)
	plan := host.ControlMigrationPlan{Version: 1,
		Source: host.ControlMigrationSource{ID: "old-control", Kind: "sqlite", SQLite: filepath.Join(filepath.Dir(root), "source.db")},
		Target: host.ControlMigrationTarget{Directory: filepath.Join(filepath.Dir(root), "candidate")},
		Nodes:  []host.ControlMigrationNode{{ID: "old-edge", Home: nodeLayout.Home}},
	}
	var control migrationController
	var postgresTarget *url.URL
	var sourcePool *pgxpool.Pool
	if shared {
		pool, pgctx := privatePostgres(t)
		sourcePool = pool
		ctx = pgctx
		_, err := pool.Exec(ctx, "CREATE DATABASE migration_candidate")
		must(t, err)
		_, err = pool.Exec(ctx, "CREATE ROLE migration_reader LOGIN")
		must(t, err)
		source := pool.Config().ConnString()
		target, err := url.Parse(source)
		must(t, err)
		target.Path = "/migration_candidate"
		postgresTarget = target
		t.Setenv("ATO_FIXTURE_MIGRATION_SOURCE", source)
		t.Setenv("ATO_FIXTURE_MIGRATION_TARGET", target.String())
		plan.Source.Kind, plan.Source.SQLite, plan.Source.DSNEnv = "postgres", "", "ATO_FIXTURE_MIGRATION_SOURCE"
		plan.Target.DSNEnv = "ATO_FIXTURE_MIGRATION_TARGET"
		control = initPostgresController(t, ctx, pool, binding.Cluster, nodes, policy)
	} else {
		store := &sqlite.Controller{Path: plan.Source.SQLite, Cluster: binding.Cluster, Policy: policy, Codec: codec}
		_, err := store.Initialize(ctx)
		must(t, err)
		must(t, store.Open(ctx))
		defer store.Close()
		control = store
	}
	env := schedulerRuntime(t, f, codec)
	f.queries.Git = env.repository
	f.app.NodeStore = true
	binary, err := os.Executable()
	must(t, err)
	executable := filepath.Join(root, "runner")
	must(t, os.WriteFile(executable, []byte("#!/bin/sh\nexec '"+strings.ReplaceAll(binary, "'", "'\\''")+"' -test.run='^TestSchedulerExecutor$' -- \"$@\"\n"), 0700))
	must(t, os.WriteFile(filepath.Join(root, "worker-blocked"), nil, 0600))
	identity, err := (platform.Inspector{}).Identify(ctx, os.Getpid())
	must(t, err)
	f.process.self, f.process.children = &identity, platform.Inspector{}
	launcher := &runtime.Launcher{Rows: f.store, Runs: f.store, Inspector: platform.Inspector{}, Locks: platform.Locks{},
		RuntimeRoot: filepath.Join(root, "runtime"), Executable: executable, Environment: []string{"HOME=" + root, "PATH=/usr/bin:/bin:/opt/homebrew/bin"}}
	execution := &cluster.Node{Binding: binding, Authority: control, Journal: journal, Codec: codec, Repositories: f.queries.Repos,
		Runtime: cluster.LocalNodeRuntime{Store: f.store, Journal: journal, Git: env.repository, Launcher: launcher,
			Host: &host.RuntimeHost{App: f.app, Queries: f.queries, Node: &binding}}}
	now := time.Now().UTC()
	observation := ports.NodeObservation{Binding: binding, Capacity: 1, ObservedAt: &now, Ready: true, Current: true,
		Repositories: []ports.RepoAlias{repo.Alias}, Runtime: &ports.RuntimeInstance{Binding: &binding,
			Declaration: ports.RuntimeDeclaration{Policy: ports.ObserverOnly, Handover: ports.RuntimeHandoverVersion}}}
	execution.Observation = func(context.Context) (ports.NodeObservation, error) { return observation, nil }
	must(t, control.BindNodeHeartbeat(ctx, observation, []ports.Repository{repo}, token))
	business := ports.TaskBinding{ID: taskOne, Repository: repo, Kind: ports.StandaloneTask, Node: &binding}
	admitted, err := control.AdmitCommand(ctx, ports.ClusterAdmission{Kind: ports.CommandSubmit, Task: business,
		Request: ports.RequestIntent{Caller: ports.Caller{Principal: "owner"}, Operation: ports.OpSubmit, Key: "legacy-request", Digest: contract.SHA256([]byte("legacy admission"))},
		Frozen:  &ports.ClusterTask{Task: business, Placement: ports.Placement{Node: binding, Repo: repo.Alias, LocalTaskID: taskTwo}, Spec: spec, RawSpec: raw}})
	must(t, err)
	if shared {
		for _, key := range []ports.RequestKey{"fixture-material-one", "fixture-material-two"} {
			_, err := control.AppendClusterInput(ctx, admitted.Task, ports.RequestIntent{Caller: ports.Caller{Principal: "owner", Authority: ports.ClusterAuthority, Origin: ports.OriginCLI},
				Operation: ports.OpInputAdd, Key: key, Digest: contract.SHA256([]byte(key))},
				ports.InputAddRequest{Mutation: ports.Mutation{Key: &key}, Text: string(key)})
			must(t, err)
		}
	}
	report, err := host.ControlMigration(ctx, "inspect", plan, false, "")
	must(t, err)
	if len(report.Blockers) == 0 {
		t.Fatal("queued controller command was not inventoried")
	}
	scheduler := cluster.Scheduler{Authority: control, Nodes: execution, Owner: "fixture-scheduler", LeaseDuration: time.Minute, RPCTimeout: 10 * time.Second}
	var executionRun ports.RunID
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); {
		_, err := scheduler.Tick(ctx)
		must(t, err)
		saved, err := control.ClusterTask(ctx, taskOne)
		must(t, err)
		run, err := journal.LastRun(ctx, taskOne)
		must(t, err)
		if run != nil && !saved.Placement.Reserved && saved.Snapshot != nil {
			executionRun = *run
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if executionRun == "" {
		saved, err := control.ClusterTask(ctx, taskOne)
		must(t, err)
		t.Fatalf("real execution did not settle: status=%s fault=%v", saved.Status, saved.Fault)
	}
	commandHistory, err := control.CommandHistory(ctx, taskOne, ports.InputPage{})
	must(t, err)
	if len(commandHistory.Items) != 1 || commandHistory.Items[0].ID != admitted.Command.ID || commandHistory.Items[0].State != ports.CommandAcknowledged {
		t.Fatalf("missing controller acknowledgement: %+v", commandHistory)
	}
	completed, err := control.ClusterTask(ctx, taskOne)
	must(t, err)
	entry, err := journal.ReadCommand(ctx, ports.NodeFence{Binding: binding, TaskID: taskOne, Version: admitted.Command.Version,
		Epoch: *completed.Task.ControlEpoch}, admitted.Command)
	must(t, err)
	if entry == nil || entry.State != ports.EffectApplied || entry.RunID == nil || *entry.RunID != executionRun {
		t.Fatalf("node command receipt did not retain the same run: %+v", entry)
	}
	ack := decode[struct {
		LocalTaskID ports.TaskID `json:"local_task_id"`
		RunID       ports.RunID  `json:"run_id"`
	}](t, decode[envelope.Result](t, entry.Receipt).Data)
	if ack.LocalTaskID != taskTwo || ack.RunID != executionRun {
		t.Fatalf("wrong local task or run in node receipt: %+v", ack)
	}
	if _, err := os.Stat(filepath.Join(root, "claimed-"+string(executionRun))); err != nil {
		t.Fatalf("offline worker did not execute the run: %v", err)
	}
	staleHome := t.TempDir()
	staleHome, err = filepath.EvalSymlinks(staleHome)
	must(t, err)
	must(t, sqlite.InitializeLocal(ctx, filepath.Join(staleHome, "tasks.db")))
	staleJournal := filepath.Join(staleHome, "cluster-node", "node-journal.db")
	must(t, os.MkdirAll(filepath.Dir(staleJournal), 0700))
	must(t, sqlite.BackupLedger(ctx, nodeLayout.NodeJournalDB, staleJournal))
	stalePlan := plan
	stalePlan.Nodes = []host.ControlMigrationNode{{ID: "old-edge", Home: staleHome}}
	staleReport, err := host.ControlMigration(ctx, "inspect", stalePlan, false, "")
	must(t, err)
	assertMigrationBlocker(t, staleReport, "missing_node_execution", "old-edge:"+string(taskOne)+":"+string(executionRun))
	_, err = host.ControlMigration(ctx, "migrate", stalePlan, true, staleReport.SourceSHA256)
	requireCode(t, err, ports.ErrBusy)
	assertNoMigrationTarget(t, stalePlan)
	checkMigrationReplicaBarriers(t, plan, f, binding, executionRun)

	oldLink := map[string]map[ports.TaskID]ports.TaskID{"earlier-edge": {taskTwo: taskOne}}
	if shared {
		must(t, postgres.WriteMigrationLinks(ctx, sourcePool, oldLink))
	} else {
		must(t, sqlite.WriteMigrationLinks(ctx, plan.Source.SQLite, oldLink))
	}

	report, err = host.ControlMigration(ctx, "inspect", plan, false, "")
	must(t, err)
	if len(report.Blockers) != 0 || len(report.Mappings) != 2 || !report.Mappings[1].Replica ||
		report.Mappings[1].Task != taskOne || report.Mappings[1].Old != taskTwo || report.Mappings[1].Owner != "owner" {
		t.Fatalf("wrong replica mapping: %+v blockers=%+v", report.Mappings, report.Blockers)
	}
	if shared {
		denied := *postgresTarget
		denied.User = url.User("migration_reader")
		t.Setenv(plan.Target.DSNEnv, denied.String())
		prepared, err := host.ControlMigration(ctx, "migrate", plan, true, report.SourceSHA256)
		requireCode(t, err, ports.ErrClusterUnavailable)
		if prepared.State != "prepared" || prepared.Archive == "" {
			t.Fatalf("failed restore did not leave a recoverable archive: %+v", prepared)
		}
		t.Setenv(plan.Target.DSNEnv, postgresTarget.String())
		// Simulate an interruption after the restore transaction but before
		// ready publication. The prepared directory remains the recovery point.
		must(t, postgres.RestoreControlMigration(ctx, postgresTarget.String(), filepath.Join(plan.Target.Directory, "controller.dump")))
		candidate, err := pgxpool.New(ctx, postgresTarget.String())
		must(t, err)
		defer candidate.Close()
		var firstInput string
		must(t, candidate.QueryRow(ctx, `SELECT record::text FROM ato_cluster.task_inputs WHERE task_id=$1 AND revision=1`, taskOne).Scan(&firstInput))
		_, err = candidate.Exec(ctx, `DELETE FROM ato_cluster.task_inputs WHERE task_id=$1 AND revision=1`, taskOne)
		must(t, err)
		_, err = host.ControlMigration(ctx, "migrate", plan, true, report.SourceSHA256)
		requireCode(t, err, ports.ErrBindingChanged)
		_, err = candidate.Exec(ctx, `INSERT INTO ato_cluster.task_inputs(task_id, revision, record) VALUES($1,1,$2::jsonb)`, taskOne, firstInput)
		must(t, err)
		_, err = candidate.Exec(ctx, `DELETE FROM ato_cluster.legacy_task_links WHERE source='earlier-edge'`)
		must(t, err)
		_, err = host.ControlMigration(ctx, "migrate", plan, true, report.SourceSHA256)
		requireCode(t, err, ports.ErrStaleRequest)
		must(t, postgres.WriteMigrationLinks(ctx, candidate, oldLink))
		_, err = candidate.Exec(ctx, `CREATE TABLE ato_cluster.extra_migration_test (id integer); INSERT INTO ato_cluster.extra_migration_test VALUES (1)`)
		must(t, err)
		_, err = host.ControlMigration(ctx, "migrate", plan, true, report.SourceSHA256)
		requireCode(t, err, ports.ErrStaleRequest)
		_, err = candidate.Exec(ctx, `DROP TABLE ato_cluster.extra_migration_test`)
		must(t, err)
	}
	final, err := host.ControlMigration(ctx, "migrate", plan, true, report.SourceSHA256)
	must(t, err)
	if final.State != "ready" || len(final.Target["controller"].Tasks) != 1 || final.Target["controller"].Tasks[0].Owner != "owner" {
		t.Fatalf("candidate authority wrong: %+v", final)
	}
	if final.Target["controller"].Runs[executionRun] != taskOne || final.Source["old-edge/tasks"].Runs[executionRun] != taskTwo ||
		final.Source["old-edge/node"].Tables["commands"].Rows != 1 {
		t.Fatal("source, candidate and recorded node command do not account for the same execution")
	}
	links := final.Target["controller"].Links
	if links["earlier-edge"][taskTwo] != taskOne || links["old-edge"][taskTwo] != taskOne {
		t.Fatal("the candidate lost an old or newly reconciled address")
	}
	verified, err := host.ControlMigration(ctx, "verify", plan, true, "")
	must(t, err)
	if verified.State != "verified" {
		t.Fatalf("verify = %+v", verified)
	}
	rollback, err := host.ControlMigration(ctx, "rollback", plan, true, "")
	must(t, err)
	if rollback.State != "rollback_ready" || rollback.SourceSHA256 != report.SourceSHA256 || !reflect.DeepEqual(rollback.Target, verified.Target) {
		t.Fatalf("clean controller rollback did not certify the verified candidate: %+v", rollback)
	}
	t.Logf("controller source=%s mappings=%d blockers=%d mirror=%s task=%s run=%s state=%s rollback=%s",
		report.SourceSHA256, len(report.Mappings), len(report.Blockers), taskTwo, taskOne, executionRun, verified.State, rollback.State)
	checkMigrationWorkflowHistory(t, ctx, plan, control, codec, f, env.authority, binding, spec.Base)

	// A local row with the same ID but a different spec cannot masquerade as
	// an execution mirror, even when it is presented alongside that journal.
	spoof := spec
	spoof.Document = json.RawMessage(`{"worker_contract":{"objective":"different","acceptance":[]}}`)
	spoof.Digest = contract.SHA256(spoof.Document)
	collision := ports.TaskBinding{ID: taskOne, Repository: repo, Kind: ports.StandaloneTask}
	_, err = f.store.CreateTask(ctx, ports.TaskCreation{Task: ports.TaskRecord{Summary: ports.TaskSummary{Task: collision}, Spec: spoof}})
	must(t, err)
	report, err = host.ControlMigration(ctx, "inspect", plan, false, "")
	must(t, err)
	if !reflect.DeepEqual(report.Blockers, []record.MigrationBlocker{{Kind: "task_id_conflict", ID: string(taskOne)}}) {
		t.Fatalf("same ID conflict was lost: %+v", report.Blockers)
	}
	_, err = host.ControlMigration(ctx, "rollback", plan, true, "")
	requireCode(t, err, ports.ErrBusy)
}

func checkMigrationReplicaBarriers(t *testing.T, plan host.ControlMigrationPlan, f *localFixture, binding ports.NodeBinding, run ports.RunID) {
	t.Helper()
	ctx := t.Context()
	db := openSQLite(t, f.path)
	_, err := db.ExecContext(ctx, `UPDATE tasks SET repo_key='mismatched-repository' WHERE id=?`, taskTwo)
	must(t, err)
	observed, err := host.ControlMigration(ctx, "inspect", plan, false, "")
	must(t, err)
	assertMigrationBlocker(t, observed, "node_task_binding_conflict", string(taskTwo))
	_, err = db.ExecContext(ctx, `UPDATE tasks SET repo_key=? WHERE id=?`, f.repo.Key, taskTwo)
	must(t, err)
	assertBlocked := func(report host.ControlMigrationReport, kind string) {
		t.Helper()
		assertMigrationBlocker(t, report, "old-edge/tasks:"+kind, string(taskTwo))
		_, err := host.ControlMigration(ctx, "migrate", plan, true, report.SourceSHA256)
		requireCode(t, err, ports.ErrBusy)
		assertNoMigrationTarget(t, plan)
		_, err = host.ControlMigration(ctx, "verify", plan, true, "")
		requireCode(t, err, ports.ErrBusy)
		_, err = host.ControlMigration(ctx, "rollback", plan, true, "")
		requireCode(t, err, ports.ErrBusy)
	}
	// Keep the dispatch and receipt in agreement. Only the independent run
	// or process witness (or the required frozen check manifest) contradicts it.
	var executor ports.ProcessIdentity
	must(t, db.QueryRowContext(ctx, "SELECT pid,pid_identity FROM runs WHERE id=? AND task_id=?", run, taskTwo).
		Scan(&executor.PID, &executor.Birth))
	insert := func(kind string, detail map[string]any) int64 {
		t.Helper()
		raw, err := record.JSON(detail)
		must(t, err)
		result, err := db.ExecContext(ctx, "INSERT INTO events(task_id,run_id,kind,detail_json,created_at) VALUES(?,?,?,?,?)",
			taskTwo, run, kind, raw, record.Now())
		must(t, err)
		id, err := result.LastInsertId()
		must(t, err)
		return id
	}
	checkSettlement := func(blocked bool) {
		t.Helper()
		report, err := host.ControlMigration(ctx, "inspect", plan, false, "")
		must(t, err)
		if blocked {
			assertBlocked(report, "open_dispatch")
		} else if len(report.Blockers) > 0 {
			t.Fatalf("valid dispatch settlement blocked migration: %+v", report.Blockers)
		}
	}
	// Exercise the offline worker's actual blocked run before adding any
	// verification events. Its result alone must not mask a stale executor.
	var workerOnly bool
	must(t, db.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM events WHERE task_id=?1 AND run_id=?2 AND kind='runtime_run_owner')
		AND EXISTS(SELECT 1 FROM events WHERE task_id=?1 AND run_id=?2 AND kind='worker_dispatch_resolved'
			AND json_extract(detail_json,'$.state')='applied')
		AND NOT EXISTS(SELECT 1 FROM events WHERE task_id=?1 AND run_id=?2 AND kind='verification_dispatch_open')`,
		taskTwo, run).Scan(&workerOnly))
	if !workerOnly {
		t.Fatal("expected a settled worker dispatch without verification")
	}
	checkSettlement(false)
	const setExecutor = "UPDATE runs SET pid=?,pid_identity=? WHERE id=? AND task_id=?"
	_, err = db.ExecContext(ctx, setExecutor, executor.PID+1, executor.Birth, run, taskTwo)
	must(t, err)
	checkSettlement(true)
	_, err = db.ExecContext(ctx, setExecutor, executor.PID, executor.Birth+"-stale", run, taskTwo)
	must(t, err)
	checkSettlement(true)
	_, err = db.ExecContext(ctx, setExecutor, executor.PID, executor.Birth, run, taskTwo)
	must(t, err)
	checkSettlement(false)
	// ClaimRun writes the sampling event alongside the owner. Losing the
	// owner binding must not turn this run into an older, unclaimed ledger.
	var claim ports.EventID
	must(t, db.QueryRowContext(ctx, `SELECT id FROM events WHERE task_id=?1 AND run_id=?2 AND kind='runtime_run_owner'
		AND EXISTS(SELECT 1 FROM events WHERE task_id=?1 AND run_id=?2 AND kind=?)`,
		taskTwo, run, ports.RunEnvironmentSamplingEvent).Scan(&claim))
	const bindClaim = "UPDATE events SET run_id=? WHERE id=?"
	_, err = db.ExecContext(ctx, bindClaim, nil, claim)
	must(t, err)
	checkSettlement(true)
	_, err = db.ExecContext(ctx, bindClaim, run, claim)
	must(t, err)
	checkSettlement(false)
	child := ports.ProcessIdentity{PID: 201, Birth: "migration-child"}
	for _, proof := range []string{"checks", "reviewer", "exit"} {
		opened := map[string]any{"attempt": 20, "source": "checks", "owner": executor.Birth}
		if proof == "reviewer" {
			opened["source"], opened["round"], opened["member_id"], opened["phase"] = "reviewer", 1, "a", "initial"
		}
		dispatch := insert("verification_dispatch_open", opened)
		start := insert("verification_child_started", map[string]any{"dispatch_id": dispatch, "process": child})
		finish := insert("verification_child_exited", map[string]any{"dispatch_id": dispatch, "process": child})
		result := map[string]any{"dispatch_id": dispatch, "source": opened["source"]}
		switch proof {
		case "checks":
			result["passed"] = true
		case "reviewer":
			result["round"], result["member_id"], result["phase"], result["attempt"] = 1, "a", "initial", 20
		case "exit":
			result["attempt"], result["owner"], result["executor"], result["child"], result["exit_reason"] = 20, executor.Birth, executor, child, "STOPPED"
		}
		exit := insert("verification_dispatch_resolved", result)
		checkSettlement(false)
		_, err = db.ExecContext(ctx, "UPDATE runs SET pid_identity=? WHERE id=?", executor.Birth+"-stale", run)
		must(t, err)
		checkSettlement(true)
		_, err = db.ExecContext(ctx, "UPDATE runs SET pid_identity=? WHERE id=?", executor.Birth, run)
		must(t, err)
		const changeWitness = "UPDATE events SET detail_json=json_set(detail_json,?,?) WHERE id=?"
		_, err = db.ExecContext(ctx, changeWitness, "$.process.PID", child.PID+1, start)
		must(t, err)
		checkSettlement(true)
		_, err = db.ExecContext(ctx, changeWitness, "$.process.PID", child.PID, start)
		must(t, err)
		_, err = db.ExecContext(ctx, changeWitness, "$.process.Birth", "stale", finish)
		must(t, err)
		checkSettlement(true)
		_, err = db.ExecContext(ctx, changeWitness, "$.process.Birth", child.Birth, finish)
		must(t, err)
		checkSettlement(false)
		if proof == "exit" {
			_, err = db.ExecContext(ctx, changeWitness, "$.exit_reason", "PRODUCT_CHANGED", exit)
			must(t, err)
			checkSettlement(true)
		}
		_, err = db.ExecContext(ctx, "DELETE FROM events WHERE id IN (?,?,?,?)", dispatch, start, finish, exit)
		must(t, err)
	}
	checksOpen, err := record.JSON(map[string]any{"attempt": 20, "source": "checks", "owner": executor.Birth, "owner_epoch": 7})
	must(t, err)
	for _, check := range []struct {
		event, detail, blocker string
		viaFailure             bool
	}{
		{"native_input_offered", `{"input_id":"input-fixture","turn_id":"fixture","thread_id":"fixture"}`, string(ports.ErrInputDeliveryUnknown), false},
		{"worker_dispatch_open", `{"attempt":20}`, "open_dispatch", false},
		{"verification_dispatch_open", checksOpen, "open_dispatch", false},
		{"verification_dispatch_open", `{"attempt":20,"source":"reviewer","round":1,"member_id":"a","phase":"initial"}`, "open_dispatch", false},
		{"worker_dispatch_open", `{"attempt":21}`, "open_dispatch", true},
	} {
		result, err := db.ExecContext(ctx, `INSERT INTO events(task_id,run_id,kind,detail_json,created_at) VALUES(?,?,?,?,?)`,
			taskTwo, run, check.event, check.detail, record.Now())
		must(t, err)
		id, err := result.LastInsertId()
		must(t, err)
		observed, err := host.ControlMigration(ctx, "inspect", plan, false, "")
		must(t, err)
		assertBlocked(observed, check.blocker)
		var wantEvent ports.EventID
		var wantInputs []string
		if check.blocker == "open_dispatch" {
			wantEvent = ports.EventID(id)
			resolved := strings.TrimSuffix(check.event, "_open") + "_resolved"
			invalidReceipts := []map[string]any{
				{"reconciled_event_id": id - 1},
				{"reconciled_event_id": id, "dispatch_id": id - 1},
				{"dispatch_id": id, "state": "prepared"},
				{"dispatch_id": id, "state": "unknown"},
			}
			if check.event == "verification_dispatch_open" {
				invalidReceipts = append(invalidReceipts,
					map[string]any{"dispatch_id": id, "source": "checks"},
					map[string]any{"dispatch_id": id, "source": "checks", "attempt": 20, "exit_reason": "CHECKS_FAILED", "owner": executor.Birth, "owner_epoch": 6},
					map[string]any{"dispatch_id": id, "source": "reviewer", "attempt": 20, "round": 1, "member_id": "b", "phase": "initial"},
					map[string]any{"dispatch_id": id, "source": "reviewer", "attempt": 20, "round": 1, "member_id": "a", "phase": "response"})
			}
			for _, detail := range invalidReceipts {
				raw, err := contract.Encode(detail)
				must(t, err)
				wrong, err := db.ExecContext(ctx, `INSERT INTO events(task_id,run_id,kind,detail_json,created_at)
					VALUES(?,?,?,?,?)`, taskTwo, run, resolved, string(raw), record.Now())
				must(t, err)
				wrongID, err := wrong.LastInsertId()
				must(t, err)
				observed, err = host.ControlMigration(ctx, "inspect", plan, false, "")
				must(t, err)
				assertMigrationBlocker(t, observed, "old-edge/tasks:open_dispatch", string(taskTwo))
				_, err = db.ExecContext(ctx, "DELETE FROM events WHERE id=?", wrongID)
				must(t, err)
			}
			if check.viaFailure {
				// Production recovery cites the failure, which identifies the original dispatch.
				failure, err := db.ExecContext(ctx, `INSERT INTO events(task_id,run_id,kind,detail_json,created_at)
					VALUES(?,?,'worker_failure_evidence',json_object('dispatch_id',?,'execution','unknown','attempt',21),?)`, taskTwo, run, id, record.Now())
				must(t, err)
				failureID, err := failure.LastInsertId()
				must(t, err)
				wantEvent = ports.EventID(failureID)
				observed, err = host.ControlMigration(ctx, "inspect", plan, false, "")
				must(t, err)
				assertMigrationBlocker(t, observed, "old-edge/tasks:open_dispatch", string(taskTwo))
			}
		} else {
			wantInputs = []string{"input-fixture"}
		}

		pending, err := f.store.RecoveryEvidence(ctx, taskTwo, run)
		must(t, err)
		view := decode[struct {
			Event  ports.EventID `json:"worker_event_id"`
			Inputs []string      `json:"input_ids"`
			Token  ports.SHA256  `json:"recovery_token"`
		}](t, pending)
		if view.Event != wantEvent || !slices.Equal(view.Inputs, wantInputs) || view.Token == "" {
			t.Fatalf("recovery did not bind to %s event %d: %s", check.event, id, pending)
		}
		stored, err := f.store.Run(ctx, run)
		must(t, err)
		if stored.State != ports.RunSettled {
			t.Fatalf("expected a settled execution, got %s", stored.State)
		}
		stored.Binding.Task.Node = &binding
		_, err = f.store.RecordRecovery(ctx, ports.RecoveryResolution{Run: stored.Binding, Actor: "owner", Token: view.Token,
			Evidence: contract.SHA256([]byte("fixture operator reconciled " + check.event))})
		if err != nil {
			task, readErr := f.store.Task(ctx, taskTwo)
			must(t, readErr)
			t.Fatalf("record %s recovery for %s task: %v", check.event, task.Summary.State, err)
		}
		observed, err = host.ControlMigration(ctx, "inspect", plan, false, "")
		must(t, err)
		if len(observed.Blockers) != 0 {
			t.Fatalf("%s remained blocked after production recovery: %+v", check.event, observed.Blockers)
		}
		if check.viaFailure {
			const link = `UPDATE events SET detail_json=json_set(detail_json,'$.dispatch_id',?) WHERE id=?`
			_, err = db.ExecContext(ctx, link, id-1, wantEvent)
			must(t, err)
			observed, err = host.ControlMigration(ctx, "inspect", plan, false, "")
			must(t, err)
			assertMigrationBlocker(t, observed, "old-edge/tasks:open_dispatch", string(taskTwo))
			_, err = db.ExecContext(ctx, link, id, wantEvent)
			must(t, err)
			const setAttempt = `UPDATE events SET detail_json=json_set(detail_json,'$.attempt',?) WHERE id=?`
			_, err = db.ExecContext(ctx, setAttempt, 22, wantEvent)
			must(t, err)
			observed, err = host.ControlMigration(ctx, "inspect", plan, false, "")
			must(t, err)
			assertMigrationBlocker(t, observed, "old-edge/tasks:open_dispatch", string(taskTwo))
			_, err = host.ControlMigration(ctx, "migrate", plan, true, observed.SourceSHA256)
			requireCode(t, err, ports.ErrBusy)
			assertNoMigrationTarget(t, plan)
			_, err = db.ExecContext(ctx, setAttempt, 21, wantEvent)
			must(t, err)
		}
	}
	_, err = db.ExecContext(ctx, `INSERT INTO acpx_reviews(request_id,task_id,run_id,round,bridge_json,dispatch_json,receipt_json,bridge_closed)
		VALUES('fixture-migration-pending',?,?,20,'{}','{}',NULL,1)`, taskTwo, run)
	must(t, err)
	observed, err = host.ControlMigration(ctx, "inspect", plan, false, "")
	must(t, err)
	assertBlocked(observed, string(ports.ErrACPXDeliveryUnknown))
	_, err = db.ExecContext(ctx, `UPDATE acpx_reviews SET receipt_json='{"delivery":"unknown"}' WHERE request_id='fixture-migration-pending'`)
	must(t, err)
	observed, err = host.ControlMigration(ctx, "inspect", plan, false, "")
	must(t, err)
	assertBlocked(observed, string(ports.ErrACPXDeliveryUnknown))
	_, err = db.ExecContext(ctx, `DELETE FROM acpx_reviews WHERE request_id='fixture-migration-pending'`)
	must(t, err)
}

func checkMigrationWorkflowHistory(t *testing.T, ctx context.Context, plan host.ControlMigrationPlan, control migrationController,
	codec contract.Codec, f *localFixture, mirrors *sqlite.Parents, binding ports.NodeBinding, base ports.GitOID) {
	pg, shared := control.(*postgres.Store)
	if shared {
		must(t, pg.EnsureLifecycle(ctx))
	}
	worker := map[string]any{"objective": "Inventoried member", "scope": "isolated worktree", "authorization": "fixture",
		"acceptance": []map[string]any{{"id": "review", "kind": "manual", "description": "Review the fixture"}}}
	raw, err := contract.Encode(map[string]any{"schema_version": 1, "repo": f.repo.Alias, "base_ref": base,
		"integration_node_id": binding.Node, "final_node_id": binding.Node, "max_parallel": 1, "worker_contract": worker,
		"children": []any{map[string]any{"child_key": "build", "execution_node_id": binding.Node, "depends_on": []string{}, "worker_contract": worker}}})
	must(t, err)
	site, err := codec.NormalizeParent(ctx, ports.SpecNormalization{Repository: f.repo,
		Source: ports.SpecSource{RawSpec: raw, RepoAlias: f.repo.Alias, Node: &binding.Node}})
	must(t, err)
	capabilities, err := contract.Encode(map[string]any{"instance_id": binding.Instance,
		"runtime": map[string]any{"execution_policy": ports.ObserverOnly}})
	must(t, err)
	definition, err := contract.AssembleClusterParent(f.repo.Alias, site, map[ports.NodeID]ports.ParentDefinition{binding.Node: site},
		map[ports.NodeID]ports.JSONDocument{binding.Node: capabilities})
	must(t, err)
	workflow, err := control.CreateParent(ctx, ports.ParentAdmission{Definition: definition,
		Request: ports.RequestIntent{Caller: ports.Caller{Principal: "owner"}, Operation: ports.OpSubmit,
			Key: "migration-member-history", Digest: contract.SHA256(raw)}})
	must(t, err)
	must(t, mirrors.SaveClusterMirror(ctx, workflow, binding, f.repo, contract.SHA256(raw)))
	child := workflow.Children[0].Task
	child.Repository, child.Node = f.repo, &binding
	firstTree := ports.GitOID(strings.Repeat("1", 40))
	manifestDoc, err := contract.Encode(map[string]any{"base_commit": base, "input_tree": firstTree, "dependencies": []any{}})
	must(t, err)
	manifest := ports.IntegrationManifest{Base: base, InputTree: &firstTree, Document: manifestDoc, Digest: contract.SHA256(manifestDoc)}
	spec, err := contract.RebaseTask(definition.Children[0].Spec, base, firstTree)
	must(t, err)
	checkout := ports.Worktree{Task: child, Path: filepath.Join(f.root, "worktrees", string(child.ID)), Ref: "ato/" + string(child.ID), Base: base}
	local, err := f.store.CreateChildTask(ctx, ports.TaskRecord{Summary: ports.TaskSummary{Task: child}, Spec: spec,
		Worktree: &checkout, Origin: ports.SubmissionOrigin{Kind: "child_task"}}, manifest)
	must(t, err)
	oldRun, err := contract.NewID("run")
	must(t, err)
	run := ports.RunID(oldRun)
	_, err = f.store.PrepareRun(ctx, ports.RunPreparation{Task: child, RunID: run, Kind: ports.RunInitial,
		ExpectedRowRevision: local.Revision, Frozen: spec, Worktree: &checkout})
	must(t, err)
	claimed := f.claim(t, child.ID, run)
	local, err = f.store.Task(ctx, child.ID)
	must(t, err)
	_, err = f.store.SettleRun(ctx, ports.RunOutcome{Run: claimed, ExpectedRevision: local.Revision, State: "blocked"})
	must(t, err)

	lease, err := control.ClaimParent(ctx, "migration-history-fixture", nil, time.Minute)
	must(t, err)
	if lease == nil || lease.TaskID != workflow.Task.ID {
		t.Fatalf("missing workflow fixture lease: %+v", lease)
	}
	saveMember := func(update func(map[string]any)) {
		t.Helper()
		state := parentCheckpoint(t, workflow.Document)
		state["status"] = "blocked"
		update(state["nodes"].(map[string]any)[child.ChildName].(map[string]any))
		doc, err := contract.Encode(state)
		must(t, err)
		next, err := record.DecodeParent(workflow.Task.ID, workflow.Task.Owner, string(definition.Document), definition.Digest,
			string(doc), workflow.Stop, workflow.Epoch, record.Now())
		must(t, err)
		must(t, control.SaveTransition(ctx, ports.ParentTransition{Before: workflow, After: next.ParentSnapshot, Lease: lease}))
		workflow, err = control.Parent(ctx, workflow.Task.ID)
		must(t, err)
	}
	saveMember(func(member map[string]any) {
		member["state"], member["run_id"], member["manifest"] = "blocked", run, json.RawMessage(manifestDoc)
	})
	// The run is settled and its ID still agrees on both sides. Only the
	// generation written during preparation contradicts the member manifest.
	generationPlan := plan
	generationPlan.Target.Directory += "-generation-conflict"
	baseline, err := host.ControlMigration(ctx, "inspect", generationPlan, false, "")
	must(t, err)
	if baseline.Source["old-edge/tasks"].Runs[run] != child.ID ||
		baseline.Source["old-control/controller"].Runs[run] != child.ID ||
		!slices.ContainsFunc(baseline.Mappings, func(mapping host.ControlMigrationMapping) bool {
			return mapping.Source == "old-edge" && mapping.Task == child.ID && mapping.Replica
		}) {
		t.Fatalf("matching generation did not map the settled member: %+v", baseline.Blockers)
	}
	nodeDB := openSQLite(t, f.path)
	const preparation = ` WHERE task_id=? AND run_id=? AND kind='run_prepared'`
	var receipt string
	var generation ports.Generation
	must(t, nodeDB.QueryRowContext(ctx, `SELECT detail_json,json_extract(detail_json,'$.generation') FROM events`+
		preparation, child.ID, run).Scan(&receipt, &generation))
	if generation != *child.Generation {
		t.Fatalf("fixture run prepared for generation %d, expected %d", generation, *child.Generation)
	}
	_, err = nodeDB.ExecContext(ctx, `UPDATE events SET detail_json=json_set(detail_json,'$.generation',?)`+
		preparation, generation+1, child.ID, run)
	must(t, err)
	_, err = host.ControlMigration(ctx, "inspect", generationPlan, false, "")
	requireCode(t, err, ports.ErrStateCorrupt)
	_, err = host.ControlMigration(ctx, "migrate", generationPlan, true, baseline.SourceSHA256)
	requireCode(t, err, ports.ErrStateCorrupt)
	assertNoMigrationTarget(t, generationPlan)
	_, err = nodeDB.ExecContext(ctx, `UPDATE events SET detail_json=?`+preparation, receipt, child.ID, run)
	must(t, err)

	// Give the second generation distinct, valid witnesses. An old witness
	// should fail even when every other field still names the current run.
	nextBase, nextTree := ports.GitOID(strings.Repeat("2", 40)), ports.GitOID(strings.Repeat("3", 40))
	nextDoc, err := contract.Encode(map[string]any{"base_commit": nextBase, "input_tree": nextTree, "dependencies": []any{}})
	must(t, err)
	nextManifest := ports.IntegrationManifest{Base: nextBase, InputTree: &nextTree, Document: nextDoc, Digest: contract.SHA256(nextDoc)}
	saveMember(func(member map[string]any) {
		member["history"] = []any{map[string]any{"generation": 0, "run_id": run, "state": "blocked", "manifest": json.RawMessage(manifestDoc)}}
		member["generation"], member["run_id"], member["state"] = 1, nil, "pending"
		member["manifest"] = json.RawMessage(nextDoc)
	})
	must(t, control.ReleaseParent(ctx, *lease))
	local, err = f.store.Task(ctx, child.ID)
	must(t, err)
	next := local
	child.Generation = new(ports.Generation(1))
	next.Summary.Task = child
	next.Spec, err = contract.RebaseTask(definition.Children[0].Spec, nextBase, nextTree)
	must(t, err)
	checkoutID := record.StableTaskID(workflow.Task.ID, "execution/"+child.ChildName+"/1")
	next.Worktree = &ports.Worktree{Task: child, Path: filepath.Join(f.root, "worktrees", string(checkoutID)), Ref: "ato/" + string(checkoutID), Base: nextBase}
	_, err = f.store.ReplaceChildGeneration(ctx, local, next, nextManifest)
	must(t, err)
	must(t, mirrors.SaveClusterMirror(ctx, workflow, binding, f.repo, contract.SHA256(raw)))

	staleHome := t.TempDir()
	staleHome, err = filepath.EvalSymlinks(staleHome)
	must(t, err)
	staleTasks := filepath.Join(staleHome, "tasks.db")
	staleJournal := filepath.Join(staleHome, "cluster-node", "node-journal.db")
	must(t, os.MkdirAll(filepath.Dir(staleJournal), 0700))
	must(t, sqlite.BackupLedger(ctx, filepath.Join(f.root, "cluster-node", "node-journal.db"), staleJournal))
	must(t, sqlite.BackupLedger(ctx, f.path, staleTasks))
	_, err = openSQLite(t, staleTasks).ExecContext(ctx, "DELETE FROM runs WHERE id=?", run)
	must(t, err)
	stalePlan := plan
	stalePlan.Nodes = []host.ControlMigrationNode{{ID: "old-edge", Home: staleHome}}
	stalePlan.Target.Directory += "-missing-history"
	checkMissing := func() {
		t.Helper()
		report, err := host.ControlMigration(ctx, "inspect", stalePlan, false, "")
		must(t, err)
		assertMigrationBlocker(t, report, "missing_node_execution", "old-edge:"+string(child.ID)+":"+string(run))
		_, err = host.ControlMigration(ctx, "migrate", stalePlan, true, report.SourceSHA256)
		requireCode(t, err, ports.ErrBusy)
		assertNoMigrationTarget(t, stalePlan)
	}
	checkMissing()
	if shared {
		// With no member history or collected node events, the production DAG
		// checkpoint remains an independent authoritative run binding.
		var before string
		must(t, pg.Pool.QueryRow(ctx, "SELECT state::text FROM ato_cluster.workflows WHERE id=$1", workflow.Task.ID).Scan(&before))
		_, err = pg.Pool.Exec(ctx, `UPDATE ato_cluster.workflows SET state=jsonb_set(state,'{nodes,build,history}','[]'::jsonb) WHERE id=$1`, workflow.Task.ID)
		must(t, err)
		owner, err := pg.LifecycleRunTask(ctx, run)
		must(t, err)
		if owner != child.ID {
			t.Fatalf("workflow trace resolved %s to %s", run, owner)
		}
		checkMissing()
		_, err = pg.Pool.Exec(ctx, "UPDATE ato_cluster.workflows SET state=$1::jsonb WHERE id=$2", before, workflow.Task.ID)
		must(t, err)
	}
	complete, err := host.ControlMigration(ctx, "inspect", plan, false, "")
	must(t, err)
	if len(complete.Blockers) != 0 || complete.Source["old-control/controller"].Runs[run] != child.ID ||
		complete.Source["old-edge/tasks"].Runs[run] != child.ID {
		t.Fatalf("complete workflow history failed accounting: %+v", complete.Blockers)
	}

	mirrorDB := openSQLite(t, sqlite.ParentPath(f.path))
	var mirrorSpec string
	must(t, mirrorDB.QueryRowContext(ctx, "SELECT spec_json FROM workflows WHERE id=?", workflow.Task.ID).Scan(&mirrorSpec))
	changed := parentCheckpoint(t, []byte(mirrorSpec))
	changed["max_parallel"] = 2
	changedSpec, err := contract.Encode(changed)
	must(t, err)
	_, err = mirrorDB.ExecContext(ctx, "UPDATE workflows SET spec_json=?,spec_digest=? WHERE id=?",
		string(changedSpec), contract.SHA256(changedSpec), workflow.Task.ID)
	must(t, err)
	conflict, err := host.ControlMigration(ctx, "inspect", plan, false, "")
	must(t, err)
	assertMigrationBlocker(t, conflict, "node_workflow_binding_conflict", string(workflow.Task.ID))
	must(t, mirrors.SaveClusterMirror(ctx, workflow, binding, f.repo, contract.SHA256(raw)))

	// Bind a settled generation-one run, then move only its recorded worktree
	// and the task row back to the generation-zero checkout.
	repairLease, err := control.ClaimGraphRepair(ctx, workflow.Task.ID, "migration-history-fixture", time.Minute)
	must(t, err)
	lease = &repairLease
	newRun, err := contract.NewID("run")
	must(t, err)
	currentRun := ports.RunID(newRun)
	local, err = f.store.Task(ctx, child.ID)
	must(t, err)
	_, err = f.store.PrepareRun(ctx, ports.RunPreparation{Task: child, RunID: currentRun, Kind: ports.RunInitial,
		ExpectedRowRevision: local.Revision, Frozen: next.Spec, Worktree: next.Worktree})
	must(t, err)
	claimed = f.claim(t, child.ID, currentRun)
	local, err = f.store.Task(ctx, child.ID)
	must(t, err)
	_, err = f.store.SettleRun(ctx, ports.RunOutcome{Run: claimed, ExpectedRevision: local.Revision, State: "blocked"})
	must(t, err)
	saveMember(func(member map[string]any) {
		member["state"], member["run_id"], member["manifest"] = "blocked", currentRun, json.RawMessage(nextDoc)
	})
	must(t, control.ReleaseParent(ctx, *lease))
	must(t, mirrors.SaveClusterMirror(ctx, workflow, binding, f.repo, contract.SHA256(raw)))
	baseline, err = host.ControlMigration(ctx, "inspect", generationPlan, false, "")
	must(t, err)
	if len(baseline.Blockers) != 0 ||
		baseline.Source["old-control/controller"].Runs[currentRun] != child.ID ||
		baseline.Source["old-edge/tasks"].Runs[currentRun] != child.ID ||
		baseline.Source["old-edge/tasks"].Runs[run] != child.ID {
		t.Fatalf("both settled generations should be accounted for: %+v", baseline.Blockers)
	}
	const currentReceipt = ` WHERE task_id=? AND kind='dependency_manifest' AND json_extract(detail_json,'$.generation')=1`
	var original string
	must(t, nodeDB.QueryRowContext(ctx, "SELECT detail_json FROM events"+currentReceipt, child.ID).Scan(&original))
	for _, stale := range []struct {
		field string
		value ports.GitOID
	}{{"$.integrated_base", base}, {"$.input_tree", firstTree}} {
		// Keep the current inner manifest, digest, checkout and settled run intact.
		_, err = nodeDB.ExecContext(ctx, "UPDATE events SET detail_json=json_set(detail_json,?,?)"+currentReceipt,
			stale.field, stale.value, child.ID)
		must(t, err)
		_, err = sqlite.InspectMigrationLedger(ctx, f.path, "tasks")
		requireCode(t, err, ports.ErrInvalidEvidence)
		_, err = host.ControlMigration(ctx, "inspect", generationPlan, false, "")
		requireCode(t, err, ports.ErrStateCorrupt)
		_, err = host.ControlMigration(ctx, "migrate", generationPlan, true, baseline.SourceSHA256)
		requireCode(t, err, ports.ErrStateCorrupt)
		assertNoMigrationTarget(t, generationPlan)
		_, err = nodeDB.ExecContext(ctx, "UPDATE events SET detail_json=?"+currentReceipt, original, child.ID)
		must(t, err)
	}
	const setPath = `UPDATE tasks SET worktree_path=? WHERE id=?`
	const setReceiptPath = `UPDATE events SET detail_json=json_set(detail_json,'$.worktree',?)` + currentReceipt
	setCheckout := func(path string) {
		t.Helper()
		for _, query := range []string{setPath, setReceiptPath} {
			update, err := nodeDB.ExecContext(ctx, query, path, child.ID)
			must(t, err)
			count, err := update.RowsAffected()
			must(t, err)
			if count != 1 {
				t.Fatalf("expected to change one checkout binding, changed %d", count)
			}
		}
	}
	setCheckout(checkout.Path)
	_, err = host.ControlMigration(ctx, "inspect", generationPlan, false, "")
	requireCode(t, err, ports.ErrStateCorrupt)
	_, err = host.ControlMigration(ctx, "migrate", generationPlan, true, baseline.SourceSHA256)
	requireCode(t, err, ports.ErrStateCorrupt)
	assertNoMigrationTarget(t, generationPlan)
	setCheckout(next.Worktree.Path)
	restored, err := host.ControlMigration(ctx, "inspect", generationPlan, false, "")
	must(t, err)
	if restored.SourceSHA256 != baseline.SourceSHA256 {
		t.Fatal("restoring the checkout did not restore the inspected source")
	}
}

func assertMigrationBlocker(t *testing.T, report host.ControlMigrationReport, kind, id string) {
	t.Helper()
	for _, blocker := range report.Blockers {
		if blocker.Kind == kind && blocker.ID == id {
			return
		}
	}
	t.Fatalf("missing blocker %s for %s: %+v", kind, id, report.Blockers)
}
