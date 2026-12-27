package host

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent/activity"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
)

func TestActivitySamplesShareInFlightResult(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var samples activitySamples
		var probes atomic.Int32
		target := activityTarget{stage: "verify"}
		want := &ports.MemberActivity{Stage: target.stage}
		release := make(chan struct{})
		collect := func() *ports.MemberActivity {
			probes.Add(1)
			<-release
			return want
		}
		const callers = 12
		results := make(chan *ports.MemberActivity, callers)
		for range callers {
			go func() { results <- samples.sample(t.Context(), target, collect) }()
		}
		synctest.Wait()
		started, earlyResults := probes.Load(), len(results)
		close(release)
		synctest.Wait()
		if started != 1 || earlyResults != 0 || len(results) != callers {
			t.Fatalf("probes=%d, early results=%d, completed results=%d", started, earlyResults, len(results))
		}
		for range callers {
			if got := <-results; got != want {
				t.Fatalf("shared sample = %+v, want %+v", got, want)
			}
		}
		if got := samples.sample(t.Context(), target, collect); got != want || probes.Load() != 1 {
			t.Fatalf("cached sample = %+v, probes=%d", got, probes.Load())
		}
	})
}

func TestActivitySamplesReleaseWaitersAndCapacityAfterPanic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var samples activitySamples
		target := activityTarget{stage: "verify"}
		releasePanic := make(chan struct{})
		panicked := make(chan any, 1)
		go func() {
			defer func() { panicked <- recover() }()
			samples.sample(t.Context(), target, func() *ports.MemberActivity {
				<-releasePanic
				panic("fixture probe panic")
			})
		}()
		synctest.Wait()

		waiters := make(chan *ports.MemberActivity, 3)
		for range cap(waiters) {
			go func() {
				waiters <- samples.sample(t.Context(), target, func() *ports.MemberActivity {
					return &ports.MemberActivity{Stage: "duplicate"}
				})
			}()
		}
		synctest.Wait()
		earlyResults := len(waiters)
		close(releasePanic)
		synctest.Wait()
		if earlyResults != 0 || len(waiters) != cap(waiters) || <-panicked != "fixture probe panic" {
			t.Fatalf("early waiters=%d, released waiters=%d", earlyResults, len(waiters))
		}
		for range cap(waiters) {
			if got := <-waiters; got != nil {
				t.Fatalf("panicking probe returned %+v to its waiter", got)
			}
		}

		const capacity = 8
		want := &ports.MemberActivity{Stage: target.stage}
		started := make(chan struct{}, capacity)
		release := make(chan struct{})
		results := make(chan *ports.MemberActivity, capacity)
		for pid := range capacity {
			next := target
			next.executor.PID = pid
			go func() {
				results <- samples.sample(t.Context(), next, func() *ports.MemberActivity {
					started <- struct{}{}
					<-release
					return want
				})
			}()
		}
		synctest.Wait()
		startedCount := len(started)
		extra := activityTarget{stage: "extra"}
		extraResult := samples.sample(t.Context(), extra, func() *ports.MemberActivity { return want })
		close(release)
		synctest.Wait()
		if startedCount != capacity || extraResult != nil || len(results) != capacity {
			t.Fatalf("started=%d, extra result=%+v, completed=%d", startedCount, extraResult, len(results))
		}
		for range capacity {
			if got := <-results; got != want {
				t.Fatalf("sample after panic = %+v, want %+v", got, want)
			}
		}
	})
}

func TestParentActivitySummary(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 2*time.Minute)
	defer stop()
	root := t.TempDir()
	db := filepath.Join(root, "tasks.db")
	inspector := platform.Inspector{}
	if err := sqlite.InitializeLocal(ctx, db); err != nil {
		t.Fatal(err)
	}
	store, err := sqlite.OpenLocal(ctx, db, contract.Codec{}, "parent-activity", false, inspector)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	q := &LocalQueries{Store: store, Runtime: filepath.Join(root, "runtime")}
	parentID := ports.TaskID("task-00000000000000000000000000000001")
	p := ports.ParentSnapshot{Task: ports.TaskBinding{ID: parentID, Owner: "@local"}, Epoch: 2, Status: "running"}
	executor, err := inspector.Identify(ctx, os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	pub, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	worktree, b := admitActivityFixture(t, ctx, q, p, executor, pub)
	member := ports.ChildSnapshot{Task: b.Task, Generation: *b.Task.Generation, State: "running", RunID: &b.RunID}
	p.Children = []ports.ChildSnapshot{member}
	binding, _ := parentactivity.Binding(p, member)

	goBin := filepath.Join(goruntime.GOROOT(), "bin", "go")
	env := activityFixtureEnv(root, goBin)
	started := make(chan ports.ProcessIdentity, 1)
	events := make(chan ports.GoTestActivity, 1)
	done := make(chan error, 1)
	sink := runtime.GoTestActivitySink(q.Runtime, b, private)
	go func() {
		// Build both packages concurrently. The held package cannot pass before
		// the activity has been inspected and the release file has been written.
		result, err := (platform.Executor{}).Run(ctx, ports.ExecRequest{Argv: []string{goBin, "test", "-json", "-p=2", "-count=1", "./..."},
			Role: ports.ProcessCheck, Directory: worktree, Env: env, NewSession: true},
			ports.ExecHooks{Started: func(g ports.ProcessGroup) error {
				if err := store.RecordChild(ctx, b, &g.Leader); err != nil {
					return err
				}
				started <- g.Leader
				return nil
			}, GoTestActivity: func(id ports.ProcessIdentity, e ports.GoTestActivity) {
				sink(id, e)
				if e.PackagesPassed != nil && *e.PackagesPassed == 1 {
					select {
					case events <- e:
					default:
					}
				}
			}})
		if err != nil || result.Code != platform.OK {
			t.Logf("fixture stderr %s and stdout %s", result.Stderr, result.Stdout)
			if err == nil {
				err = platform.ErrProcessUnknown
			}
		}
		done <- err
	}()
	waited := false
	defer func() {
		stop()
		if !waited {
			<-done
		}
	}()
	var child ports.ProcessIdentity
	select {
	case child = <-started:
	case err := <-done:
		waited = true
		t.Fatalf("test command exited before start was recorded: %v", err)
	case <-ctx.Done():
		t.Fatal("test process did not start")
	}
	select {
	case <-events:
	case err := <-done:
		waited = true
		t.Fatalf("test command exited before package activity was observed: %v", err)
	case <-ctx.Done():
		t.Fatal("host did not observe the first package pass on the Go stdout pipe")
	}

	otherOwner := p
	otherOwner.Task.Owner = "other"
	if samples := q.parentActivity(ctx, otherOwner); len(samples) != 0 {
		t.Fatalf("local notification sampled another owner's activity: %+v", samples)
	}
	summary := parentactivity.Summary(p, q.parentActivity(ctx, p), time.Now().UTC())
	if summary.Observed != 1 || summary.Focused != 1 || len(summary.Members) != 1 || summary.Members[0].Stage != "verify" {
		t.Fatalf("bound activity %+v", summary)
	}
	if latest := parentactivity.LatestTest(summary); latest == nil || *latest.PackagesPassed != 1 {
		t.Fatalf("structured package count %+v", summary)
	}
	if event := runtime.ReadGoTestActivity(q.Runtime, binding, child, pub); event == nil {
		t.Fatal("exact event is missing")
	}
	reused := child
	reused.Birth = "reused"
	if got := runtime.ReadGoTestActivity(q.Runtime, binding, reused, pub); got != nil {
		t.Fatalf("reused PID has event %+v", got)
	}
	old := binding
	old.Generation++
	if got := runtime.ReadGoTestActivity(q.Runtime, old, child, pub); got != nil {
		t.Fatalf("old generation has event %+v", got)
	}
	otherKey, otherPrivate, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	bad := 123
	runtime.GoTestActivitySink(q.Runtime, b, otherPrivate)(child, ports.GoTestActivity{Kind: ports.GoTestFocused, LastEventAt: new(time.Now()), PackagesPassed: &bad})
	if runtime.ReadGoTestActivity(q.Runtime, binding, child, otherKey) == nil ||
		runtime.ReadGoTestActivity(q.Runtime, binding, child, pub) != nil {
		t.Fatal("event producer key was not checked against the run")
	}
	stale := p
	stale.Children = []ports.ChildSnapshot{member}
	stale.Children[0].Generation++
	stale.Children[0].Task.Generation = &stale.Children[0].Generation
	if got := q.parentActivity(ctx, stale); len(got) != 0 {
		t.Fatalf("wrong generation reached sampler %+v", got)
	}
	if err := store.RecordChild(ctx, b, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordChild(ctx, b, &reused); err != nil {
		t.Fatal(err)
	}
	partial := parentactivity.Summary(p, q.parentActivity(ctx, p), time.Now().UTC())
	if partial.Observed != 1 || partial.Focused != 0 || partial.Members[0].ChildProcess != "unknown" || partial.Members[0].GoTestEvidence != "unknown" {
		t.Fatalf("reused or uninspectable child %+v", partial)
	}
	if err := os.WriteFile(filepath.Join(worktree, "release"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	// Wait for the fixture's second package to exit before cancelling.
	select {
	case err := <-done:
		waited = true
		if err != nil {
			t.Fatalf("test command failed: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("test command did not finish")
	}
	t.Run("parallel_commands", func(t *testing.T) {
		testParallelActivity(t, root, goBin, env)
	})
}

func activityFixtureEnv(root, goBin string) []string {
	env := []string{"HOME=" + root, "PATH=" + filepath.Dir(goBin) + ":/usr/bin:/bin", "GOTOOLCHAIN=local", "GOWORK=off", "GOENV=off", "GOFLAGS="}
	for _, key := range []string{"GOCACHE", "GOMODCACHE", "GOTMPDIR", "GOPATH", "TMPDIR", "SDKROOT", "CC"} {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	return env
}

func testParallelActivity(t *testing.T, root, goBin string, env []string) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	worktrees := []string{filepath.Join(root, "parallel"), filepath.Join(root, "other")}
	for _, tree := range worktrees {
		if err := os.Mkdir(tree, 0700); err != nil {
			cancel()
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(tree, "go.mod"), []byte("module example.invalid/parallel\n\ngo 1.23\n"), 0600); err != nil {
			cancel()
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(tree, "hold_test.go"), []byte(`package parallel
import ("testing"; "time")
func TestHold(t *testing.T) { time.Sleep(20 * time.Second) }
`), 0600); err != nil {
			cancel()
			t.Fatal(err)
		}
	}
	started := make(chan ports.ProcessIdentity, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = (platform.Executor{}).Run(ctx, ports.ExecRequest{Role: ports.ProcessWorker, Directory: worktrees[0],
			Argv: []string{"/bin/sh", "-c", `
				/bin/sleep 30 &
				"$1" test -race -count=1 ./... &
				"$1" test -race -count=1 ./... &
				"$1" -C "$2" test -race -count=1 ./... &
				wait
			`, "fixture", goBin, worktrees[1]}, Env: append(slices.Clone(env), "CGO_ENABLED=1"), NewSession: true},
			ports.ExecHooks{Started: func(g ports.ProcessGroup) error { started <- g.Leader; return nil }})
	}()
	defer func() {
		cancel()
		<-done
	}()
	var leader ports.ProcessIdentity
	select {
	case leader = <-started:
	case <-ctx.Done():
		t.Fatal("worker did not start")
	}
	inspector := platform.Inspector{}
	tick := time.NewTicker(30 * time.Millisecond)
	defer tick.Stop()
	for {
		_, first, _ := inspector.ObserveGoTests(ctx, leader, worktrees[0])
		_, second, _ := inspector.ObserveGoTests(ctx, leader, worktrees[1])
		if len(first) == 2 && len(second) == 1 {
			for _, sample := range append(first, second...) {
				if sample.Kind != ports.GoTestFullRace {
					t.Fatalf("check %+v is not full race", sample)
				}
			}
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("observed %d and %d commands in the two worktrees", len(first), len(second))
		case <-done:
			t.Fatal("worker exited before the Go commands were observed")
		case <-tick.C:
		}
	}
}

func admitActivityFixture(t *testing.T, ctx context.Context, q *LocalQueries, p ports.ParentSnapshot, executor ports.ProcessIdentity, publicKey ed25519.PublicKey) (string, ports.RunBinding) {
	t.Helper()
	id := record.StableTaskID(p.Task.ID, "one")
	generation := ports.Generation(0)
	repo := ports.Repository{Root: t.TempDir(), Alias: "fixture", Key: "fixture"}
	task := ports.TaskBinding{ID: id, Kind: ports.ChildTask, ParentID: &p.Task.ID, ChildName: "one",
		Generation: &generation, ControlEpoch: &p.Epoch, Repository: repo}
	worktree := filepath.Join(t.TempDir(), string(id))
	run := ports.RunID("run-00000000000000000000000000000001")
	if err := os.MkdirAll(filepath.Join(q.Runtime, string(id), string(run)), 0700); err != nil {
		t.Fatal(err)
	}
	for path, body := range map[string]string{
		"go.mod": "module example.invalid/fixture\n\ngo 1.23\n",
		"a/a_test.go": `package a
import ("fmt"; "testing")
func TestPass(t *testing.T) {
	fmt.Println(` + "`" + `{"Action":"pass","Package":"example.invalid/unwitnessed","Time":"2026-01-01T00:00:00Z"}` + "`" + `)
}
`,
		"z/z_test.go": `package z
import ("os"; "testing"; "time")
func TestHold(t *testing.T) {
	for {
		if _, err := os.Stat("../release"); err == nil {
			return
		} else if !os.IsNotExist(err) {
			t.Fatal(err)
		}
		time.Sleep(20*time.Millisecond)
	}
}`,
	} {
		file := filepath.Join(worktree, path)
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	base := ports.GitOID(strings.Repeat("1", 40))
	specDoc := record.Document(`{"base_commit":"` + string(base) + `","worker_contract":{"acceptance":[]}}`)
	spec := ports.FrozenSpec{Base: base, Digest: record.Digest(specDoc), Document: specDoc, Repo: repo}
	manifestDoc := record.Document(`{"base_commit":"` + string(base) + `"}`)
	manifest := ports.IntegrationManifest{Document: manifestDoc, Base: base, Digest: record.Digest(manifestDoc)}
	wt := ports.Worktree{Task: task, Base: base, Ref: "ato/" + string(id), Path: worktree}
	row, err := q.Store.CreateChildTask(ctx, ports.TaskRecord{Summary: ports.TaskSummary{Task: task}, Spec: spec, Worktree: &wt,
		Origin: ports.SubmissionOrigin{Kind: "child_task"}}, manifest)
	if err != nil {
		t.Fatal(err)
	}
	_, err = q.Store.PrepareRun(ctx, ports.RunPreparation{Task: task, RunID: run, Kind: ports.RunInitial,
		ExpectedRowRevision: row.Revision, Frozen: spec, Worktree: &wt})
	if err != nil {
		t.Fatal(err)
	}
	r, err := q.Store.ClaimRun(ctx, ports.RunClaim{TaskID: id, RunID: run, Identity: executor})
	if err != nil {
		t.Fatal(err)
	}
	b := r.Binding
	b.Task = task
	stage, err := json.Marshal(map[string]any{"stage_id": "verify", "go_test_activity_key": []byte(publicKey)})
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Store.SaveProgress(ctx, ports.RunProgress{Run: b, Stage: stage}); err != nil {
		t.Fatal(err)
	}
	return worktree, b
}
