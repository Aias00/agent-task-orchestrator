package integrationtests

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
	"github.com/Aias00/agent-task-orchestrator/internal/verification"
)

type graphWorker struct{ calls []string }

func (w *graphWorker) RunWorker(_ context.Context, req ports.WorkerRequest) (ports.WorkerResult, error) {
	name := req.Dispatch.Run.Task.ChildName
	w.calls = append(w.calls, name)
	err := os.WriteFile(filepath.Join(req.Worktree, name+".txt"), []byte(name+" product\n"), 0600)
	return ports.WorkerResult{Status: ports.WorkerCompleted, Reported: true}, err
}

type graphChild struct {
	name            string
	dependsOn       []string
	validationScope ports.ValidationScope
	covers          bool
	manual          bool
}

type gitGraphFixture struct {
	*localFixture
	parentID  ports.TaskID
	base      ports.GitOID
	authority *sqlite.Parents
	executor  *runtime.Executor
	engine    *parent.Engine
	repoGit   *gitops.Repository
	worker    graphWorker
	launched  []ports.RunPreparation
}

func newGitGraph(t *testing.T, maxParallel int, finalCommand string, children ...graphChild) *gitGraphFixture {
	t.Helper()
	return newGitGraphWithManual(t, maxParallel, finalCommand, false, children...)
}

func newGitGraphWithManual(t *testing.T, maxParallel int, finalCommand string, finalManual bool, children ...graphChild) *gitGraphFixture {
	t.Helper()
	f, raw := prepareGitGraph(t, maxParallel, finalCommand, finalManual, children...)
	definition, err := f.executor.Codec.NormalizeParent(f.ctx, ports.SpecNormalization{
		Repository: f.repo, Source: ports.SpecSource{RepoAlias: f.repo.Alias, RawSpec: raw},
	})
	must(t, err)
	initial, err := f.authority.CreateParent(f.ctx, ports.ParentAdmission{Definition: definition, Request: ports.RequestIntent{
		Caller: ports.Caller{Principal: "fixture"}, Operation: ports.OpSubmit, Key: "git-graph", Digest: definition.Digest,
	}, Origin: ports.SubmissionOrigin{Kind: "codex", SessionID: pointer("11111111-2222-3333-4444-555555555555")}})
	must(t, err)
	f.parentID = initial.Task.ID
	return f
}

func prepareGitGraph(t *testing.T, maxParallel int, finalCommand string, finalManual bool, children ...graphChild) (*gitGraphFixture, ports.JSONDocument) {
	t.Helper()
	f := &gitGraphFixture{localFixture: newLocal(t)}
	git := initGitFixture(t, f.localFixture)
	git(f.repo.Root, "commit", "--allow-empty", "-m", "base")
	f.base = ports.GitOID(git(f.repo.Root, "rev-parse", "HEAD"))
	codec := contract.Codec{Exec: platform.Executor{}, ATOHome: os.Getenv("ATO_HOME")}
	f.app.ResolveRepository = codec.ResolveRepository
	workerContract := func(command string, covers, manual bool) map[string]any {
		check := map[string]any{"id": "check", "kind": "command", "description": "check fixture",
			"checks": [][]string{{"/bin/sh", "-c", command}}}
		if covers {
			check["covers_parent"] = []string{"check"}
		}
		criteria := []map[string]any{check}
		if manual {
			review := map[string]any{"id": "inspect", "kind": "manual", "description": "inspect fixture"}
			if covers {
				review["covers_parent"] = []string{"inspect"}
			}
			criteria = append(criteria, review)
		}
		return map[string]any{
			"objective": "verify fixture product", "scope": "temporary checkout", "authorization": "fixture files",
			"acceptance": criteria,
		}
	}
	nodes := make([]map[string]any, 0, len(children))
	for _, child := range children {
		worker := workerContract("test -f "+child.name+".txt", child.covers, child.manual)
		if child.validationScope != "" {
			worker["validation_scope"] = child.validationScope
		}
		nodes = append(nodes, map[string]any{"child_key": child.name, "depends_on": append([]string{}, child.dependsOn...),
			"worker_contract": worker})
	}
	raw, err := contract.Encode(map[string]any{
		"schema_version": 1, "repo": f.repo.Alias, "base_ref": f.base, "max_parallel": maxParallel,
		"worker_contract": workerContract(finalCommand, false, finalManual), "children": nodes,
	})
	must(t, err)
	must(t, sqlite.InitializeParents(f.ctx, f.path))
	f.authority, err = sqlite.OpenParents(f.ctx, f.path, codec, false)
	must(t, err)
	t.Cleanup(func() { must(t, f.authority.Close()) })
	f.repoGit = &gitops.Repository{
		WorktreesDir: filepath.Join(f.root, "worktrees"), ArtifactsDir: filepath.Join(f.root, "artifacts"),
		CanonicalJSON: codec.CanonicalJSON,
		FrozenSpec: func(ctx context.Context, task ports.TaskBinding) (ports.FrozenSpec, error) {
			row, err := f.store.Task(ctx, task.ID)
			return row.Spec, err
		},
	}
	checks := verification.Checks{Tx: f.store, Tasks: f.store, Products: f.repoGit, Env: []string{},
		Exec: fixtureExec(func(ctx context.Context, req ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
			cmd := exec.CommandContext(ctx, req.Argv[0], req.Argv[1:]...)
			cmd.Dir, cmd.Env = req.Directory, []string{"HOME=" + f.root, "PATH=/usr/bin:/bin"}
			out, err := cmd.CombinedOutput()
			exit := 0
			if err != nil {
				var failure *exec.ExitError
				if !errors.As(err, &failure) {
					t.Fatalf("host check %q in %s: %v\n%s", req.Argv, req.Directory, err, out)
				}
				exit = failure.ExitCode()
			}
			return ports.ProcessResult{Code: platform.OK, ExitCode: pointer(exit), Cleanup: ports.ProcessExited, Stdout: out}, nil
		}),
	}
	f.executor = runtime.NewExecutor(
		runtime.TaskRuntimeDependencies{Rows: f.store, Runs: f.store, Material: f.store},
		runtime.NewVerificationDeliveryDependencies(f.store, nil, f.repoGit, f.repoGit, nil, checks, nil),
		runtime.HostExecutionDependencies{
			Inspector: f.process, Locks: platform.Locks{}, Codec: codec,
			Workers: map[ports.ProviderKind]ports.WorkerAdapter{ports.ProviderCodex: &f.worker},
			Redact:  func(s string) string { return s }, StateRoot: f.root, RuntimeRoot: filepath.Join(f.root, "runtime"),
		},
	)
	launcher := launchFunc{launch: func(_ context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
		f.launched = append(f.launched, p)
		return ports.LaunchReceipt{State: ports.EffectApplied}, nil
	}}
	f.engine = parent.NewLocalEngine(f.authority, parent.LocalBackend{Store: f.store, Git: f.repoGit,
		Launcher: launcher, Runtime: historicalChildRuntime{store: f.store}}, f.repoGit, f.store)
	return f, raw
}

func (f *gitGraphFixture) tick(t *testing.T) ports.ParentSnapshot {
	t.Helper()
	must(t, f.engine.TickLocal(f.ctx, f.parentID))
	current, err := f.authority.Parent(f.ctx, f.parentID)
	must(t, err)
	return current
}

func TestParentRecoversUnknownFinalVerification(t *testing.T) {
	f := newGitGraph(t, 1, "true", graphChild{name: "child"})
	f.tick(t)
	must(t, f.executor.Execute(f.ctx, f.launched[0]))
	f.tick(t)
	final := f.launched[1]
	checks := f.executor.Checks.(verification.Checks)
	checks.Exec = fixtureExec(func(context.Context, ports.ExecRequest, ports.ExecHooks) (ports.ProcessResult, error) {
		return ports.ProcessResult{Cleanup: ports.ProcessUnknown}, platform.ErrProcessUnknown
	})
	*fixtureExecutorFields(f.executor).Checks = checks
	_ = f.executor.Execute(f.ctx, final)
	if snapshot := f.tick(t); snapshot.Final.State != "unknown" {
		t.Fatalf("unresolved final dispatch reported %s", snapshot.Final.State)
	}
	requireCode(t, f.engine.RecheckFinalLocal(f.ctx, f.parentID, true), ports.ErrRequestUnresolved)
	pending, err := f.store.RecoveryEvidence(f.ctx, final.Task.ID, final.RunID)
	must(t, err)
	token := decode[struct {
		Token ports.SHA256 `json:"recovery_token"`
	}](t, pending).Token
	trust := host.LocalTrust{Parents: f.authority, Rows: f.store, Repos: f.queries.Repos}
	f.app.Authorization = trust
	f.app.Parent = &application.ParentCommands{Local: f.app, Service: parent.Service{Authority: f.authority, Auth: trust}, Engine: f.engine}
	req := ports.RecoverRequest{Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: f.parentID, ChildTaskID: &final.Task.ID}},
		RunID: runTwo, RecoveryToken: token, EvidenceSHA256: ports.SHA256(strings.Repeat("a", 64))}
	_, err = f.app.Recover(f.ctx, auth.LocalCaller(), req)
	requireCode(t, err, ports.ErrStaleRequest)
	req.RunID = final.RunID
	key := ports.RequestKey("recover-final")
	req.Key = &key
	saved, err := f.app.Recover(f.ctx, auth.LocalCaller(), req)
	must(t, err)
	req.Target = ports.TaskTarget{TaskID: final.Task.ID}
	replay, err := f.app.Recover(f.ctx, auth.LocalCaller(), req)
	must(t, err)
	if saved.Task.ID != final.Task.ID || !slices.Equal(saved.Detail, replay.Detail) || len(f.launched) != 2 {
		t.Fatal("final recovery lost its binding or launched another run")
	}
	must(t, f.engine.RecheckFinalLocal(f.ctx, f.parentID, true))
	f.tick(t)
	if len(f.launched) != 3 || f.launched[2].RunID == final.RunID || !f.launched[2].VerificationOnly {
		t.Fatal("explicit recheck did not launch a fresh verification run")
	}
}

func TestFinalCheckProductBinding(t *testing.T) {
	for _, scenario := range []struct {
		name, command string
		mutates       bool
	}{
		{name: "unchanged", command: "test -f child.txt"},
		{name: "mutates", command: "test -f child.txt && printf x > changed.txt", mutates: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			f := newGitGraph(t, 1, scenario.command, graphChild{name: "child"})
			f.tick(t)
			if len(f.launched) != 1 || f.launched[0].Task.Kind != ports.ChildTask || f.launched[0].VerificationOnly {
				t.Fatalf("expected one implementation dispatch: %+v", f.launched)
			}
			must(t, f.executor.Execute(f.ctx, f.launched[0]))
			requireCode(t, f.executor.Execute(f.ctx, f.launched[0]), ports.ErrStopped)
			runs, err := f.store.Runs(f.ctx, f.launched[0].Task.ID)
			must(t, err)
			if len(runs) != 1 || runs[0].State != ports.RunSettled || !slices.Equal(f.worker.calls, []string{"child"}) {
				t.Fatalf("duplicate execution changed the child run: calls=%v runs=%+v", f.worker.calls, runs)
			}
			f.tick(t)
			if len(f.launched) != 2 || f.launched[1].Task.Kind != ports.FinalTask || !f.launched[1].VerificationOnly {
				t.Fatalf("expected one final verification dispatch: %+v", f.launched)
			}
			final := f.launched[1]
			must(t, f.executor.Execute(f.ctx, final))
			f.tick(t)
			current := f.tick(t)
			if !slices.Equal(f.worker.calls, []string{"child"}) || len(f.launched) != 2 || current.Children[0].State != "passed" {
				t.Fatalf("expected one worker, one final check run, and a passed child: %+v", current.Children)
			}
			receipts, err := f.store.CurrentChecks(f.ctx, final.Task.ID, &final.RunID)
			must(t, err)
			if len(receipts) != 1 || receipts[0].State != "passed" || len(receipts[0].Invocations) != 1 ||
				!receipts[0].Invocations[0].Passed || receipts[0].Invocations[0].ExitCode != 0 {
				t.Fatalf("expected evidence of a successful command: %+v", receipts)
			}
			child := f.launched[0]
			implementation, err := f.store.ReadCheckExecution(f.ctx, child.Task.ID, &child.RunID, "")
			must(t, err)
			acceptance, err := f.store.ReadCheckExecution(f.ctx, final.Task.ID, &final.RunID, "")
			must(t, err)
			if implementation.ID == "" || acceptance.ID == "" || implementation.ID == acceptance.ID ||
				implementation.Class != "implementation_host_checks" || acceptance.Class != "final_host_checks" ||
				acceptance.State != "finished" || acceptance.Result == nil || acceptance.Result.Passed == scenario.mutates ||
				!slices.Equal(acceptance.Result.ReceiptIDs, []string{receipts[0].Proof.ReceiptID}) {
				t.Fatalf("host check registration mixed execution classes or proofs: %+v / %+v", implementation, acceptance)
			}
			if !scenario.mutates {
				if current.Final.State != "passed" || current.Final.Artifact == nil || current.Status != "completed" {
					t.Fatalf("unchanged integrated product failed final acceptance: final=%+v parent=%s", current.Final, current.Status)
				}
				return
			}
			fields, err := record.Decode[record.Object](string(current.Final.Document))
			must(t, err)
			if reason := record.Get[ports.ErrorCode](fields, "error"); current.Final.State != "blocked" || reason != ports.ErrProductChanged {
				t.Fatalf("final state=%s reason=%s, want blocked/PRODUCT_CHANGED", current.Final.State, reason)
			}
			if current.Final.Artifact != nil || current.Status != "blocked" {
				t.Fatalf("mutated final product crossed the parent gate: artifact=%+v parent=%s", current.Final.Artifact, current.Status)
			}
			row, err := f.store.Task(f.ctx, final.Task.ID)
			must(t, err)
			if row.Product != nil || receipts[0].Proof.Binding.ProductID != nil || row.Worktree == nil {
				t.Fatalf("drifted product kept verification authority: row=%+v receipt=%+v", row, receipts[0])
			}
			content, err := os.ReadFile(filepath.Join(row.Worktree.Path, "changed.txt"))
			must(t, err)
			if string(content) != "x" {
				t.Fatalf("unexpected check mutation: %q", content)
			}
			notices, err := f.store.NoticeHistory(f.ctx, final.Task.ID)
			must(t, err)
			for _, notice := range notices {
				if notice.Kind == ports.NoticeParent {
					t.Fatalf("failed final check enqueued parent completion: %+v", notice)
				}
			}
		})
	}
}

func TestParentJoinsExactBranchProductsAndFinalDiff(t *testing.T) {
	f := newGitGraph(t, 2, "test -f a.txt && test -f b.txt && test -f c.txt && test -f join.txt",
		graphChild{name: "a"}, graphChild{name: "b"}, graphChild{name: "c"},
		graphChild{name: "join", dependsOn: []string{"a", "b", "c"}})
	checkLaunches := func(names ...string) {
		t.Helper()
		observed := make([]string, 0, len(f.launched))
		for _, launch := range f.launched {
			observed = append(observed, launch.Task.ChildName)
		}
		if !slices.Equal(observed, names) {
			t.Fatalf("launches=%v, want %v", observed, names)
		}
	}
	state := f.tick(t)
	checkLaunches("a", "b")
	if state.Children[2].State != "pending" {
		t.Fatalf("third root exceeded the parallel limit: %+v", state.Children)
	}
	must(t, f.executor.Execute(f.ctx, f.launched[0]))
	must(t, f.executor.Execute(f.ctx, f.launched[1]))
	f.tick(t)
	checkLaunches("a", "b", "c")
	must(t, f.executor.Execute(f.ctx, f.launched[2]))
	state = f.tick(t)
	checkLaunches("a", "b", "c", "join")
	join := state.Children[3]
	if join.Manifest == nil || len(join.Manifest.Dependencies) != 3 || f.launched[3].Worktree == nil {
		t.Fatalf("join has no bound material: %+v", join)
	}
	for i, upstream := range state.Children[:3] {
		pin := join.Manifest.Dependencies[i]
		if upstream.Artifact == nil || pin.TaskID != upstream.Task.ID || pin.ProductID != upstream.Artifact.ProductID ||
			pin.RunID != upstream.Artifact.RunID || pin.Generation != upstream.Generation ||
			pin.Commit != upstream.Artifact.Commit || pin.Tree != upstream.Artifact.Tree {
			t.Fatalf("join did not pin the exact verified product of %s: %+v", upstream.Task.ChildName, pin)
		}
		path := filepath.Join(f.launched[3].Worktree.Path, upstream.Task.ChildName+".txt")
		data, err := os.ReadFile(path)
		must(t, err)
		if string(data) != upstream.Task.ChildName+" product\n" {
			t.Fatalf("join material at %s: %q", path, data)
		}
	}
	must(t, f.executor.Execute(f.ctx, f.launched[3]))
	f.tick(t)
	checkLaunches("a", "b", "c", "join", contract.FinalChild)
	final := f.launched[4]
	if !final.VerificationOnly {
		t.Fatal("final task did not use independent verification")
	}
	must(t, f.executor.Execute(f.ctx, final))
	state = f.tick(t)
	if state.Status != "completed" || state.Final.Artifact == nil || !slices.Equal(f.worker.calls, []string{"a", "b", "c", "join"}) {
		t.Fatalf("parent lacked verified final product: status=%s final=%+v worker calls=%v", state.Status, state.Final, f.worker.calls)
	}
	row, err := f.store.Task(f.ctx, final.Task.ID)
	must(t, err)
	if row.Worktree == nil || row.Worktree.Base != f.base {
		t.Fatalf("final diff lost the original parent base: %+v", row.Worktree)
	}
	diff, err := f.repoGit.Diff(f.ctx, runtime.Worktree(*row.Worktree), false)
	must(t, err)
	if !slices.ContainsFunc(diff.Files, func(file ports.DiffFile) bool { return file.Path == "a.txt" && file.Status == "A" }) {
		t.Fatalf("final diff omitted the integrated root product: %+v", diff)
	}
	git := fixtureGit(t, f.localFixture)
	if head := ports.GitOID(git(f.repo.Root, "rev-parse", "HEAD")); head != f.base {
		t.Fatalf("parent workflow moved source HEAD: %s", head)
	}
	for range 2 {
		f.tick(t)
		notices, err := f.store.NoticeHistory(f.ctx, final.Task.ID)
		must(t, err)
		count := 0
		for _, n := range notices {
			if n.Kind == ports.NoticeParent {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("expected one completion notice after repeated ticks: %+v", notices)
		}
	}
}

type graphAdmissionFault struct {
	ports.ChildBackend
	beforeRun bool
	seen      map[ports.TaskID]bool
}

func (b graphAdmissionFault) SyncChildInputs(ctx context.Context, ex ports.ChildExecution) error {
	err := b.ChildBackend.SyncChildInputs(ctx, ex)
	if err != nil || !b.beforeRun || b.seen[ex.Child.Task.ID] {
		return err
	}
	b.seen[ex.Child.Task.ID] = true
	return contract.Error(ports.ErrBusy, &ex.Child.Task.ID)
}

func (b graphAdmissionFault) LaunchChild(ctx context.Context, ex ports.ChildExecution, kind ports.RunKind) (ports.RunID, error) {
	run, err := b.ChildBackend.LaunchChild(ctx, ex, kind)
	if err != nil || b.beforeRun || ex.Child.Task.ChildName != "a" {
		return run, err
	}
	return "", errors.New("fixture lost reply after durable run creation")
}

func TestParentAdmissionRecoversWithoutDuplicateRuns(t *testing.T) {
	for _, tc := range []struct {
		name      string
		beforeRun bool
	}{
		{name: "before_run_creation", beforeRun: true},
		{name: "after_run_creation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newGitGraph(t, 2, "true", graphChild{name: "a"}, graphChild{name: "b"}, graphChild{name: "c"})
			backend := f.engine.Backend
			f.engine.Backend = graphAdmissionFault{ChildBackend: backend, beforeRun: tc.beforeRun, seen: map[ports.TaskID]bool{}}
			first := f.tick(t)
			if first.Children[2].State != "pending" {
				t.Fatalf("interrupted admission released a capacity slot: %+v", first.Children)
			}
			wantLaunches := 2
			if tc.beforeRun {
				wantLaunches = 0
			} else if first.Children[0].State != "unknown" {
				t.Fatalf("lost launch result was treated as known: %+v", first.Children[0])
			} else {
				checkUnknownLaunchPage(t, f, first.Children[0])
			}
			if len(f.launched) != wantLaunches {
				t.Fatalf("launches at the fault boundary = %d, want %d", len(f.launched), wantLaunches)
			}
			var checkouts [2]string
			for i, child := range first.Children[:2] {
				row, err := f.store.Task(f.ctx, child.Task.ID)
				must(t, err)
				if row.Worktree == nil || row.Summary.Task.ID != child.Task.ID {
					t.Fatalf("admission was not durable before the injected fault: %+v", row)
				}
				checkouts[i] = row.Worktree.Path
				runs, err := f.store.Runs(f.ctx, child.Task.ID)
				must(t, err)
				if len(runs) != wantLaunches/2 {
					t.Fatalf("unexpected runs at crash boundary: %+v", runs)
				}
			}
			f.engine.Backend = backend
			f.tick(t)
			after := f.tick(t)
			tasks, err := f.store.Tasks(f.ctx, nil)
			must(t, err)
			if len(tasks) != 2 || len(f.launched) != 2 || after.Children[2].State != "pending" {
				t.Fatalf("reconciliation changed slot ownership: tasks=%+v launches=%+v children=%+v", tasks, f.launched, after.Children)
			}
			for i, child := range after.Children[:2] {
				runs, err := f.store.Runs(f.ctx, first.Children[i].Task.ID)
				must(t, err)
				launch := f.launched[i]
				if child.Task.ID != first.Children[i].Task.ID || len(runs) != 1 || runs[0].Binding.RunID != launch.RunID ||
					launch.Worktree == nil || launch.Worktree.Path != checkouts[i] {
					t.Fatalf("retry changed the admitted task/run: child=%+v runs=%+v", child, runs)
				}
			}
			intent := ports.RequestIntent{Caller: ports.Caller{Principal: "fixture"}, Operation: ports.OpSubmit,
				Key: "git-graph", Digest: after.Definition.Digest}
			replay, err := f.authority.FindParentRequest(f.ctx, intent)
			must(t, err)
			if replay == nil || replay.Task.ID != f.parentID {
				t.Fatalf("parent submit replay lost its task: %+v", replay)
			}
			intent.Digest = contract.SHA256([]byte("changed capacity"))
			_, err = f.authority.FindParentRequest(f.ctx, intent)
			requireCode(t, err, ports.ErrRequestConflict)
		})
	}
}

func checkUnknownLaunchPage(t *testing.T, f *gitGraphFixture, member ports.ChildSnapshot) {
	t.Helper()
	node := record.Get[record.Object](record.Object{"node": member.Document}, "node")
	last := record.Get[record.Object](node, "last_known_state")
	at := record.Get[*time.Time](last, "at")
	if member.RunID != nil || at == nil || record.Get[string](last, "state") != "launching" {
		t.Fatalf("fixture did not lose the launch reply: %+v, %s", member, member.Document)
	}
	trust := host.LocalTrust{Rows: f.store, Parents: f.authority, Repos: f.queries.Repos}
	f.queries.Parent = &application.ParentCommands{Local: f.app, Engine: f.engine,
		Service: parent.Service{Authority: f.authority, Auth: trust}}
	f.queries.Auth, f.gw.Backend.Authorizer = trust, trust
	operator := f.cfg.Principals["fixture"]
	operator.Personal = true
	f.cfg.Principals["fixture"] = operator
	f.cfg.AllowedOrigins = map[string]bool{taskBrowserFixtureOrigin: true}
	handler := f.handler()
	parentPath := presentation.TaskWebPath(f.parentID)
	session := signInTaskBrowser(t, handler, parentPath, operator.Token)
	for _, path := range []string{parentPath, presentation.TaskWebPath(member.Task.ID)} {
		page := readTaskBrowser(handler, path, session)
		body := page.Body.String()
		if page.Code != 200 || !strings.Contains(body, "当前步骤未知") ||
			!strings.Contains(body, "最近已知状态 launching · "+at.UTC().Format("2006-01-02 15:04:05 UTC")) {
			t.Fatalf("%s did not show the last known launch state and time: %d %s", path, page.Code, body)
		}
	}
}
