package integrationtests

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/cluster"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/runtime"
	"github.com/Aias00/agent-task-orchestrator/internal/core/verification"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/record"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

type checkClusterAuthority struct {
	cluster.NodeAuthority
	ports.ClusterAuthorityTx
	mu      sync.Mutex
	fixture fixtureAuthority
	submit  ports.CommandRecord
	nodes   []ports.NodeObservation
	repos   map[ports.NodeID]ports.Repository
	inputs  []ports.InputRecord
	claim   json.RawMessage
}

func (a *checkClusterAuthority) ClaimTask(ctx context.Context, owner ports.OwnerID, d time.Duration) (*ports.TaskLease, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.fixture.ClaimTask(ctx, owner, d)
}
func (a *checkClusterAuthority) ReleaseLease(ctx context.Context, l ports.TaskLease) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.fixture.ReleaseLease(ctx, l)
}
func (a *checkClusterAuthority) FenceTask(ctx context.Context, l ports.TaskLease, b *ports.NodeBinding) (ports.ClusterTask, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	task, err := a.fixture.FenceTask(ctx, l, b)
	if err == nil && b != nil && *b != task.Placement.Node {
		return task, contract.Error(ports.ErrNodeIdentityMismatch, nil)
	}
	task.Task.ControlEpoch = &l.Epoch // The standalone PG fence changes on each tick.
	return task, err
}
func (a *checkClusterAuthority) ClusterTask(context.Context, ports.TaskID) (ports.ClusterTask, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.fixture.task, nil
}
func (a *checkClusterAuthority) RecordHostCheckClaim(_ context.Context, _ *ports.TaskLease, _ *ports.ParentFence,
	_ ports.NodeBinding, _ ports.TaskID, run ports.RunID, key ports.SHA256, expires time.Time) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	raw, err := json.Marshal(map[string]any{"Run": run, "KeySHA": key, "Expires": expires, "Version": a.fixture.task.Version})
	if err != nil {
		return err
	}
	if a.claim != nil && !bytes.Equal(a.claim, raw) {
		return contract.Error(ports.ErrBindingChanged, nil)
	}
	a.claim = raw
	return a.setSnapshot(a.fixture.task.Snapshot)
}
func (a *checkClusterAuthority) setSnapshot(snapshot *ports.StatusView) error {
	fields, err := record.Decode[record.Object](string(snapshot.Document))
	if err != nil {
		return err
	}
	if a.claim != nil {
		fields["host_check_claim"] = a.claim
	}
	view := *snapshot
	view.Document, err = json.Marshal(fields)
	a.fixture.task.Snapshot = &view
	return err
}
func (a *checkClusterAuthority) stop() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.fixture.task.Desired = "stop"
}
func (a *checkClusterAuthority) CommandHistory(_ context.Context, id ports.TaskID, _ ports.InputPage) (ports.Page[ports.CommandRecord], error) {
	if id != a.submit.TaskID {
		return ports.Page[ports.CommandRecord]{}, nil
	}
	return ports.Page[ports.CommandRecord]{Items: []ports.CommandRecord{a.submit}}, nil
}
func (a *checkClusterAuthority) ClusterInputs(context.Context, ports.TaskID) ([]ports.InputRecord, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.inputs), nil
}
func (a *checkClusterAuthority) WithStandaloneInputs(ctx context.Context, l ports.TaskLease, b ports.NodeBinding, call func(context.Context, ports.ClusterTask, []ports.InputRecord) error) error {
	task, err := a.FenceTask(ctx, l, &b)
	if err != nil {
		return err
	}
	inputs, err := a.ClusterInputs(ctx, task.Task.ID)
	if err != nil {
		return err
	}
	return call(ctx, task, inputs)
}
func (a *checkClusterAuthority) PendingCommand(context.Context, ports.TaskID) (*ports.CommandRecord, error) {
	return nil, nil
}
func (a *checkClusterAuthority) SettleCommand(ctx context.Context, s ports.ClusterSettlement) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if s.Fault != nil {
		return contract.Error(*s.Fault, nil)
	}
	if s.Snapshot != nil {
		if err := a.setSnapshot(s.Snapshot); err != nil {
			return err
		}
	}
	return a.fixture.SettleCommand(ctx, s)
}
func (a *checkClusterAuthority) NodeInventory(context.Context) ([]ports.NodeObservation, error) {
	return a.nodes, nil
}
func (a *checkClusterAuthority) VerifyHostCheckSite(_ context.Context, source, site ports.NodeBinding, owner ports.PrincipalID, repo ports.RepoAlias) (ports.Repository, error) {
	if source != a.fixture.task.Placement.Node {
		return ports.Repository{}, contract.Error(ports.ErrNodeIdentityMismatch, nil)
	}
	for _, node := range a.nodes {
		registered := a.repos[node.Binding.Node]
		if node.Binding == site && node.Current && node.Ready && owner == "owner" && registered.Alias == repo {
			return registered, nil
		}
	}
	return ports.Repository{}, contract.Error(ports.ErrForbidden, nil)
}

func (a *checkClusterAuthority) WithHostCheckDispatch(ctx context.Context, _ *ports.TaskLease, _ *ports.ParentFence, source, site ports.NodeBinding,
	fn func(context.Context, ports.ClusterTask, ports.ParentSnapshot, ports.Revision, func(ports.PrincipalID, ports.RepoAlias) (ports.Repository, error)) error) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	task := a.fixture.task
	task.Task.Owner = a.submit.Principal
	return fn(ctx, task, ports.ParentSnapshot{}, ports.Revision(len(a.inputs)), func(owner ports.PrincipalID, repo ports.RepoAlias) (ports.Repository, error) {
		return a.VerifyHostCheckSite(ctx, source, site, owner, repo)
	})
}

func (a *checkClusterAuthority) AppendClusterInput(_ context.Context, b ports.TaskBinding, i ports.RequestIntent, req ports.InputAddRequest) (ports.InputRecord, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	in, created, err := record.AppendInput(contract.Codec{}, a.inputs, b.ID, i.Caller.Principal, i.Caller.Origin, req, func() error { return nil })
	if created {
		a.inputs = append(a.inputs, in)
	}
	return in, err
}

func testClusterHostCheckPlacement(t *testing.T, mode string) {
	testClusterHostCheckPlacementWithProbe(t, mode, nil)
}

func TestHostCheckCapabilityPlacementOffline(t *testing.T) {
	// Keep the real loopback test and also exercise the full transport in
	// sandboxes that cannot bind sockets.
	for _, mode := range []string{"success", "lost-start", "lost-continue", "distinct-local-replay", "chunked", "wrong-instance", "wrong-digest", "stopped-before-receipt", "stopped-before-dispatch"} {
		t.Run(mode, func(t *testing.T) {
			testClusterHostCheckPlacementWithProbe(t, mode, func(context.Context, string) error { return nil })
		})
	}
}

func testClusterHostCheckPlacementWithProbe(t *testing.T, mode string, probe func(context.Context, string) error) {
	f := newLocal(t)
	f.process.children = platform.Inspector{}
	git := fixtureGit(t, f)
	must(t, os.Mkdir(f.repo.Root, 0700))
	git(f.repo.Root, "init", "--object-format=sha1")
	git(f.repo.Root, "commit", "--allow-empty", "-m", "fixture base")
	base := ports.GitOID(git(f.repo.Root, "rev-parse", "HEAD"))
	remoteDir := filepath.Join(f.root, "remote")
	remoteRepo := ports.Repository{Alias: f.repo.Alias, Root: filepath.Join(remoteDir, "clone"), Key: ports.RepoKey(filepath.Join(remoteDir, "clone", ".git"))}
	must(t, os.Mkdir(remoteDir, 0700))
	git(remoteDir, "clone", "--no-local", f.repo.Root, remoteRepo.Root)
	codec := contract.Codec{Exec: platform.Executor{}}
	helper, err := os.Executable()
	must(t, err)
	argv := []string{helper, "-test.run=^TestFixtureHostSocketProcess$", "--", "socket"}
	if probe != nil && mode != "sqlite" {
		argv = []string{"/usr/bin/true"}
	}
	if mode == "startup" {
		argv = []string{"ato-synthetic-missing-check-node-tool"}
	}
	raw, err := contract.Encode(map[string]any{"schema_version": 1, "repo": f.repo.Alias, "base_ref": base,
		"worker_contract": map[string]any{"objective": "synthetic transfer", "scope": "fixture only", "authorization": "fixture",
			"max_attempts": 1, "acceptance": []map[string]any{
				{"id": "listen", "kind": "command", "description": "loopback", "requires_loopback": true, "checks": [][]string{argv}},
				{"id": "offline", "kind": "command", "description": "offline", "checks": [][]string{{"/bin/sh", "-c", "test -f fixture.txt"}}},
			}}})
	must(t, err)
	spec, err := codec.NormalizeTask(f.ctx, ports.SpecNormalization{Repository: f.repo, Source: ports.SpecSource{RepoAlias: f.repo.Alias, RawSpec: raw}})
	must(t, err)
	journalPath := filepath.Join(f.root, "source-node.db")
	must(t, sqlite.InitializeNode(f.ctx, journalPath))
	journal, err := sqlite.OpenNode(f.ctx, journalPath, codec, false)
	must(t, err)
	defer journal.Close()
	source, err := journal.BindNode(f.ctx, "fixture", "source")
	must(t, err)
	remote := ports.NodeBinding{Cluster: source.Cluster, Node: "check", Instance: "fixture-check-instance"}
	binding := ports.TaskBinding{ID: taskOne, Kind: ports.StandaloneTask, Repository: f.repo, Owner: "owner", Node: &source}
	sourceGit := &gitops.Repository{WorktreesDir: filepath.Join(f.root, "worktrees"), ArtifactsDir: filepath.Join(f.root, "artifacts"),
		FrozenSpec: func(ctx context.Context, b ports.TaskBinding) (ports.FrozenSpec, error) {
			row, err := f.store.Task(ctx, b.ID)
			return row.Spec, err
		}}
	wt, err := sourceGit.Create(f.ctx, binding, spec)
	must(t, err)
	row, err := f.store.CreateTask(f.ctx, ports.TaskCreation{Task: ports.TaskRecord{
		Summary: ports.TaskSummary{Task: binding, State: "queued"}, Worktree: &wt, Spec: spec, Origin: ports.SubmissionOrigin{Kind: "cluster"},
	}})
	must(t, err)
	run, err := contract.NewID("run")
	must(t, err)
	prep := ports.RunPreparation{Task: binding, RunID: ports.RunID(run), Kind: ports.RunInitial, Frozen: spec,
		ExpectedRowRevision: row.Revision, Worktree: &wt}
	_, err = f.store.PrepareRun(f.ctx, prep)
	must(t, err)

	var localChecks, remoteChecks, dispatched atomic.Int64
	atGate, resume := make(chan struct{}), make(chan struct{})
	checks := verification.Checks{Tx: f.store, Tasks: f.store, Products: sourceGit, Handoffs: f.store,
		Exec: fixtureExec(func(ctx context.Context, q ports.ExecRequest, hooks ports.ExecHooks) (ports.ProcessResult, error) {
			if sqliteCheckMode(mode) && q.Argv[0] == argv[0] {
				remoteChecks.Add(1)
				return (platform.Executor{}).Run(ctx, q, hooks)
			}
			localChecks.Add(1)
			if q.Argv[0] != "/bin/sh" {
				return ports.ProcessResult{}, errors.New("listening check ran at its source instead of the authorized destination")
			}
			return (platform.Executor{}).Run(ctx, q, hooks)
		})}
	destination := checks
	destination.Exec = fixtureExec(func(ctx context.Context, q ports.ExecRequest, hooks ports.ExecHooks) (ports.ProcessResult, error) {
		remoteChecks.Add(1)
		if q.Argv[0] != argv[0] || q.Directory == wt.Path {
			return ports.ProcessResult{}, errors.New("wrong frozen command or destination checkout")
		}
		if mode == "stopped-before-dispatch" {
			started := hooks.Started
			hooks.Started = func(group ports.ProcessGroup) error {
				if err := started(group); err != nil {
					return err
				}
				close(atGate)
				select {
				case <-resume:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			launch := hooks.Dispatched
			hooks.Dispatched = func(child ports.ProcessIdentity) {
				dispatched.Add(1)
				launch(child)
			}
		}
		return (platform.Executor{}).Run(ctx, q, hooks)
	})
	deny := func(context.Context, string) error { return errors.New("fixture source cannot listen") }
	var continuation *ports.RunPreparation
	launcher := launchFunc{launch: func(_ context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
		continuation = &p
		return ports.LaunchReceipt{State: ports.EffectApplied}, nil
	}}
	f.app.Launcher, f.app.Products = launcher, sourceGit
	f.queries.Git = sourceGit
	executor := &runtime.Executor{
		Rows: f.store, Runs: f.store, Material: f.store, Control: f.store, HostCheckHandoffs: f.store,
		Verify: f.store, Proof: f.store, Worktrees: sourceGit, Products: sourceGit, Checks: checks,
		Inspector: f.process, Locks: platform.Locks{}, Codec: codec,
		HostCheckProbeCommand: "ato system check-worker-test-env loopback",
		StateRoot:             f.root, RuntimeRoot: filepath.Join(f.root, "runtime"),
		Workers: map[ports.ProviderKind]ports.WorkerAdapter{ports.ProviderCodex: workflowFixtureWorker(func(ctx context.Context, q ports.WorkerRequest) (ports.WorkerResult, error) {
			if continuation == nil {
				if err := q.Hooks.WorkerLoopbackProbe(ctx, ports.ObservationUnavailable); err != nil {
					return ports.WorkerResult{}, err
				}
				// Freeze a worker commit, a distinct staged version and a dirty
				// worktree. The destination clone initially has only the base.
				must(t, os.WriteFile(filepath.Join(q.Worktree, "fixture.txt"), []byte("commit"), 0600))
				git(q.Worktree, "add", "fixture.txt")
				git(q.Worktree, "commit", "-m", "worker commit")
				must(t, os.WriteFile(filepath.Join(q.Worktree, "fixture.txt"), []byte("staged"), 0600))
				git(q.Worktree, "add", "fixture.txt")
				must(t, os.WriteFile(filepath.Join(q.Worktree, "fixture.txt"), []byte("ready"), 0600))
				if mode == "chunked" {
					var data []byte
					for i := range 8192 {
						chunk := sha256.Sum256(binary.AppendUvarint(nil, uint64(i)))
						data = append(data, chunk[:]...)
					}
					must(t, os.WriteFile(filepath.Join(q.Worktree, "binary"), data, 0640))
				}
			} else if !bytes.Contains([]byte(q.Prompt), []byte("Independent host check receipt")) {
				t.Fatal("receipt context omitted from original worker continuation")
			}
			return ports.WorkerResult{Status: ports.WorkerCompleted, Reported: true}, nil
		})},
		HostCheckSites: func(_ context.Context, _ ports.TaskBinding, node ports.NodeBinding) ([]ports.HostCheckSite, error) {
			return []ports.HostCheckSite{verification.LocalCheckSite{Checks: checks, Probe: deny,
				Identity: ports.HostCheckIdentity{Principal: "ato-check", Role: ports.ProcessCheck, Node: node}}}, nil
		},
	}
	must(t, executor.Execute(f.ctx, prep))
	if mode == "changed-candidate" {
		must(t, os.WriteFile(filepath.Join(wt.Path, "fixture.txt"), []byte("changed after offer"), 0600))
	}
	a := &checkClusterAuthority{fixture: fixtureAuthority{task: ports.ClusterTask{Task: binding, Spec: spec, Desired: "run", Version: 1,
		Placement: ports.Placement{Node: source, Repo: f.repo.Alias, LocalTaskID: binding.ID, Reserved: true}}},
		repos: map[ports.NodeID]ports.Repository{source.Node: f.repo, remote.Node: remoteRepo}}
	if mode == "distinct-local-replay" {
		a.fixture.task.Task.ID = "task-11111111111111111111111111111111"
	}
	lostContinue := mode == "lost-continue" || mode == "distinct-local-replay"
	a.submit = ports.CommandRecord{TaskID: a.fixture.task.Task.ID, Kind: ports.CommandSubmit, Sequence: 2, Principal: binding.Owner}
	a.fixture.task.Task.Owner = "" // Reconstructed rows recover the owner from submit history.
	for _, node := range []ports.NodeBinding{source, remote} {
		a.nodes = append(a.nodes, ports.NodeObservation{Binding: node, Ready: true, Current: true, Repositories: []ports.RepoAlias{f.repo.Alias}})
	}
	local := &cluster.Node{Binding: source, Authority: a, Journal: journal, Codec: codec, Repositories: map[ports.RepoAlias]ports.Repository{f.repo.Alias: f.repo},
		Runtime: cluster.LocalNodeRuntime{Store: f.store, Journal: journal, Git: sourceGit, Launcher: launcher,
			Host: &host.RuntimeHost{App: f.app, Queries: f.queries, Node: &source}},
		HostChecks: &cluster.NodeHostChecks{Store: f.store, Git: sourceGit, Checks: checks, Root: f.root, Locks: platform.Locks{}, Probe: deny, Continue: f.app.ContinueHostCheck}}
	destinationNode := &cluster.Node{Binding: remote, Authority: a, Codec: codec, Repositories: map[ports.RepoAlias]ports.Repository{remoteRepo.Alias: remoteRepo},
		HostChecks: &cluster.NodeHostChecks{Checks: destination, Root: remoteDir, Locks: platform.Locks{}, Probe: probe, Inspector: platform.Inspector{}}}
	handlers := map[string]cluster.RPCHandler{}
	client := cluster.RPCClient{Cluster: source.Cluster, Endpoints: map[ports.NodeID]cluster.NodeEndpoint{}}
	for _, node := range []*cluster.Node{local, destinationNode} {
		name := string(node.Binding.Node) + ".fixture.invalid"
		handlers[name] = cluster.RPCHandler{Node: node, ControllerToken: "fixture-token", AllowedHosts: map[string]bool{name: true}}
		client.Endpoints[node.Binding.Node] = cluster.NodeEndpoint{URL: "https://" + name, Token: "fixture-token"}
	}
	var requestLost bool
	var uploads int
	client.HTTP = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		var data map[string]any
		must(t, json.NewDecoder(r.Body).Decode(&data))
		args, _ := data["arguments"].(map[string]any)
		if args["Operation"] == "upload" {
			uploads++
		}
		if !requestLost && (mode == "lost-start" && args["Operation"] == "start" ||
			lostContinue && args["Operation"] == "continue") {
			requestLost = true
			return nil, errors.New("fixture lost request before delivery")
		}
		if args["Operation"] == "start" {
			switch mode {
			case "wrong-instance":
				data["instance_id"] = "wrong-instance"
			case "wrong-digest":
				args["Transfer"].(map[string]any)["Bytes"].(map[string]any)["Visible"] = base64.StdEncoding.EncodeToString([]byte("tampered"))
			}
		}
		body, err := json.Marshal(data)
		must(t, err)
		r.Body = io.NopCloser(bytes.NewReader(body))
		w := httptest.NewRecorder()
		handlers[r.URL.Host].ServeHTTP(w, r)
		if mode == "stopped-before-receipt" && args["Operation"] == "poll" && w.Code == http.StatusOK {
			var response struct {
				Data struct{ Report json.RawMessage }
			}
			must(t, json.Unmarshal(w.Body.Bytes(), &response))
			if len(response.Data.Report) > 0 && string(response.Data.Report) != "null" {
				a.stop()
			}
		}
		if w.Code >= 400 {
			t.Logf("%s/%v: %s", r.URL.Host, args["Operation"], w.Body.String())
		}
		return w.Result(), nil
	})}
	scheduler := cluster.Scheduler{Authority: a, Nodes: client, Owner: "fixture-controller", LeaseDuration: time.Minute, RPCTimeout: 25 * time.Second,
		HostCheckGrant: func(owner ports.PrincipalID, node ports.NodeID, repo ports.RepoAlias) bool {
			return owner == binding.Owner && repo == f.repo.Alias && (node == source.Node || mode != "denied" && node == remote.Node)
		}}
	if sqliteCheckMode(mode) {
		local.HostChecks.Probe = probe
		local.HostChecks.Inspector = platform.Inspector{}
		sqliteHandoff(t, f, local, &scheduler, raw, spec, binding)
		remote = source
	}
	_, err = scheduler.Tick(f.ctx)
	switch mode {
	case "sqlite", "sqlite-input", "sqlite-stop":
		must(t, err)
		store := scheduler.Authority.(*sqlite.Controller)
		verifyCheckRestart(t, f, store, binding)
		if mode != "sqlite" {
			verifyCheckImportFence(t, f, store, &scheduler, binding, mode)
			if continuation != nil {
				t.Fatal("fenced check resumed the original worker")
			}
			return
		}
		for until := time.Now().Add(20 * time.Second); continuation == nil && time.Now().Before(until); {
			_, err = scheduler.Tick(f.ctx)
			must(t, err)
			time.Sleep(50 * time.Millisecond)
		}
		if continuation == nil {
			t.Fatal("no continuation after restart")
		}
		a.inputs, err = store.ClusterInputs(f.ctx, binding.ID)
		must(t, err)
	case "wrong-instance":
		requireCode(t, err, ports.ErrNodeIdentityMismatch)
	case "wrong-digest":
		requireCode(t, err, ports.ErrInvalidEvidence)
	case "changed-candidate":
		requireCode(t, err, ports.ErrProductChanged)
	case "denied":
		must(t, err)
	case "stopped-before-dispatch":
		must(t, err)
		select {
		case <-atGate:
		case <-time.After(10 * time.Second):
			t.Fatal("remote command never reached its closed launch gate")
		}
		// The scheduler has already released the lease from its first tick.
		// Commit STOP while checkout is ready and the command gate is closed.
		a.stop()
		close(resume)
		for until := time.Now().Add(10 * time.Second); time.Now().Before(until); {
			results, err := filepath.Glob(filepath.Join(remoteDir, "host-check-journal", "*", "result"))
			must(t, err)
			if len(results) == 1 {
				body, err := os.ReadFile(results[0])
				must(t, err)
				var outcome struct{ Code ports.ErrorCode }
				must(t, json.Unmarshal(body, &outcome))
				if outcome.Code != ports.ErrStopped || dispatched.Load() != 0 {
					t.Fatalf("STOP at gate yielded %q after %d command launches", outcome.Code, dispatched.Load())
				}
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("stopped remote check did not record its terminal outcome")
	case "lost-start":
		requireCode(t, err, ports.ErrNodeUnavailable)
		fallthrough
	default:
		if mode != "lost-start" {
			must(t, err)
		}
		for until := time.Now().Add(30 * time.Second); continuation == nil && time.Now().Before(until); {
			time.Sleep(50 * time.Millisecond)
			_, err = scheduler.Tick(f.ctx)
			if mode == "stopped-before-receipt" && err != nil {
				requireCode(t, err, ports.ErrStopped)
				break
			}
			if lostContinue && err != nil && continuation == nil && len(a.inputs) == 1 {
				requireCode(t, err, ports.ErrNodeUnavailable)
				continue
			}
			must(t, err)
		}
	}
	handoff, err := f.store.ReadHostCheckHandoff(f.ctx, ports.HostCheckHandoffRef{Task: binding.ID})
	must(t, err)
	if mode == "wrong-instance" || mode == "wrong-digest" || mode == "denied" || mode == "changed-candidate" {
		if remoteChecks.Load() != 0 || localChecks.Load() != 0 || handoff.Receipt != nil || len(a.inputs) != 0 {
			t.Fatalf("unauthorized check processed: %+v", handoff)
		}
		return
	}
	if mode == "stopped-before-receipt" {
		if remoteChecks.Load() != 1 || a.fixture.task.Desired != "stop" || handoff.Receipt != nil || continuation != nil || len(a.inputs) != 0 {
			t.Fatalf("STOP failed to fence returned check evidence: %+v", handoff)
		}
		return
	}
	if handoff.Receipt == nil || continuation == nil || handoff.Receipt.Executor.Node != remote || handoff.Continuation == nil ||
		handoff.Continuation.Run != continuation.RunID || continuation.Task.ID != binding.ID || len(a.inputs) != 1 ||
		a.inputs[0].ID != handoff.Input.InputID || remoteChecks.Load() != 1 || localChecks.Load() != 0 {
		t.Fatalf("receipt failed to reach original worker: %+v", handoff)
	}
	if mode == "chunked" && uploads < 2 {
		t.Fatalf("candidate transfer did not use bounded chunks: %d", uploads)
	}
	if lostContinue && !requestLost {
		t.Fatal("fixture did not exercise continuation replay")
	}
	if mode == "distinct-local-replay" && (a.inputs[0].TaskID != a.fixture.task.Task.ID || a.inputs[0].SourceRef == nil ||
		a.inputs[0].SourceRef.Project != string(binding.ID)) {
		t.Fatalf("receipt input lost its authoritative owner or local source: %+v", a.inputs[0])
	}
	result := handoff.Receipt.Report.Commands[0]
	if mode == "startup" {
		if result.Result != ports.HostCheckFailed || result.Code != ports.ErrCheckToolMissing || len(result.Assertions) != 0 {
			t.Fatalf("startup failure recorded as business evidence: %+v", result)
		}
	} else if result.Result != ports.HostCheckPassed || len(result.Assertions) != 1 || result.Assertions[0].Result != ports.HostCheckPassed {
		t.Fatalf("missing remote business outcome: %+v", result)
	}
	must(t, executor.Execute(f.ctx, *continuation))
	if mode == "sqlite" {
		store := scheduler.Authority.(*sqlite.Controller)
		_, err = scheduler.Tick(f.ctx)
		must(t, err)
		terminal, e := store.ClusterTask(f.ctx, binding.ID)
		must(t, e)
		if terminal.Placement.Reserved || terminal.Status != "completed" {
			t.Fatalf("continuation did not complete: %s %s", terminal.Status, terminal.Snapshot.Document)
		}
	}

	recorded, err := f.store.CurrentChecks(f.ctx, binding.ID, &continuation.RunID)
	must(t, err)
	if len(recorded) != 2 || recorded[0].Delegated == nil || recorded[0].Delegated.ID != handoff.Receipt.Event.ID ||
		recorded[1].Delegated != nil {
		current, err := f.store.Run(f.ctx, continuation.RunID)
		must(t, err)
		reason := ports.ErrorCode("")
		if current.Reason != nil {
			reason = *current.Reason
		}
		t.Fatalf("resumed checks lost independent receipt provenance: checks=%+v run_state=%s reason=%s", recorded, current.State, reason)
	}
	if localChecks.Load() != 1 || remoteChecks.Load() != 1 {
		t.Fatalf("worker continuation did not apply check placement")
	}
}
