package integrationtests

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/application"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func TestAutoParallelWorkflow(t *testing.T) {
	t.Setenv("ATO_INTEGRATION_GIT", "1")
	// Control the scheduler's runtime signal independently of the host CPU count.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(2))
	nine := []graphChild{
		{name: "M"}, {name: "P", dependsOn: []string{"M"}},
		{name: "R"}, {name: "C", dependsOn: []string{"R"}},
		{name: "B"}, {name: "F", dependsOn: []string{"B"}}, {name: "S", dependsOn: []string{"B"}},
		{name: "X", dependsOn: []string{"C"}}, {name: "H", dependsOn: []string{"P", "C"}},
	}
	t.Run("transports", func(t *testing.T) { testParallelTransports(t, nine) })
	type step struct{ finish, launch string }
	for _, tc := range []struct {
		name  string
		mode  any
		nodes []graphChild
		// Each step settles the named runs, then observes one scheduler tick.
		steps []step
	}{
		{"nine_critical_branch_first", "auto", nine, []step{
			{"", "R M"}, {"R", "B"}, {"M", "C"}, {"C", "P"}, {"P", "H"},
			{"B", "F"}, {"H", "S"}, {"F", "X"}, {"X S", parent.Final},
		}},
		{"nine_slow_critical_branch", "auto", nine, []step{
			{"", "R M"}, {"M", "B"}, {"B", "P"}, {"P", "F"}, {"F", "S"}, {"S", ""},
			{"R", "C"}, {"C", "H X"}, {"H X", parent.Final},
		}},
		{"nine_fixed_two", 2, nine, []step{
			{"", "B M"}, {"B M", "R F"}, {"R F", "C P"}, {"C P", "S H"}, {"S H", "X"}, {"X", parent.Final},
		}},
		{"chain", "auto", []graphChild{{name: "a"}, {name: "b", dependsOn: []string{"a"}}, {name: "c", dependsOn: []string{"b"}}},
			[]step{{"", "a"}, {"a", "b"}, {"b", "c"}, {"c", parent.Final}}},
		{"fan_out_and_join", "auto", []graphChild{
			{name: "root"}, {name: "a", dependsOn: []string{"root"}}, {name: "b", dependsOn: []string{"root"}},
			{name: "c", dependsOn: []string{"root"}}, {name: "join", dependsOn: []string{"a", "b", "c"}},
		}, []step{{"", "root"}, {"root", "a b"}, {"b", "c"}, {"c", ""}, {"a", "join"}, {"join", parent.Final}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := submitParallelGraph(t, tc.mode, tc.nodes...)
			start := time.Now()
			for _, step := range tc.steps {
				advanceParallelGraph(t, f, step.finish, step.launch)
			}
			done := advanceParallelGraph(t, f, parent.Final, "")
			if done.Status != "completed" || done.Final.Artifact == nil || len(f.launched) != len(tc.nodes)+1 {
				t.Fatalf("incomplete parent: %s, launches=%d", done.Status, len(f.launched))
			}
			t.Logf("measured fixture elapsed including host checks and final verification: %s, worker order %v", time.Since(start), f.worker.calls)
		})
	}
	t.Run("manual_gate", testParallelGate)
	t.Run("overlapping_workers", testParallelWorkerOverlap)
	t.Run("capacity_and_restart", testParallelRestart)
	t.Run("stop", testParallelStop)
	t.Run("sqlite_slots", func(t *testing.T) { testParallelController(t, false) })
	if os.Getenv("ATO_INTEGRATION_POSTGRES") == "1" {
		t.Run("postgres_slots", func(t *testing.T) { testParallelController(t, true) })
	}
}

func submitParallelGraph(t *testing.T, mode any, children ...graphChild) *gitGraphFixture {
	t.Helper()
	var checks []string
	for _, ch := range children {
		checks = append(checks, "test -f "+ch.name+".txt")
	}
	f, raw := prepareGitGraph(t, 1, strings.Join(checks, " && "), false, children...)
	wireParallelGraph(f)
	spec := decode[map[string]any](t, raw)
	spec["max_parallel"] = mode
	body := submitBody(t, []byte(jsonText(t, spec)))
	reply := replyFrom(t, f.handler(), request(f.ctx, "POST", "/api/v1/tasks", body, "parallel-graph"))
	requireReply(t, reply, "")
	f.parentID = decode[struct {
		ID ports.TaskID `json:"task_id"`
	}](t, reply.Data).ID
	row, err := f.authority.Parent(f.ctx, f.parentID)
	must(t, err)
	wantLimit := ports.ParentParallelLimit
	if limit, ok := mode.(int); ok {
		wantLimit = limit
	}
	if row.Definition.AutoParallel != (mode == ports.ParentParallelAuto) || row.Definition.MaxParallel != wantLimit {
		t.Fatalf("saved mode = auto:%t limit:%d, submitted %v", row.Definition.AutoParallel, row.Definition.MaxParallel, mode)
	}
	return f
}

func wireParallelGraph(f *gitGraphFixture) {
	trust := host.LocalTrust{Parents: f.authority, Rows: f.store, Repos: f.queries.Repos}
	f.app.Authorization, f.queries.Auth, f.gw.Backend.Authorizer = trust, trust, trust
	f.app.Codec, f.gw.Backend.Codec = f.executor.Codec, f.executor.Codec
	f.app.Worktrees, f.app.Products, f.queries.Git = f.repoGit, f.repoGit, f.repoGit
	backend := f.engine.Backend.(parent.LocalBackend)
	backend.Runtime = historicalChildRuntime{store: f.store, ChildRuntime: &host.RuntimeHost{App: f.app, Queries: f.queries}}
	f.engine.Backend = backend
	commands := &application.ParentCommands{Local: f.app, Engine: f.engine, Service: parent.Service{Authority: f.authority, Auth: trust}}
	f.app.Parent, f.queries.Parent = commands, commands
}

// The fixture captures durable launches. Complete selected runs explicitly
// through the real executor, so the observation order needs no elapsed delays.
func advanceParallelGraph(t *testing.T, f *gitGraphFixture, finish, launch string) ports.ParentSnapshot {
	t.Helper()
	for _, name := range strings.Fields(finish) {
		i := slices.IndexFunc(f.launched, func(p ports.RunPreparation) bool { return p.Task.ChildName == name })
		if i < 0 {
			t.Fatalf("cannot finish %s before dispatch", name)
		}
		must(t, f.executor.Execute(f.ctx, f.launched[i]))
	}
	before := len(f.launched)
	p := f.tick(t)
	var got []string
	for _, run := range f.launched[before:] {
		name := run.Task.ChildName
		got = append(got, name)
		child := teamChild(t, p, name)
		if child.Manifest == nil || run.VerificationOnly != (name == parent.Final) {
			t.Fatalf("launch %s not bound to its durable manifest and run", name)
		}
		if child.State != "unknown" && (child.RunID == nil || *child.RunID != run.RunID) {
			t.Fatalf("child %s lacks a durable run binding in state %s", name, child.State)
		}
		for _, pin := range child.Manifest.Dependencies {
			up := teamChild(t, p, pin.ChildName)
			if up.State != "passed" || up.Artifact == nil || up.Artifact.ProductID != pin.ProductID || up.Artifact.RunID != pin.RunID {
				t.Fatalf("launch %s consumed unverified %s in state %s", name, pin.ChildName, up.State)
			}
		}
	}
	if !slices.Equal(got, strings.Fields(launch)) {
		t.Fatalf("after finishing %q, new launches %v, want %q, parent %s", finish, got, launch, p.Status)
	}
	return p
}

func testParallelWorkerOverlap(t *testing.T) {
	f := submitParallelGraph(t, ports.ParentParallelAuto, graphChild{name: "first"}, graphChild{name: "second"})
	advanceParallelGraph(t, f, "", "first second")
	entered := make(chan string, 2)
	release := make(chan struct{})
	f.executor.Workers[ports.ProviderCodex] = workflowFixtureWorker(func(_ context.Context, req ports.WorkerRequest) (ports.WorkerResult, error) {
		entered <- req.Worktree
		<-release
		return (&graphWorker{}).RunWorker(f.ctx, req)
	})
	results := make(chan error, 2)
	for _, run := range f.launched {
		go func() { results <- f.executor.Execute(f.ctx, run) }()
	}
	settled := 0
	defer func() {
		close(release)
		for ; settled < 2; settled++ {
			if err := <-results; err != nil {
				t.Error(err)
			}
		}
	}()
	deadline := time.NewTimer(20 * time.Second)
	defer deadline.Stop()
	worktrees := map[string]bool{}
	for range 2 {
		select {
		case path := <-entered:
			worktrees[path] = true
		case err := <-results:
			settled++
			t.Fatalf("worker exited before both runs reached the barrier: %v", err)
		case <-deadline.C:
			t.Fatal("both admitted workers must reach the barrier")
		}
	}
	if len(worktrees) != 2 {
		t.Fatal("concurrent runs shared a worktree")
	}
}

func testParallelGate(t *testing.T) {
	f := submitParallelGraph(t, "auto", graphChild{name: "source", manual: true},
		graphChild{name: "consumer", dependsOn: []string{"source"}}, graphChild{name: "other"})
	advanceParallelGraph(t, f, "", "source other")
	waiting := advanceParallelGraph(t, f, "source other", "")
	up := teamChild(t, waiting, "source")
	consumer := teamChild(t, waiting, "consumer")
	if up.State != "awaiting_acceptance" || up.Artifact == nil || consumer.State != "pending" || consumer.Manifest != nil {
		t.Fatalf("manual gate bypassed: %s", waiting.Document)
	}
	advanceParallelGraph(t, f, "", "")
	acceptRepairRun(t, f, up)
	next := advanceParallelGraph(t, f, "", "consumer")
	if pins := teamChild(t, next, "consumer").Manifest.Dependencies; len(pins) != 1 || pins[0].ProductID != up.Artifact.ProductID {
		t.Fatalf("consumer did not pin the accepted product: %+v", pins)
	}
}

// Reopen the SQLite checkpoint and recompose the engine with the same
// durable child store and the original launch recorder.
func restartParallelEngine(t *testing.T, f *gitGraphFixture) {
	t.Helper()
	must(t, f.authority.Close())
	db, err := sqlite.OpenParents(f.ctx, f.path, f.executor.Codec, false)
	must(t, err)
	t.Cleanup(func() { must(t, db.Close()) })
	backend := f.engine.Backend.(parent.LocalBackend)
	f.engine = parent.NewLocalEngine(db, backend, f.repoGit, f.store)
	f.authority = db
	f.executor.ParentStopped = db.ParentStopped
	wireParallelGraph(f)
}

func testParallelRestart(t *testing.T) {
	f := submitParallelGraph(t, "auto", graphChild{name: "a"}, graphChild{name: "b"}, graphChild{name: "c"}, graphChild{name: "d"})
	backend := f.engine.Backend
	f.engine.Backend = graphAdmissionFault{ChildBackend: backend}
	first := advanceParallelGraph(t, f, "", "a b")
	if teamChild(t, first, "a").State != "unknown" {
		t.Fatal("lost launch acknowledgement released the reservation")
	}
	f.engine.Backend = backend
	restartParallelEngine(t, f)
	advanceParallelGraph(t, f, "", "")
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	advanceParallelGraph(t, f, "b", "")
	runtime.GOMAXPROCS(2)
	after := advanceParallelGraph(t, f, "", "c")
	if !after.Definition.AutoParallel || teamChild(t, after, "a").RunID == nil || *teamChild(t, after, "a").RunID != f.launched[0].RunID {
		t.Fatal("recovery changed the dispatch binding or mode")
	}
	a := f.launched[0]
	runs, err := f.store.Runs(f.ctx, a.Task.ID)
	must(t, err)
	if len(runs) != 1 || runs[0].Binding.RunID != a.RunID {
		t.Fatalf("recovery created an extra run for a: %+v", runs)
	}
	advanceParallelGraph(t, f, "a", "d")
	advanceParallelGraph(t, f, "c d", parent.Final)
	if p := advanceParallelGraph(t, f, parent.Final, ""); p.Status != "completed" {
		t.Fatalf("recovered graph: %s", p.Status)
	}
}

func testParallelStop(t *testing.T) {
	f := submitParallelGraph(t, "auto", graphChild{name: "a"}, graphChild{name: "b"}, graphChild{name: "c"})
	advanceParallelGraph(t, f, "", "a b")
	path := "/api/v1/tasks/" + string(f.parentID) + "/stop"
	stop := func() {
		h := f.handler()
		requireReply(t, replyFrom(t, h, request(f.ctx, "POST", path, "{}", "stop-parallel")), "")
	}
	stop()
	restartParallelEngine(t, f)
	stop()
	advanceParallelGraph(t, f, "a b", "")
	p := advanceParallelGraph(t, f, "", "")
	if !p.Stop || p.Status != "stopped" || len(f.worker.calls) != 0 || teamChild(t, p, "c").State != "pending" || p.Final.RunID != nil {
		t.Fatalf("STOP after restart: worker calls %v, parent %s", f.worker.calls, p.Document)
	}
}

func testParallelTransports(t *testing.T, children []graphChild) {
	f, raw := prepareGitGraph(t, 1, "true", false, children...)
	wireParallelGraph(f)
	spec := decode[map[string]any](t, raw)
	spec["max_parallel"] = "auto"
	data := []byte(jsonText(t, spec))
	h := f.handler()
	args := map[string]any{"repo": f.repo.Alias, "spec": spec}
	rest := replyFrom(t, h, request(f.ctx, "POST", "/api/v1/validate", submitBody(t, data), ""))
	mcp := workflowMCP(t, f.localFixture, h, "ato_validate", args)
	path := filepath.Join(f.root, "graph.json")
	must(t, os.WriteFile(path, data, 0600))
	opts := cli.Options{Gateway: f.gw, Host: &host.Services{App: f.app, Queries: f.queries}}
	project := cliReply(t, f.ctx, opts, "project", "validate", "--repo", f.repo.Root, "--spec", path)
	requireReply(t, rest, "")
	requireReply(t, mcp, "")
	requireReply(t, project, "")
	type preview struct {
		Mode string `json:"max_parallel"`
		Plan struct {
			contract.ParallelPlan
			Assumptions string `json:"assumptions"`
		} `json:"parallel_plan"`
	}
	for _, reply := range [][]byte{rest.Data, mcp.Data, project.Data} {
		got := decode[preview](t, reply)
		if got.Mode != "auto" || got.Plan.Width != 4 || got.Plan.CriticalPath != 3 || got.Plan.Recommended != 3 ||
			!slices.Equal(got.Plan.InitialReady, []string{"B", "M", "R"}) || !strings.Contains(got.Plan.Assumptions, "Equal-duration") {
			t.Fatalf("nine-child plan: %s", reply)
		}
	}
	if !bytes.Equal(rest.Data, mcp.Data) {
		t.Fatal("REST and MCP previews differ")
	}
	args["request_id"] = "parallel"
	for _, bad := range []any{"AUTO", "2", 0, 17} {
		spec["max_parallel"] = bad
		requireReply(t, workflowMCP(t, f.localFixture, h, "ato_submit", args), ports.ErrInvalidSpec)
	}
	ids, err := f.authority.LocalParentIDs(f.ctx)
	must(t, err)
	if len(ids) != 0 || len(f.launched) != 0 {
		t.Fatalf("preview or invalid submission admitted parents: %v", ids)
	}
	spec["max_parallel"] = "auto"
	first := replyFrom(t, h, request(f.ctx, "POST", "/api/v1/tasks", submitBody(t, data), "parallel"))
	requireReply(t, first, "")
	replay := workflowMCP(t, f.localFixture, h, "ato_submit", args)
	requireReply(t, replay, "")
	if !bytes.Equal(first.Data, replay.Data) {
		t.Fatalf("replay changed admission: %s / %s", first.Data, replay.Data)
	}
	spec["max_parallel"] = 16
	requireReply(t, workflowMCP(t, f.localFixture, h, "ato_submit", args), ports.ErrRequestConflict)
	fixed := workflowMCP(t, f.localFixture, h, "ato_validate", map[string]any{"repo": f.repo.Alias, "spec": spec})
	requireReply(t, fixed, "")
	fixedPreview := decode[map[string]json.RawMessage](t, fixed.Data)
	if string(fixedPreview["max_parallel"]) != "16" || fixedPreview["parallel_plan"] != nil {
		t.Fatalf("fixed mode preview: %s", fixed.Data)
	}
	ids, err = f.authority.LocalParentIDs(f.ctx)
	must(t, err)
	if len(ids) != 1 {
		t.Fatalf("cross-transport replay admitted %d parents", len(ids))
	}
	// Use the path-based CLI entry with its own caller and request key.
	submitted := cliReply(t, f.ctx, opts, "run", "--repo", f.repo.Root, "--spec", path, "--request-id", "parallel-cli")
	requireReply(t, submitted, "")
	p, err := f.authority.Parent(f.ctx, decode[struct {
		ID ports.TaskID `json:"task_id"`
	}](t, submitted.Data).ID)
	must(t, err)
	if p.Task.Owner != auth.LocalCaller().Principal || !p.Definition.AutoParallel {
		t.Fatal("CLI submission did not persist auto")
	}
}
