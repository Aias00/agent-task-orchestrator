package integrationtests

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/application"
	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/cli"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/envelope"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

func pointer[T any](v T) *T { return &v }

type fixtureExec func(context.Context, ports.ExecRequest, ports.ExecHooks) (ports.ProcessResult, error)

func (f fixtureExec) Run(ctx context.Context, r ports.ExecRequest, h ports.ExecHooks) (ports.ProcessResult, error) {
	return f(ctx, r, h)
}
func (fixtureExec) Start(context.Context, ports.ExecRequest, ports.ExecHooks) (ports.ChildProcess, error) {
	return nil, contract.Error(ports.ErrUnsupportedCapability, nil)
}

type fixtureWorktrees struct {
	ports.Worktrees
	creates int
	root    string
}

func (w *fixtureWorktrees) Create(_ context.Context, b ports.TaskBinding, s ports.FrozenSpec) (ports.Worktree, error) {
	w.creates++
	return ports.Worktree{Task: b, Base: s.Base, Path: filepath.Join(w.root, string(b.ID)), Ref: "ato/" + string(b.ID)}, nil
}

func configureAdmission(t *testing.T, f *localFixture) (contract.Codec, ports.JSONDocument) {
	t.Helper()
	must(t, os.MkdirAll(string(f.repo.Key), 0700))
	base := "0000000000000000000000000000000000000001"
	codec := contract.Codec{ATOHome: os.Getenv("ATO_HOME"), Exec: fixtureExec(func(_ context.Context, r ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
		if r.Directory != "/" || !slices.Contains(r.Argv, "--git-dir="+filepath.Join(f.repo.Root, ".git")) || r.Role != ports.ProcessProbe {
			t.Fatalf("unexpected Git probe: %+v", r)
		}
		var out string
		switch {
		case slices.Contains(r.Argv, "--is-bare-repository"):
			out = "false\n" + string(f.repo.Key) + "\n"
		case slices.Contains(r.Argv, "worktree"):
			out = "worktree " + f.repo.Root + "\x00\x00"
		case slices.Contains(r.Argv, base+"^{commit}"):
			out = base + "\n"
		case slices.Contains(r.Argv, base+"^{tree}"):
			out = "0000000000000000000000000000000000000002\n"
		case slices.Contains(r.Argv, base+":docs/规则.md"):
			out = "0000000000000000000000000000000000000003\n"
		case slices.Contains(r.Argv, "cat-file"):
			out = "synthetic design doc\n"
		default:
			t.Fatalf("unexpected Git argv: %q", r.Argv)
		}
		return ports.ProcessResult{ExitCode: pointer(0), Stdout: []byte(out)}, nil
	})}
	f.app.ResolveRepository = codec.ResolveRepository
	f.app.Codec = codec
	f.gw.Backend.Codec = codec
	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "compat", "core", "spec-input.json"))
	must(t, err)
	return codec, data
}

func submitBody(t *testing.T, raw ports.JSONDocument) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"repo": "demo", "spec": raw})
	must(t, err)
	return string(b)
}

func TestStandaloneCLIAdmissionWithSlowPlacement(t *testing.T) {
	f := newLocal(t)
	_, raw := configureAdmission(t, f)
	path := filepath.Join(f.root, "spec.json")
	must(t, os.WriteFile(path, raw, 0600))
	trees := &fixtureWorktrees{root: f.root}
	f.app.Worktrees = trees
	f.app.Preflight = func(ctx context.Context, _ ports.FrozenSpec) error {
		timer := time.NewTimer(5100 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-ctx.Done():
		case <-timer.C:
		}
		return ctx.Err()
	}
	launches := 0
	f.app.Launcher = launchFunc{launch: func(_ context.Context, prep ports.RunPreparation) (ports.LaunchReceipt, error) {
		launches++
		f.claim(t, prep.Task.ID, prep.RunID)
		return ports.LaunchReceipt{State: ports.EffectApplied}, nil
	}}
	var out bytes.Buffer
	opts := cli.Options{Gateway: f.gw, Host: &host.Services{App: f.app}, Out: &out, Err: &out}
	if exit := cli.Run(f.ctx, opts, []string{"run", "--repo", "@demo", "--spec", path}); exit != 0 {
		t.Fatalf("ato run returned %d: %s", exit, out.String())
	}
	reply := decode[envelope.Result](t, out.Bytes())
	requireReply(t, reply, "")
	tasks, err := f.store.Tasks(f.ctx, nil)
	must(t, err)
	if trees.creates != 1 || launches != 1 || len(tasks) != 1 {
		t.Fatalf("worktrees=%d launches=%d tasks=%d", trees.creates, launches, len(tasks))
	}
}

func TestInvalidParentSpecHasNoAdmissionEffects(t *testing.T) {
	f := newLocal(t)
	codec, _ := configureAdmission(t, f)
	must(t, sqlite.InitializeParents(f.ctx, f.path))
	authority, err := sqlite.OpenParents(f.ctx, f.path, codec, false)
	must(t, err)
	t.Cleanup(func() { must(t, authority.Close()) })
	trust := host.LocalTrust{Parents: authority, Rows: f.store, Repos: f.queries.Repos}
	f.gw.Backend.Authorizer, f.app.Authorization = trust, trust
	f.app.Parent = &application.ParentCommands{Local: f.app, Service: parent.Service{Authority: authority, Auth: trust}}
	f.app.Preflight = func(context.Context, ports.FrozenSpec) error {
		t.Fatal("invalid parent reached worker preflight")
		return nil
	}
	worktrees := &fixtureWorktrees{root: f.root}
	f.app.Worktrees = worktrees
	const raw = `{
		"schema_version": 1, "repo": "demo", "base_ref": "0000000000000000000000000000000000000001", "max_parallel": 2,
		"worker_contract": {"objective":"parent","scope":"fixture","authorization":"fixture","permissions":{"network_access":false},
			"acceptance":[{"id":"check","kind":"manual","description":"inspect"}]},
		"children": [
			{"child_key":"first","depends_on":[],"worker_contract":{"objective":"first","scope":"fixture","authorization":"fixture",
				"acceptance":[{"id":"check","kind":"manual","description":"inspect"}]}},
			{"child_key":"second","depends_on":["first"],"worker_contract":{"objective":"second","scope":"fixture","authorization":"fixture",
				"acceptance":[{"id":"check","kind":"manual","description":"inspect"}]}}
		]
	}`
	_, err = codec.NormalizeParent(f.ctx, ports.SpecNormalization{
		Repository: f.repo, Source: ports.SpecSource{RepoAlias: f.repo.Alias, RawSpec: []byte(raw)},
	})
	must(t, err)
	type obj = map[string]any
	for i, tc := range []struct {
		name   string
		change func(spec, first, second obj)
	}{
		{"missing_dependency", func(_, first, _ obj) { first["depends_on"] = []string{"missing"} }},
		{"dependency_cycle", func(_, first, _ obj) { first["depends_on"] = []string{"second"} }},
		{"duplicate_member", func(_, _, second obj) { second["child_key"] = "first" }},
		{"boolean_capacity", func(spec, _, _ obj) { spec["max_parallel"] = true }},
		{"invalid_timeout", func(_, first, _ obj) { first["worker_contract"].(obj)["timeout_seconds"] = -1 }},
		{"unexpected_backend", func(_, first, _ obj) { first["backend"] = "remote:node1" }},
		{"expanded_authorization", func(_, first, _ obj) { first["worker_contract"].(obj)["authorization"] = "Expanded authority" }},
		{"expanded_network", func(_, first, _ obj) {
			first["worker_contract"].(obj)["permissions"] = obj{"network_access": true}
		}},
		{"relative_parent_writable_root", func(spec, _, _ obj) {
			spec["worker_contract"].(obj)["permissions"] = obj{"writable_roots": []string{"relative"}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := decode[obj](t, []byte(raw))
			children := spec["children"].([]any)
			tc.change(spec, children[0].(obj), children[1].(obj))
			doc, err := json.Marshal(spec)
			must(t, err)
			req := request(f.ctx, "POST", "/api/v1/tasks", submitBody(t, doc), fmt.Sprintf("invalid-parent-%d", i))
			reply := replyFrom(t, f.handler(), req)
			if reply.OK || reply.Error == nil || (reply.Error.Code != ports.ErrInvalidSpec && reply.Error.Code != ports.ErrForbidden) {
				t.Fatalf("invalid parent definition was not rejected by spec validation: %+v", reply)
			}
			ids, err := authority.LocalParentIDs(f.ctx)
			must(t, err)
			tasks, err := f.store.Tasks(f.ctx, nil)
			must(t, err)
			if len(ids) != 0 || len(tasks) != 0 || worktrees.creates != 0 {
				t.Fatalf("rejected graph left effects: parents=%v tasks=%+v worktrees=%d", ids, tasks, worktrees.creates)
			}
		})
	}
}

func TestC01HistoricalReplayAcrossSQLiteAndREST(t *testing.T) {
	f := newLocal(t)
	codec, raw := configureAdmission(t, f)
	norm := ports.SpecNormalization{Source: ports.SpecSource{RepoAlias: "demo", RawSpec: raw}, Repository: f.repo, Historical: true}
	historical, err := codec.NormalizeTask(f.ctx, norm)
	must(t, err)
	golden, err := os.ReadFile(filepath.Join("..", "..", "testdata", "compat", "core", "spec-legacy.golden.json"))
	must(t, err)
	golden = bytes.ReplaceAll(golden, []byte(`"/fixture/repo"`), []byte(mustJSONString(t, f.repo.Root)))
	golden = bytes.ReplaceAll(golden, []byte(`"/fixture/repository.git"`), []byte(mustJSONString(t, string(f.repo.Key))))
	golden = bytes.ReplaceAll(golden, []byte("000000000000000000000000000000000000000000000000000000000000000b"),
		[]byte(contract.SHA256([]byte("synthetic design doc\n"))))
	golden, err = contract.CanonicalJSON(golden)
	must(t, err)
	if !bytes.Equal(historical.Document, golden) || historical.Digest != contract.SHA256(golden) {
		t.Fatalf("historical canonical mismatch: %s", historical.Document)
	}
	binding := ports.TaskBinding{ID: taskOne, Kind: ports.StandaloneTask, Repository: f.repo}
	row := ports.TaskRecord{Summary: ports.TaskSummary{Task: binding}, Spec: historical}
	must(t, contract.PopulateTaskTimeoutSources(&row, norm))
	_, err = f.store.CreateTask(f.ctx, ports.TaskCreation{Task: row})
	must(t, err)
	saved, err := f.store.Task(f.ctx, taskOne)
	must(t, err)
	replay, err := codec.ReplayTask(f.ctx, norm, saved.Spec.Document, saved.Spec.Digest)
	must(t, err)
	if replay.Digest != historical.Digest || replay.Contract.LegacyTimeoutSeconds == nil || *replay.Contract.LegacyTimeoutSeconds != 600 {
		t.Fatalf("replay changed legacy settings: %+v", replay.Contract)
	}
	_, err = codec.ReplayTask(f.ctx, norm, saved.Spec.Document, contract.SHA256([]byte("wrong")))
	requireCode(t, err, ports.ErrBindingChanged)
	h := f.handler()
	v := replyFrom(t, h, request(f.ctx, "POST", "/api/v1/validate", submitBody(t, raw), ""))
	requireReply(t, v, "")
	current := decode[struct {
		Digest ports.SHA256 `json:"spec_sha256"`
	}](t, v.Data)
	norm.Historical = false
	expected, err := codec.NormalizeTask(f.ctx, norm)
	must(t, err)
	if current.Digest != expected.Digest || current.Digest == replay.Digest {
		t.Fatalf("incorrect current digest %q", current.Digest)
	}
	requireReply(t, replyFrom(t, h, request(f.ctx, "POST", "/api/v1/validate", `{"repo":"demo","repo":"hidden","spec":{}}`, "")), ports.ErrInvalidJSON)
}

func mustJSONString(t *testing.T, value string) string {
	t.Helper()
	raw, err := json.Marshal(value)
	must(t, err)
	return string(raw)
}

func TestC04SubmitLossReplaysOriginalRun(t *testing.T) {
	f := newLocal(t)
	_, raw := configureAdmission(t, f)
	wt := &fixtureWorktrees{root: f.root}
	f.app.Worktrees = wt
	calls := 0
	f.app.Launcher = launchFunc{launch: func(_ context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
		calls++
		f.claim(t, p.Task.ID, p.RunID)
		return ports.LaunchReceipt{State: ports.EffectApplied}, nil
	}}
	h := f.handler()
	body := submitBody(t, raw)
	lost := &lostResponse{header: make(map[string][]string)}
	h.ServeHTTP(lost, request(f.ctx, "POST", "/api/v1/tasks", body, "submit-once"))
	if lost.writes != 1 || calls != 1 {
		t.Fatalf("fault did not follow launch: writes=%d launches=%d", lost.writes, calls)
	}
	got := replyFrom(t, h, request(f.ctx, "POST", "/api/v1/tasks", body, "submit-once"))
	requireReply(t, got, "")
	receipt := decode[ports.SubmissionReceipt](t, got.Data)
	if receipt.RunID == nil {
		t.Fatalf("missing run: %+v", receipt)
	}
	public := decode[struct {
		Task ports.TaskID `json:"task_id"`
		Run  ports.RunID  `json:"run_id"`
	}](t, got.Data)
	if public.Task != receipt.Task.ID || public.Run != *receipt.RunID {
		t.Fatalf("public identifiers do not match the replayed receipt: %+v", public)
	}
	runs, err := f.store.Runs(f.ctx, receipt.Task.ID)
	must(t, err)
	rows, err := f.store.Tasks(f.ctx, nil)
	must(t, err)
	if len(rows) != 1 || len(runs) != 1 || runs[0].Binding.RunID != *receipt.RunID || wt.creates != 1 || calls != 1 {
		t.Fatalf("replay duplicated effect: rows=%d runs=%+v worktrees=%d launch=%d", len(rows), runs, wt.creates, calls)
	}
	changed := bytes.Replace(raw, []byte("Only synthetic fixtures"), []byte("A different frozen scope"), 1)
	requireReply(t, replyFrom(t, h, request(f.ctx, "POST", "/api/v1/tasks", submitBody(t, changed), "submit-once")), ports.ErrRequestConflict)
	if calls != 1 || wt.creates != 1 {
		t.Fatal("conflicting replay reached the launch boundary")
	}
}

func TestC06RequestAndObserverHaveSeparateLifetimes(t *testing.T) {
	f := newLocal(t)
	_, raw := configureAdmission(t, f)
	f.app.Worktrees = &fixtureWorktrees{root: f.root}
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	var launched ports.RunPreparation
	f.app.Launcher = launchFunc{launch: func(owned context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
		cancel()
		must(t, owned.Err())
		launched = p
		f.claim(t, p.Task.ID, p.RunID)
		return ports.LaunchReceipt{State: ports.EffectApplied}, nil
	}}
	h := f.handler()
	w := &lostResponse{header: make(map[string][]string)}
	h.ServeHTTP(w, request(ctx, "POST", "/api/v1/tasks", submitBody(t, raw), "cancelled-submit"))
	if launched.RunID == "" || ctx.Err() != context.Canceled {
		t.Fatal("launch did not encounter request cancellation")
	}
	o := newObserver(t, f, f.store, nil, nil, nil)
	_, err := o.StartObserver(f.ctx)
	must(t, err)
	_, err = o.StopObserver(f.ctx)
	must(t, err)
	run, err := f.store.Run(f.ctx, launched.RunID)
	must(t, err)
	if run.State != ports.RunRunning || run.Stop {
		t.Fatalf("observer stopped run: %+v", run)
	}
	// A launch observation on the original run still sees its live unreserved fixture owner.
	l := runtime.Launcher{Rows: f.store, Runs: f.store, Inspector: f.process}
	got, err := l.ReconcileLaunch(f.ctx, launched)
	must(t, err)
	if got.State != ports.EffectPrepared {
		t.Fatalf("run owner disappeared: %+v", got)
	}
	status := replyFrom(t, h, request(f.ctx, "GET", "/api/v1/tasks/"+string(launched.Task.ID), "", ""))
	requireReply(t, status, "")
	data := decode[struct {
		Task   ports.TaskID `json:"task_id"`
		Policy string       `json:"execution_policy"`
		Active struct {
			Run ports.RunID `json:"run_id"`
		} `json:"active_run"`
	}](t, status.Data)
	if data.Task != launched.Task.ID || data.Active.Run != launched.RunID || data.Policy != ports.ObserverOnly {
		t.Fatalf("status lost the run binding: %+v", data)
	}
}
