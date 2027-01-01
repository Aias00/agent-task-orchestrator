package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

type hostCheckFixture struct {
	Owner    ports.ProcessIdentity
	Observer ports.ProcessIdentity
	Executor ports.ProcessIdentity
	Worker   ports.ProcessIdentity
}

func (f hostCheckFixture) detached() []ports.ProcessIdentity {
	return []ports.ProcessIdentity{f.Observer, f.Executor, f.Worker}
}

func TestHostCheckStopsDetachedCLIFixtures(t *testing.T) {
	if os.Getenv("ATO_INTEGRATION_GIT") != "1" {
		t.Skip("set ATO_INTEGRATION_GIT=1 to enable isolated Git fixtures")
	}
	if args := flag.Args(); len(args) == 2 {
		switch args[0] {
		case "ato-host-check-fixture", "ato-host-check-owner":
			// Stop even during setup or release waits. Detached CLI fixtures
			// have their own owner watches and shut down when this test exits.
			stop, err := watchFixtureOwner(filepath.Join(args[1], detachedFixtureOwnerFile), func() { os.Exit(1) })
			requireNoError(t, err)
			t.Cleanup(stop)
			if args[0] == "ato-host-check-owner" {
				runHostCheckOwner(t, args[1])
			} else {
				runHostCheckFixture(t, args[1])
			}
			return
		}
	}
	t.Run("host STOP", testHostCheckStop)
	t.Run("outer owner loss", testHostCheckOwnerLoss)
}

func hostCheckFixtureCommand(t *testing.T, role, dir string) []string {
	t.Helper()
	writeFixtureOwner(t, filepath.Join(dir, detachedFixtureOwnerFile))
	exe, err := os.Executable()
	requireNoError(t, err)
	return []string{exe, "-test.run=^TestHostCheckStopsDetachedCLIFixtures$", "--", role, dir}
}

func testHostCheckStop(t *testing.T) {
	f := legacyRuntimeCLI(t, fixtureFindOutput+fixtureWorkerOK)
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()

	type check struct {
		dir     string
		task    ports.TaskID
		run     ports.RunID
		fixture hostCheckFixture
	}
	layout := host.LayoutFromEnv()
	start := func() *check {
		t.Helper()
		c := &check{dir: t.TempDir()}
		argv, err := json.Marshal(hostCheckFixtureCommand(t, "ato-host-check-fixture", c.dir))
		requireNoError(t, err)
		spec := fmt.Sprintf(`{"objective":"Run a synthetic host check","scope":"fixture","authorization":"local fixture only",
			"agent":{"kind":"codex"},"acceptance":[{"id":"fixture","kind":"command","description":"fixture","checks":[%s]}]}`, argv)
		c.task = runtimeTaskID(t, f.call(t, append([]string{"run"}, f.spec(t, spec, "")...)...))
		t.Cleanup(func() {
			if t.Failed() {
				call, cancel := context.WithTimeout(context.Background(), 7*time.Second)
				defer cancel()
				_, _ = host.NewStopper(f.store, layout).Stop(call, ports.StopRequest{TaskID: c.task})
			}
		})
		active, err := f.store.ActiveRunID(ctx, c.task)
		requireNoError(t, err)
		if active == nil {
			t.Fatal("no active check run")
		}
		c.run = *active
		return c
	}
	selected, parallel := start(), start()
	for _, c := range []*check{selected, parallel} {
		c.fixture = readHostCheckFixture(t, ctx, c.dir)
		run, err := f.store.Run(ctx, c.run)
		requireNoError(t, err)
		if run.Child == nil || *run.Child != c.fixture.Owner {
			t.Fatalf("host check is not running the recorded fixture owner: %+v", run)
		}
		assertFixturesLive(t, ctx, 0, c.fixture.Owner)
		assertFixturesLive(t, ctx, c.fixture.Owner.PID, c.fixture.detached()...)
	}

	f.call(t, "stop", string(selected.task))
	requireRuntimeState(t, f, selected.task, "stopped", ports.ErrStopped)
	stopped, err := f.store.Run(ctx, selected.run)
	requireNoError(t, err)
	if !stopped.Stop || stopped.State != ports.RunSettled || stopped.Child != nil {
		t.Fatalf("host check did not settle STOP: %+v", stopped)
	}
	exit, cancelExit := context.WithTimeout(ctx, 8*time.Second)
	defer cancelExit()
	waitFixtureExits(t, exit, append(selected.fixture.detached(), selected.fixture.Owner)...)
	if fixtureFileExists(t, filepath.Join(selected.dir, "cleanup")) {
		t.Fatal("canceled test owner ran t.Cleanup")
	}

	assertFixturesLive(t, ctx, 0, append(parallel.fixture.detached(), parallel.fixture.Owner)...)
	requireNoError(t, os.WriteFile(filepath.Join(parallel.dir, "release"), nil, 0600))
	waitFixtureCondition(t, ctx, "parallel check to settle", func() bool {
		run, err := f.store.Run(ctx, parallel.run)
		requireNoError(t, err)
		return run.State == ports.RunSettled
	})
	row := requireRuntimeState(t, f, parallel.task, "completed", "")
	receipts, err := f.store.CurrentChecks(ctx, parallel.task, &parallel.run)
	requireNoError(t, err)
	if row.Stop || len(receipts) != 1 || receipts[0].State != "passed" {
		t.Fatalf("parallel check did not pass: %+v", receipts)
	}
	_, err = os.Stat(filepath.Join(parallel.dir, "cleanup"))
	requireNoError(t, err)
	waitFixtureExits(t, ctx, append(parallel.fixture.detached(), parallel.fixture.Owner)...)
}

func testHostCheckOwnerLoss(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	root := t.TempDir()
	dirs := []string{filepath.Join(root, "one"), filepath.Join(root, "two")}
	for _, dir := range dirs {
		requireNoError(t, os.Mkdir(dir, 0700))
	}
	owner := startFixtureProcess(t, root, hostCheckFixtureCommand(t, "ato-host-check-owner", root))
	identity, err := (platform.Inspector{}).Identify(ctx, owner.Process.Pid)
	requireNoError(t, err)
	var fixtures []hostCheckFixture
	for _, dir := range dirs {
		f := readHostCheckFixture(t, ctx, dir)
		assertFixturesLive(t, ctx, identity.PID, f.Owner)
		assertFixturesLive(t, ctx, f.Owner.PID, f.detached()...)
		fixtures = append(fixtures, f)
	}
	// Kill our own unreaped child, bypassing all of its t.Cleanup callbacks.
	requireNoError(t, owner.Process.Kill())
	if err := owner.Wait(); owner.ProcessState == nil || owner.ProcessState.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("fixture owner did not exit by signal: %v", err)
	}
	if fixtureFileExists(t, filepath.Join(root, "cleanup")) {
		t.Fatal("enclosing test owner ran t.Cleanup")
	}
	exit, cancelExit := context.WithTimeout(ctx, 8*time.Second)
	defer cancelExit()
	for i, f := range fixtures {
		waitFixtureExits(t, exit, f.Owner)
		waitFixtureExits(t, exit, f.detached()...)
		if fixtureFileExists(t, filepath.Join(dirs[i], "cleanup")) {
			t.Fatal("orphaned helper ran t.Cleanup")
		}
	}
}

func runHostCheckOwner(t *testing.T, root string) {
	t.Cleanup(func() { requireNoError(t, os.WriteFile(filepath.Join(root, "cleanup"), nil, 0600)) })
	for _, name := range []string{"one", "two"} {
		dir := filepath.Join(root, name)
		startFixtureProcess(t, dir, hostCheckFixtureCommand(t, "ato-host-check-fixture", dir))
	}
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()
	<-ctx.Done()
	t.Fatal("enclosing test owner was not terminated")
}

func startFixtureProcess(t *testing.T, dir string, argv []string) *exec.Cmd {
	t.Helper()
	log, err := os.Create(filepath.Join(dir, "fixture.log"))
	requireNoError(t, err)
	defer log.Close()
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir, cmd.Stdout, cmd.Stderr = dir, log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	requireNoError(t, cmd.Start())
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	return cmd
}

func readHostCheckFixture(t *testing.T, ctx context.Context, dir string) hostCheckFixture {
	t.Helper()
	var fixture hostCheckFixture
	waitFixtureCondition(t, ctx, "detached fixtures to start in "+dir, func() bool {
		raw, err := os.ReadFile(filepath.Join(dir, "ready"))
		if os.IsNotExist(err) {
			return false
		}
		requireNoError(t, err)
		requireNoError(t, json.Unmarshal(raw, &fixture))
		return true
	})
	t.Cleanup(func() {
		if t.Failed() {
			cleanup, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			(platform.Inspector{}).StopObservedProcesses(cleanup, append(fixture.detached(), fixture.Owner))
		}
	})
	return fixture
}

func assertFixturesLive(t *testing.T, ctx context.Context, outsideGroup int, ids ...ports.ProcessIdentity) {
	t.Helper()
	for _, id := range ids {
		obs, err := (platform.Inspector{}).Inspect(ctx, id)
		requireNoError(t, err)
		if obs.Disposition != ports.ProcessLive || obs.GroupID == nil || *obs.GroupID == outsideGroup {
			t.Fatalf("fixture was not live outside group %d: %+v", outsideGroup, obs)
		}
	}
}

func waitFixtureExits(t *testing.T, ctx context.Context, ids ...ports.ProcessIdentity) {
	t.Helper()
	for _, id := range ids {
		waitFixtureCondition(t, ctx, fmt.Sprintf("fixture process %d to exit", id.PID), func() bool {
			obs, err := (platform.Inspector{}).Inspect(ctx, id)
			requireNoError(t, err)
			return obs.Disposition == ports.ProcessAbsent || obs.Disposition == ports.ProcessExited || obs.Disposition == ports.ProcessOther
		})
	}
}

func runHostCheckFixture(t *testing.T, dir string) {
	// The host check can kill this test before TempDir cleanup runs.
	t.Setenv("TMPDIR", dir)
	t.Setenv("GOTMPDIR", dir)
	t.Cleanup(func() { requireNoError(t, os.WriteFile(filepath.Join(dir, "cleanup"), nil, 0600)) })
	f := legacyRuntimeCLI(t, fixtureFindOutput+`
touch "$ATO_FIXTURE_ROOT/worker-ready"
while [ ! -e "$ATO_FIXTURE_ROOT/release-worker" ]; do /bin/sleep 0.05; done
`+fixtureWorkerOK)
	observer := value[ports.ObserverReport](t, f.call(t, "system", "observer-start"))
	if !observer.Current || observer.Process == nil {
		t.Fatalf("Observer did not start: %+v", observer)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 7*time.Second)
		defer cancel()
		_, err := host.LayoutFromEnv().StopObserver(ctx)
		requireNoError(t, err)
	})
	services, err := host.Bootstrap(t.Context())
	requireNoError(t, err)
	t.Cleanup(func() { requireNoError(t, services.Close()) })
	const worker = `{"objective":"Hold synthetic worker","scope":"fixture","authorization":"local fixture only",
		"agent":{"kind":"codex"},"acceptance":[{"id":"check","kind":"command","description":"fixture","checks":[["/usr/bin/true"]]}]}`
	args := f.spec(t, worker, `,"max_parallel":1,"children":[{"child_key":"held","depends_on":[],"worker_contract":`+worker+`}]`)
	id := runtimeTaskID(t, f.call(t, append([]string{"run", "--request-id", "host-check-fixture"}, args...)...))
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()
	requireNoError(t, services.ParentEngine.TickLocal(ctx, id))
	p, err := services.Parents.Parent(ctx, id)
	requireNoError(t, err)
	if len(p.Children) != 1 || p.Children[0].RunID == nil {
		t.Fatalf("missing fixture run: %s", p.Document)
	}
	runID := *p.Children[0].RunID
	var run ports.RunRecord
	waitFixtureCondition(t, ctx, "fixture worker readiness", func() bool {
		var err error
		run, err = f.store.Run(ctx, runID)
		requireNoError(t, err)
		return run.Executor != nil && run.Child != nil && fixtureFileExists(t, filepath.Join(f.root, "worker-ready"))
	})
	owner, err := (platform.Inspector{}).Identify(ctx, os.Getpid())
	requireNoError(t, err)
	ready, err := json.Marshal(hostCheckFixture{Owner: owner, Observer: *observer.Process, Executor: *run.Executor, Worker: *run.Child})
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(filepath.Join(dir, "pending"), ready, 0600))
	requireNoError(t, os.Rename(filepath.Join(dir, "pending"), filepath.Join(dir, "ready")))
	waitFixtureCondition(t, ctx, "normal release", func() bool {
		return fixtureFileExists(t, filepath.Join(dir, "release"))
	})
	requireNoError(t, os.WriteFile(filepath.Join(f.root, "release-worker"), nil, 0600))
	waitFixtureCondition(t, ctx, "worker to settle", func() bool {
		run, err := f.store.Run(ctx, runID)
		requireNoError(t, err)
		if run.State != ports.RunSettled {
			return false
		}
		if run.Outcome == nil || *run.Outcome != "completed" || run.Child != nil {
			t.Fatalf("worker failed on normal release: %+v", run)
		}
		return true
	})
}

func fixtureFileExists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Stat(path)
	if os.IsNotExist(err) {
		return false
	}
	requireNoError(t, err)
	return true
}

func waitFixtureCondition(t *testing.T, ctx context.Context, label string, ready func() bool) {
	t.Helper()
	tick := time.NewTicker(30 * time.Millisecond)
	defer tick.Stop()
	for !ready() {
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %s", label)
		}
	}
}
