package integrationtests

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/observer"
	"github.com/Aias00/agent-task-orchestrator/internal/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

type retryTestRuns struct {
	ports.LocalRunTx
	fallback bool
}

func (s *retryTestRuns) SettleRun(ctx context.Context, o ports.RunOutcome) (ports.RunRecord, error) {
	if s.fallback && o.Notify != nil && o.Notify.Kind == ports.NoticeFailure {
		o.Notify = nil
	}
	return s.LocalRunTx.SettleRun(ctx, o)
}

type retryTestFixture struct {
	*localFixture
	git    func(string, ...string) []byte
	base   ports.GitOID
	trees  *gitops.Repository
	engine *runtime.Executor
	runs   *retryTestRuns
	worker fixtureWorkerFunc
	target string
}

func newRetryTest(t *testing.T) *retryTestFixture {
	t.Helper()
	f := newLocal(t)
	git := fixtureGit(t, f)
	must(t, os.Mkdir(f.repo.Root, 0700))
	git(f.repo.Root, "init", "--object-format=sha1")
	git(f.repo.Root, "commit", "--allow-empty", "-m", "base")
	r := &retryTestFixture{localFixture: f, git: git, base: ports.GitOID(git(f.repo.Root, "rev-parse", "HEAD")), target: session}
	codec := contract.Codec{Exec: platform.Executor{}, ATOHome: os.Getenv("ATO_HOME")}
	r.trees = &gitops.Repository{WorktreesDir: filepath.Join(f.root, "worktrees"), ArtifactsDir: filepath.Join(f.root, "artifacts"),
		CanonicalJSON: codec.CanonicalJSON, FrozenSpec: func(ctx context.Context, b ports.TaskBinding) (ports.FrozenSpec, error) {
			row, err := f.store.Task(ctx, b.ID)
			return row.Spec, err
		}}
	r.runs = &retryTestRuns{LocalRunTx: f.store}
	r.engine = runtime.NewExecutor(
		runtime.TaskRuntimeDependencies{Rows: f.store, Runs: r.runs, Control: f.store, Material: f.store, Live: f.store},
		runtime.NewVerificationDeliveryDependencies(nil, nil, r.trees, r.trees, nil, nil, nil),
		runtime.HostExecutionDependencies{
			Inspector: f.process, Locks: platform.Locks{}, Codec: codec,
			RuntimeRoot: filepath.Join(f.root, "runtime"), StateRoot: f.root, Redact: func(text string) string { return text },
			Workers: map[ports.ProviderKind]ports.WorkerAdapter{ports.ProviderCodex: fixtureWorkerFunc(func(req ports.WorkerRequest) ports.WorkerResult {
				return r.worker(req)
			})},
		},
	)
	f.app.Codec, f.app.ResolveRepository, f.app.Worktrees = codec, codec.ResolveRepository, r.trees
	f.app.Origin = func(context.Context, ports.Caller) (ports.SubmissionOrigin, error) {
		return ports.SubmissionOrigin{Kind: "codex", SessionID: new(r.target)}, nil
	}
	f.app.Launcher = launchFunc{launch: func(ctx context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
		must(t, r.engine.Execute(ctx, p))
		return ports.LaunchReceipt{State: ports.EffectApplied}, nil
	}}
	r.bindStore(f.store, f.journal)
	r.fail(ports.FailureModelNotFound, "fixture-model")
	return r
}

func (f *retryTestFixture) bindStore(store *sqlite.Local, journal *sqlite.Requests) {
	f.store, f.journal = store, journal
	f.runs.LocalRunTx = store
	fields := fixtureExecutorFields(f.engine)
	*fields.Rows, *fields.Runs, *fields.Control, *fields.Material, *fields.Live = store, f.runs, store, store, store
	f.app.Rows, f.app.Runs, f.app.Control, f.app.Material, f.app.Journal = store, store, store, store, journal
	f.app.Stopper = runtime.Stopper{Rows: store, Runs: store, Inspector: f.process}
	trust := host.LocalTrust{Rows: store, Repos: f.queries.Repos}
	f.app.Authorization, f.queries.Auth, f.queries.Store = trust, trust, store
	f.gw.Backend.Authorizer, f.gw.Backend.Journal = trust, journal
}

func (f *retryTestFixture) fail(cause ports.FailureCause, model string) {
	f.worker = func(ports.WorkerRequest) ports.WorkerResult {
		binding := ports.SHA256("")
		if model != "" {
			binding = contract.SHA256([]byte(model))
		}
		return ports.WorkerResult{Status: ports.WorkerBlocked, FailureCause: cause, FailureBinding: binding}
	}
}

func (f *retryTestFixture) source(t *testing.T, base ports.GitOID, from *ports.RetrySource) ports.SpecSource {
	t.Helper()
	doc, err := contract.Encode(map[string]any{"schema_version": 1, "repo": f.repo.Alias, "base_ref": base, "worker_contract": map[string]any{
		"objective": "retry lineage fixture", "scope": "isolated checkout", "authorization": "fixture files", "max_attempts": 1,
		"agent":      map[string]any{"kind": "codex", "transport": "app_server"},
		"acceptance": []map[string]any{{"id": "inspect", "kind": "manual", "description": "Inspect fixture"}},
	}})
	must(t, err)
	return ports.SpecSource{RawSpec: doc, RepoAlias: f.repo.Alias, RetryFrom: from}
}

func (f *retryTestFixture) submit(t *testing.T, key string, base ports.GitOID, from *ports.RetrySource) (ports.TaskID, ports.RunID) {
	t.Helper()
	receipt, err := f.app.Submit(f.ctx, auth.LocalCaller(), ports.SubmitRequest{Key: new(ports.RequestKey(key)), SpecSource: f.source(t, base, from)})
	must(t, err)
	return receipt.Task.ID, *receipt.RunID
}

func (f *retryTestFixture) resume(t *testing.T, id ports.TaskID, run ports.RunID) ports.RunID {
	t.Helper()
	target := ports.Mutation{Target: ports.TaskTarget{TaskID: id}}
	evidence, err := f.store.RecoveryEvidence(f.ctx, id, run)
	must(t, err)
	if len(evidence) != 0 {
		_, err = f.app.Recover(f.ctx, auth.LocalCaller(), ports.RecoverRequest{Mutation: target, RunID: run,
			RecoveryToken: decode[struct {
				Token ports.SHA256 `json:"recovery_token"`
			}](t, evidence).Token,
			EvidenceSHA256: contract.SHA256([]byte("verified fixture process exit"))})
		must(t, err)
	}
	resumed, err := f.app.Resume(f.ctx, auth.LocalCaller(), ports.ResumeRequest{Mutation: target})
	must(t, err)
	return *resumed.RunID
}

func (f *retryTestFixture) runObserver(t *testing.T) (*observer.Observer, <-chan ports.NoticeAttempt) {
	t.Helper()
	sends := make(chan ports.NoticeAttempt, 32)
	o, err := observer.New(observer.Dependencies{Role: observer.NodeAuthority, Lifetime: f.ctx, Rows: f.store, Outbox: f.store,
		Watchdog: f.store, History: f.store, Locks: platform.Locks{}, LockPath: f.path + ".fixture-observer", Diff: f.trees,
		Process: ports.ProcessIdentity{PID: os.Getpid(), Birth: "fixture-observer"}, Inspect: f.process,
		Activity: func(ports.TaskID, ports.RunID) *time.Time { return nil },
		Policy: func(context.Context, *ports.RepoKey) (ports.NotificationPolicy, error) {
			return ports.NotificationPolicy{Enabled: true}, nil
		},
		Sender: observerFixtureSender(func(_ context.Context, a ports.NoticeAttempt) (*ports.QueueReceipt, error) {
			sends <- a
			return &ports.QueueReceipt{AttemptID: a.AttemptID, Binding: a.Binding, Target: *a.Notice.Target, MessageID: observerFixtureReceipt}, nil
		}),
	}, observer.Schedule{Poll: 15 * time.Millisecond, Sample: 20 * time.Millisecond, ReadTimeout: 2 * time.Second, SendTimeout: time.Second})
	must(t, err)
	_, err = o.StartObserver(f.ctx)
	must(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, err := o.StopObserver(ctx)
		must(t, err)
	})
	return o, sends
}

func (f *retryTestFixture) waitNotice(t *testing.T, id ports.TaskID, run ports.RunID, kind ports.NoticeKind, state ports.NoticeState) ports.Notification {
	t.Helper()
	deadline := time.Now().Add(7 * time.Second)
	for time.Now().Before(deadline) {
		rows, err := f.store.NoticeHistory(f.ctx, id)
		must(t, err)
		for _, n := range rows {
			if n.Kind == kind && n.State == state && (kind == ports.NoticeWatchdog || n.DedupeKey == "failure:"+string(id)+":"+string(run)) {
				return n
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	rows, err := f.store.NoticeHistory(f.ctx, id)
	must(t, err)
	t.Fatalf("missing %s/%s for run %s, history: %+v", kind, state, run, rows)
	return ports.Notification{}
}

func TestRetryLineageFiveRunsAndReplacementDelivery(t *testing.T) {
	f := newRetryTest(t)
	_, sends := f.runObserver(t)
	id, firstRun := f.submit(t, "initial", f.base, nil)
	original := f.waitNotice(t, id, firstRun, ports.NoticeFailure, ports.NoticeSent)
	current := firstRun
	for i, cause := range []ports.FailureCause{ports.FailureModelNotFound, ports.FailureTLSReset, ports.FailureUpstream502, ports.FailureModelNotFound} {
		f.fail(cause, "fixture-model")
		if i == 3 {
			originalWorker := f.worker
			f.worker = func(req ports.WorkerRequest) ports.WorkerResult {
				f.git(req.Worktree, "commit", "--allow-empty", "-m", "WIP handoff")
				return originalWorker(req)
			}
		}
		current = f.resume(t, id, current)
		want := ports.NoticeSent
		if cause == ports.FailureModelNotFound {
			want = ports.NoticeCancelled
		}
		n := f.waitNotice(t, id, current, ports.NoticeFailure, want)
		if want == ports.NoticeCancelled && (n.Reason == nil || *n.Reason != "FAILURE_COALESCED") {
			t.Fatalf("unexpected disposition %+v", n)
		}
	}
	row, err := f.store.Task(f.ctx, id)
	must(t, err)
	wip := ports.GitOID(f.git(row.Worktree.Path, "rev-parse", "HEAD"))
	from := &ports.RetrySource{Task: id, Run: current, Commit: wip}
	wrongRun := *from
	wrongRun.Run = firstRun
	_, err = f.app.Validate(f.ctx, auth.LocalCaller(), f.source(t, wip, &wrongRun))
	requireCode(t, err, ports.ErrInvalidEvidence)
	f.fail(ports.FailureModelNotFound, "fixture-model")
	f.runs.fallback = true
	replacement, replacementRun := f.submit(t, "replacement", wip, from)
	n := f.waitNotice(t, replacement, replacementRun, ports.NoticeWatchdog, ports.NoticeCancelled)
	if n.Reason == nil || *n.Reason != "FAILURE_COALESCED" || n.ReceiptID != nil {
		t.Fatalf("Observer fallback disposition %+v", n)
	}
	f.runs.fallback = false
	unrelated, unrelatedRun := f.submit(t, "unrelated", wip, nil)
	f.waitNotice(t, unrelated, unrelatedRun, ports.NoticeFailure, ports.NoticeSent)
	otherTarget := f.target
	f.target = "23456789-1234-4234-9234-123456789abc"
	other, otherRun := f.submit(t, "other-audience", wip, from)
	f.waitNotice(t, other, otherRun, ports.NoticeFailure, ports.NoticeSent)
	f.target = otherTarget
	f.fail(ports.FailureModelNotFound, "")
	unknown, unknownRun := f.submit(t, "missing-binding", wip, from)
	f.waitNotice(t, unknown, unknownRun, ports.NoticeFailure, ports.NoticeSent)
	f.fail(ports.FailureModelNotFound, "fixture-model")
	_, err = f.app.Recover(f.ctx, auth.LocalCaller(), retryRecovery(t, f, replacement, replacementRun))
	must(t, err)
	_, err = f.app.Stop(f.ctx, auth.LocalCaller(), ports.Mutation{Target: ports.TaskTarget{TaskID: replacement}})
	must(t, err)
	// Let the STOP notice finish while its own state is still current.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rows, err := f.store.NoticeHistory(f.ctx, replacement)
		must(t, err)
		if len(rows) == 2 && rows[1].Kind == ports.NoticeStopped && rows[1].State == ports.NoticeSent {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	newEpisode := f.resume(t, replacement, replacementRun)
	f.waitNotice(t, replacement, newEpisode, ports.NoticeFailure, ports.NoticeSent)
	var failures, stops int
	for len(sends) != 0 {
		switch a := <-sends; a.Notice.Kind {
		case ports.NoticeFailure:
			failures++
		case ports.NoticeStopped:
			stops++
		default:
			t.Fatalf("unexpected logical send: %+v", a.Notice)
		}
	}
	if failures != 7 || stops != 1 {
		t.Fatalf("logical sends failures=%d stops=%d, want 7 and 1", failures, stops)
	}
	if got := f.waitNotice(t, id, firstRun, ports.NoticeFailure, ports.NoticeSent); !reflect.DeepEqual(original, got) {
		t.Fatalf("historical receipt changed: before=%+v after=%+v", original, got)
	}
	status := replyFrom(t, f.handler(), request(f.ctx, "GET", "/api/v1/tasks/"+string(id), "", ""))
	requireReply(t, status, "")
	public := decode[struct {
		Lineage ports.RetryLineage `json:"retry_lineage"`
		Runs    []struct {
			Run     ports.RunID                  `json:"run_id"`
			Kind    ports.RunKind                `json:"kind"`
			Cause   ports.FailureCause           `json:"failure_cause"`
			Notices []ports.InterventionDelivery `json:"failure_notices"`
		} `json:"run_history"`
	}](t, status.Data)
	if len(public.Lineage.Replacements) != 3 || len(public.Runs) != 5 || public.Runs[0].Kind != ports.RunInitial ||
		public.Runs[1].Kind != ports.RunResume || public.Runs[3].Cause != ports.FailureUpstream502 || public.Runs[4].Run != current ||
		len(public.Runs[1].Notices) != 1 || public.Runs[1].Notices[0].Reason != "FAILURE_COALESCED" {
		t.Fatalf("bad public history %s", status.Data)
	}
}

func retryRecovery(t *testing.T, f *retryTestFixture, id ports.TaskID, run ports.RunID) ports.RecoverRequest {
	t.Helper()
	evidence, err := f.store.RecoveryEvidence(f.ctx, id, run)
	must(t, err)
	return ports.RecoverRequest{Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: id}}, RunID: run,
		RecoveryToken: decode[struct {
			Token ports.SHA256 `json:"recovery_token"`
		}](t, evidence).Token,
		EvidenceSHA256: contract.SHA256([]byte("verified fixture process exit"))}
}

func TestRetryLineageCLIValidationAndReplayAfterRestart(t *testing.T) {
	f := newRetryTest(t)
	previous, run := f.submit(t, "source", f.base, nil)
	unrelated, otherRun := f.submit(t, "foreign-run", f.base, nil)
	source := &ports.RetrySource{Task: previous, Run: run}
	valid := f.source(t, f.base, source)
	_, err := f.app.Validate(f.ctx, auth.LocalCaller(), valid)
	must(t, err)
	bad := valid
	bad.RetryFrom = &ports.RetrySource{Task: previous, Run: otherRun}
	_, err = f.app.Submit(f.ctx, auth.LocalCaller(), ports.SubmitRequest{SpecSource: bad})
	requireCode(t, err, ports.ErrBindingChanged)
	bad.RetryFrom = &ports.RetrySource{Task: "task-00000000000000000000000000000000", Run: otherRun}
	_, err = f.app.Validate(f.ctx, auth.LocalCaller(), bad)
	requireCode(t, err, ports.ErrNotFound)
	foreignRoot := filepath.Join(f.root, "another-repo")
	must(t, os.Mkdir(foreignRoot, 0700))
	f.seed(t, taskTwo, runTwo, ports.Repository{Root: foreignRoot, Key: ports.RepoKey(filepath.Join(foreignRoot, ".git"))})
	bad.RetryFrom = &ports.RetrySource{Task: taskTwo, Run: runTwo}
	_, err = f.app.Validate(f.ctx, auth.LocalCaller(), bad)
	requireCode(t, err, ports.ErrBindingChanged)
	fakeWIP := ports.GitOID("1111111111111111111111111111111111111111")
	bad.RetryFrom = &ports.RetrySource{Task: previous, Run: run, Commit: fakeWIP}
	_, err = f.app.Validate(f.ctx, auth.LocalCaller(), bad)
	requireCode(t, err, ports.ErrBindingChanged)
	_, err = f.app.Submit(f.ctx, ports.Caller{Authority: ports.LocalAuthority, Origin: ports.OriginREST, Principal: "fixture"}, ports.SubmitRequest{SpecSource: valid})
	requireCode(t, err, ports.ErrForbidden)
	specPath := filepath.Join(f.root, "retry.json")
	must(t, os.WriteFile(specPath, valid.RawSpec, 0600))
	args := []string{"--repo", "@demo", "--spec", specPath, "--retry-from-task", string(previous), "--retry-from-run", string(run)}
	call := func(argv []string) envelope.Result {
		t.Helper()
		var out bytes.Buffer
		opts := cli.Options{Gateway: f.gw, Host: &host.Services{App: f.app, Queries: f.queries}, Out: &out, Err: &out}
		if exit := cli.Run(f.ctx, opts, argv); exit != 0 {
			t.Fatalf("%q returned %d: %s", argv, exit, out.String())
		}
		reply := decode[envelope.Result](t, out.Bytes())
		requireReply(t, reply, "")
		return reply
	}
	preview := call(append([]string{"project", "validate"}, args...))
	if got := decode[map[string]json.RawMessage](t, preview.Data)["retry_from"]; decode[ports.RetrySource](t, got) != *source {
		t.Fatalf("preview missing source: %s", preview.Data)
	}
	argv := append(append([]string{"run"}, args...), "--request-id", "cli-retry")
	first := call(argv)
	must(t, f.store.Close())
	must(t, f.journal.Close())
	store, err := sqlite.OpenLocal(f.ctx, f.path, f.app.Codec, "synthetic", false, f.process)
	must(t, err)
	t.Cleanup(func() { must(t, store.Close()) })
	journal, err := sqlite.OpenRequests(f.ctx, sqlite.RequestPath(f.path), f.app.Codec, false)
	must(t, err)
	t.Cleanup(func() { must(t, journal.Close()) })
	f.bindStore(store, journal)
	replay := call(argv)
	if !bytes.Equal(first.Data, replay.Data) {
		t.Fatalf("replayed submission changed: %s versus %s", first.Data, replay.Data)
	}
	id := decode[struct {
		Task ports.TaskID `json:"task_id"`
	}](t, first.Data).Task
	_, err = f.app.Submit(f.ctx, auth.LocalCaller(), ports.SubmitRequest{Key: new(ports.RequestKey("cli-retry")), SpecSource: bad})
	requireCode(t, err, ports.ErrRequestConflict)
	for _, target := range []ports.TaskID{previous, id, unrelated} {
		status := call([]string{"status", string(target)})
		got := decode[struct {
			Lineage ports.RetryLineage `json:"retry_lineage"`
		}](t, status.Data).Lineage
		want := ports.RetryRelation{Source: *source, Replacement: id}
		switch target {
		case previous:
			if len(got.Replacements) != 1 || got.Replacements[0] != want || got.Predecessor != nil {
				t.Fatalf("source status: %+v", got)
			}
		case id:
			if got.Predecessor == nil || *got.Predecessor != want || len(got.Replacements) != 0 {
				t.Fatalf("replacement status: %+v", got)
			}
		default:
			if got.Predecessor != nil || len(got.Replacements) != 0 {
				t.Fatalf("unrelated status: %+v", got)
			}
		}
	}
	f.queries.Auth = retryRestrictedStatus{Authorizer: f.queries.Auth, hidden: previous}
	view, err := f.queries.Status(f.ctx, auth.LocalCaller(), ports.StatusRequest{Target: ports.TaskTarget{TaskID: id}})
	must(t, err)
	if view.RetryLineage != nil {
		t.Fatalf("status exposed a relation without source access: %+v", view.RetryLineage)
	}
}

type retryRestrictedStatus struct {
	ports.Authorizer
	hidden ports.TaskID
}

func (a retryRestrictedStatus) Authorize(ctx context.Context, r ports.AuthorityRequest) (ports.AuthorizedScope, error) {
	if r.Operation == ports.OpStatus && r.Task != nil && r.Task.TaskID == a.hidden {
		return ports.AuthorizedScope{}, contract.Error(ports.ErrNotFound, nil)
	}
	return a.Authorizer.Authorize(ctx, r)
}
