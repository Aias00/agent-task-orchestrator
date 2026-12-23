package integrationtests

import (
	"context"
	"encoding/json"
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
	"github.com/Aias00/agent-task-orchestrator/internal/storage/sqlite"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"

	"github.com/Aias00/agent-task-orchestrator/internal/verification"
)

type workflowFixtureWorker func(context.Context, ports.WorkerRequest) (ports.WorkerResult, error)

func (w workflowFixtureWorker) RunWorker(ctx context.Context, r ports.WorkerRequest) (ports.WorkerResult, error) {
	return w(ctx, r)
}

type gitWorkflowFixture struct {
	*localFixture
	authority  *sqlite.Parents
	engine     *parent.Engine
	executor   *runtime.Executor
	repository *gitops.Repository
	admission  ports.ParentAdmission
	parentID   ports.TaskID
	launches   []ports.RunPreparation
	git        func(string, ...string) []byte
}
type workflowNode struct {
	name         string
	deps         []string
	agent        ports.ProviderKind
	manual       bool
	loopback     bool
	coversParent []string
}

func newGitWorkflowFixture(t *testing.T, nodes []workflowNode, manualFinal bool, finalReviewer ...map[string]any) *gitWorkflowFixture {
	t.Helper()
	return newGitWorkflowFixtureWithChecks(t, nodes, manualFinal, nil, finalReviewer...)
}

func newGitWorkflowFixtureWithChecks(t *testing.T, nodes []workflowNode, manualFinal bool, checkFor func(string) []string, finalReviewer ...map[string]any) *gitWorkflowFixture {
	t.Helper()
	requireGitIntegration(t)
	f := newLocal(t)
	g := &gitWorkflowFixture{localFixture: f, git: initGitFixture(t, f)}
	g.git(f.repo.Root, "commit", "--allow-empty", "-m", "base")
	base := string(g.git(f.repo.Root, "rev-parse", "HEAD"))
	codec := contract.Codec{Exec: platform.Executor{}, ATOHome: os.Getenv("ATO_HOME")}
	makeContract := func(name string, agent ports.ProviderKind, manual bool) map[string]any {
		argv := []string{"/usr/bin/true"}
		if checkFor != nil {
			argv = checkFor(name)
		}
		check := map[string]any{"id": "fixture", "description": "fixture outcome", "kind": "command", "checks": [][]string{argv}}
		if manual {
			check = map[string]any{"id": "fixture", "kind": "manual", "description": "inspect fixture artifact"}
		}
		c := map[string]any{"objective": name, "scope": "temporary worktree", "authorization": "fixture", "acceptance": []map[string]any{check}}
		if agent != "" {
			c["agent"] = map[string]any{"kind": agent}
		}
		return c
	}
	children := make([]map[string]any, 0, len(nodes))
	for _, n := range nodes {
		deps := append([]string{}, n.deps...)
		worker := makeContract(n.name, n.agent, n.manual)
		if n.loopback {
			worker["acceptance"].([]map[string]any)[0]["requires_loopback"] = true
		}
		if len(n.coversParent) != 0 {
			worker["acceptance"].([]map[string]any)[0]["covers_parent"] = n.coversParent
		}
		children = append(children, map[string]any{"child_key": n.name, "depends_on": deps, "worker_contract": worker})
	}
	raw := map[string]any{"schema_version": 1, "repo": f.repo.Alias, "base_ref": base, "max_parallel": 2, "worker_contract": makeContract("integrate", "", manualFinal), "children": children}
	if len(finalReviewer) > 0 {
		raw["reviewer"] = finalReviewer[0]
	}
	doc, err := contract.Encode(raw)
	must(t, err)
	def, err := codec.NormalizeParent(f.ctx, ports.SpecNormalization{Repository: f.repo, Source: ports.SpecSource{RepoAlias: f.repo.Alias, RawSpec: doc}})
	must(t, err)
	must(t, sqlite.InitializeParents(f.ctx, f.path))
	g.authority, err = sqlite.OpenParents(f.ctx, f.path, codec, false)
	must(t, err)
	t.Cleanup(func() { must(t, g.authority.Close()) })
	g.admission = ports.ParentAdmission{Definition: def, Request: ports.RequestIntent{Caller: ports.Caller{Principal: "fixture"}, Operation: ports.OpSubmit, Key: "fixture-parent", Digest: def.Digest}, Origin: ports.SubmissionOrigin{Kind: "codex", SessionID: pointer(session)}}
	initial, err := g.authority.CreateParent(f.ctx, g.admission)
	must(t, err)
	g.parentID = initial.Task.ID
	g.repository = &gitops.Repository{WorktreesDir: filepath.Join(f.root, "worktrees"), ArtifactsDir: filepath.Join(f.root, "artifacts"), CanonicalJSON: codec.CanonicalJSON,
		FrozenSpec: func(ctx context.Context, b ports.TaskBinding) (ports.FrozenSpec, error) {
			row, err := f.store.Task(ctx, b.ID)
			return row.Spec, err
		}}
	worker := workflowFixtureWorker(func(_ context.Context, r ports.WorkerRequest) (ports.WorkerResult, error) {
		name := r.Dispatch.Run.Task.ChildName
		err := os.WriteFile(filepath.Join(r.Worktree, name+".txt"), []byte(name), 0600)
		return ports.WorkerResult{Status: ports.WorkerCompleted, Reported: true}, err
	})
	checks := verification.Checks{Tx: f.store, Tasks: f.store, Products: g.repository, Env: []string{}, Exec: fixtureExec(func(ctx context.Context, r ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
		cmd := exec.CommandContext(ctx, r.Argv[0], r.Argv[1:]...)
		cmd.Dir = r.Directory
		cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + f.root}
		data, err := cmd.CombinedOutput()
		return ports.ProcessResult{Code: platform.OK, ExitCode: pointer(0), Cleanup: ports.ProcessExited, Stdout: data}, err
	})}
	g.executor = runtime.NewExecutor(
		runtime.TaskRuntimeDependencies{Rows: f.store, Runs: f.store, Material: f.store, Control: f.store},
		runtime.NewVerificationDeliveryDependencies(f.store, nil, g.repository, g.repository, nil, checks, nil),
		runtime.HostExecutionDependencies{
			Inspector: f.process, Locks: platform.Locks{}, Codec: codec, ParentStopped: g.authority.ParentStopped,
			Workers: map[ports.ProviderKind]ports.WorkerAdapter{ports.ProviderCodex: worker, ports.ProviderClaude: worker},
			Redact:  func(s string) string { return s }, StateRoot: f.root, RuntimeRoot: filepath.Join(f.root, "runtime"),
		},
	)
	launch := launchFunc{launch: func(_ context.Context, p ports.RunPreparation) (ports.LaunchReceipt, error) {
		g.launches = append(g.launches, p)
		return ports.LaunchReceipt{State: ports.EffectApplied}, nil
	}}
	g.engine = parent.NewLocalEngine(g.authority, parent.LocalBackend{Store: f.store, Git: g.repository, Launcher: launch, Runtime: historicalChildRuntime{ChildRuntime: &host.RuntimeHost{App: f.app, Queries: f.queries}, store: f.store}}, g.repository, f.store)
	return g
}
func (g *gitWorkflowFixture) tick(t *testing.T) ports.ParentSnapshot {
	t.Helper()
	must(t, g.engine.TickLocal(g.ctx, g.parentID))
	r, err := g.authority.Parent(g.ctx, g.parentID)
	must(t, err)
	return r
}
func (g *gitWorkflowFixture) launch(t *testing.T, name string) ports.RunPreparation {
	t.Helper()
	for i := len(g.launches) - 1; i >= 0; i-- {
		if g.launches[i].Task.ChildName == name {
			return g.launches[i]
		}
	}
	t.Fatalf("%s has no launch in %+v", name, g.launches)
	return ports.RunPreparation{}
}
func (g *gitWorkflowFixture) finish(t *testing.T, name string) {
	t.Helper()
	must(t, g.executor.Execute(g.ctx, g.launch(t, name)))
}

func TestWorkflowDiamondSharedAncestor(t *testing.T) {
	g := newGitWorkflowFixture(t, []workflowNode{{name: "a"}, {name: "b", deps: []string{"a"}}, {name: "c", deps: []string{"a"}}, {name: "join", deps: []string{"b", "c"}}}, false)
	g.tick(t)
	g.finish(t, "a")
	g.tick(t)
	g.finish(t, "b")
	g.finish(t, "c")
	g.tick(t)
	g.finish(t, "join")
	g.tick(t)
	g.finish(t, parent.Final)
	row := g.tick(t)
	if row.Status != "completed" || row.Children[0].Artifact == nil || row.Children[3].Artifact == nil {
		t.Fatalf("diamond failed: %+v", row)
	}
	ancestor := string(row.Children[0].Artifact.Commit)
	head := string(row.Children[3].Artifact.Commit)
	if history := strings.Fields(string(g.git(g.repo.Root, "rev-list", head))); slices.Index(history, ancestor) < 0 || strings.Count(" "+strings.Join(history, " ")+" ", " "+ancestor+" ") != 1 {
		t.Fatalf("want the shared ancestor once: %+v", history)
	}
}

func TestWorkflowConcurrentWorkersHaveDistinctPlacements(t *testing.T) {
	g := newGitWorkflowFixture(t, []workflowNode{{name: "a", agent: ports.ProviderCodex}, {name: "b", agent: ports.ProviderClaude}}, false)
	entered := make(chan ports.WorkerRequest, 2)
	release := make(chan struct{})
	defer func() {
		if release != nil {
			close(release)
		}
	}()
	barrier := release
	run := workflowFixtureWorker(func(ctx context.Context, r ports.WorkerRequest) (ports.WorkerResult, error) {
		entered <- r
		select {
		case <-barrier:
			return ports.WorkerResult{Status: ports.WorkerCompleted, Reported: true}, nil
		case <-ctx.Done():
			return ports.WorkerResult{}, ctx.Err()
		}
	})
	for _, kind := range []ports.ProviderKind{ports.ProviderCodex, ports.ProviderClaude} {
		fixtureExecutorFields(g.executor).Workers[kind] = run
	}
	g.tick(t)
	errs := make(chan error, 2)
	for _, name := range []string{"a", "b"} {
		p := g.launch(t, name)
		go func() { errs <- g.executor.Execute(g.ctx, p) }()
	}
	paths := map[string]bool{}
	kinds := map[ports.ProviderKind]bool{}
	for range 2 {
		select {
		case req := <-entered:
			paths[req.Worktree] = true
			kinds[req.Agent.Kind] = true
		case err := <-errs:
			t.Fatalf("worker returned before peer: %v", err)
		case <-time.After(20 * time.Second):
			t.Fatal("two child workers failed to reach the barrier")
		}
	}
	close(release)
	release = nil
	for range 2 {
		must(t, <-errs)
	}
	if len(paths) != 2 || !kinds[ports.ProviderCodex] || !kinds[ports.ProviderClaude] {
		t.Fatalf("worktrees=%v agents=%v", paths, kinds)
	}
}

func TestWorkflowBlockedBranchLeavesIndependentSlot(t *testing.T) {
	g := newGitWorkflowFixture(t, []workflowNode{{name: "a"}, {name: "b"}, {name: "c"}, {name: "join", deps: []string{"a", "b", "c"}}}, false)
	orig := g.executor.Workers[ports.ProviderCodex]
	fixtureExecutorFields(g.executor).Workers[ports.ProviderCodex] = workflowFixtureWorker(func(ctx context.Context, r ports.WorkerRequest) (ports.WorkerResult, error) {
		if r.Dispatch.Run.Task.ChildName == "a" {
			return ports.WorkerResult{Reported: true, Status: ports.WorkerBlocked, Blocker: "synthetic blocker", NextStep: "repair fixture"}, nil
		}
		return orig.RunWorker(ctx, r)
	})
	g.tick(t)
	g.finish(t, "a")
	g.finish(t, "b")
	next := g.tick(t)
	if next.Children[0].State != "blocked" || next.Children[2].State != "running" || next.Children[3].State != "pending" || len(g.launches) != 3 {
		t.Fatalf("children: %+v", next.Children)
	}
}

func TestWorkflowAcceptanceDetailUsesBoundHostChecks(t *testing.T) {
	g := newGitWorkflowFixture(t, []workflowNode{{name: "focused", coversParent: []string{"fixture"}}}, false)
	trust := host.LocalTrust{Parents: g.authority, Rows: g.store, Repos: g.queries.Repos}
	g.gw.Backend.Authorizer, g.queries.Auth = trust, trust
	g.queries.Parent = &application.ParentCommands{Service: parent.Service{Authority: g.authority, Auth: trust}}
	read := func() presentation.TaskSurface {
		t.Helper()
		reply := g.gw.Call(g.ctx, auth.LocalCaller(), ports.OpTaskSurface, map[string]any{"task_id": string(g.parentID)})
		requireReply(t, reply, "")
		return decode[presentation.TaskSurface](t, reply.Data)
	}

	g.tick(t)
	g.finish(t, "focused")
	g.tick(t)
	pending := read()
	if pending.Summary == nil || pending.Summary.Primary.Kind != "final_acceptance" || pending.AcceptanceDetail == nil ||
		len(pending.AcceptanceDetail.Requirements) != 1 {
		t.Fatalf("final verifier missing from task surface: %+v", pending)
	}
	row := pending.AcceptanceDetail.Requirements[0]
	if row.State != "child_evidence_final_pending" || row.Final.State != "pending" ||
		len(row.Children) != 1 || row.Children[0].State != "passed" || row.Children[0].EventID == nil {
		t.Fatalf("child check did not remain distinct from the pending final check: %+v", row)
	}
	g.finish(t, parent.Final)
	g.tick(t)
	done := read()
	row = done.AcceptanceDetail.Requirements[0]
	if row.State != "passed" || row.Final.Source != ports.ProofHostCheck || row.Final.EventID == nil ||
		row.Final.Version.Product == "" || done.AcceptanceDetail.Version.Product != row.Final.Version.Product {
		t.Fatalf("final host proof was not bound to the displayed version: %+v", done.AcceptanceDetail)
	}
}

func TestWorkflowStableSnapshotBeforeCheckpoint(t *testing.T) {
	g := newGitWorkflowFixture(t, []workflowNode{{name: "a"}}, false)
	first := g.tick(t)
	ch := first.Children[0]
	g.finish(t, "a")
	prep := g.launch(t, "a")
	before, err := g.store.Task(g.ctx, ch.Task.ID)
	must(t, err)
	m := *ch.Manifest
	ex := ports.ChildExecution{Parent: g.parentID, Child: ch, Manifest: m, Frozen: prep.Frozen, Control: ports.ParentFence{ParentID: g.parentID, ChildName: "a", Generation: ch.Generation, ControlEpoch: first.Epoch, RunID: &prep.RunID, ManifestSHA: &m.Digest}}
	a, err := g.engine.Backend.ExportChild(g.ctx, ex)
	must(t, err)
	second := parent.LocalBackend{Store: g.store, Git: g.repository, Runtime: historicalChildRuntime{store: g.store}}
	b, err := second.ExportChild(g.ctx, ex)
	must(t, err)
	after, err := g.store.Task(g.ctx, ch.Task.ID)
	must(t, err)
	if a.Commit == "" || a != b || string(g.git(before.Worktree.Path, "rev-parse", "HEAD")) != string(before.Worktree.Base) ||
		before.Product == nil || after.Product == nil || !slices.Equal(before.Product.Document, after.Product.Document) {
		t.Fatalf("repeated export changed checkout/product: first=%+v second=%+v", a, b)
	}
}

func TestWorkflowPinnedProductHandoff(t *testing.T) {
	for _, scenario := range []struct {
		name  string
		ready bool
	}{
		{name: "unchanged", ready: true},
		{name: "missing ref", ready: true},
		{name: "replaced ref"},
		{name: "symbolic ref"},
		{name: "worktree changed"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			g := newGitWorkflowFixture(t, []workflowNode{
				{name: "research"}, {name: "packaging"}, {name: "publish", deps: []string{"research", "packaging"}},
			}, false)
			start, err := g.authority.Parent(g.ctx, g.parentID)
			must(t, err)
			updateWorkflowFixture(t, g.authority, start, func(doc map[string]any) {
				doc["nodes"].(map[string]any)["research"].(map[string]any)["generation"] = 1
			})
			child := func(row ports.ParentSnapshot, name string) ports.ChildSnapshot {
				t.Helper()
				i := slices.IndexFunc(row.Children, func(ch ports.ChildSnapshot) bool { return ch.Task.ChildName == name })
				if i < 0 {
					t.Fatalf("missing child %q", name)
				}
				return row.Children[i]
			}
			g.tick(t)
			g.finish(t, "research")
			before := g.tick(t)
			research := child(before, "research")
			pin := research.Artifact
			if research.State != "passed" || pin == nil || pin.Generation != 1 ||
				child(before, "publish").State != "pending" {
				t.Fatalf("expected the generation-one pin and a waiting dependent: %s", research.Document)
			}
			wt := g.launch(t, "research").Worktree
			ref := "refs/ato/workflow-products/" + filepath.Base(wt.Path) + "/" + string(pin.ProductID)
			switch scenario.name {
			case "missing ref":
				g.git(g.repo.Root, "update-ref", "-d", ref)
			case "replaced ref":
				replacement := string(g.git(g.repo.Root, "commit-tree", string(pin.Tree), "-p", string(pin.Commit), "-m", "replacement"))
				g.git(g.repo.Root, "update-ref", ref, replacement)
			case "symbolic ref":
				target := "refs/ato/fixture-target"
				g.git(g.repo.Root, "update-ref", target, string(pin.Commit))
				g.git(g.repo.Root, "symbolic-ref", ref, target)
			case "worktree changed":
				must(t, os.WriteFile(filepath.Join(wt.Path, "research.txt"), []byte("changed after passing"), 0600))
			}
			g.finish(t, "packaging")
			packagingRun := g.launch(t, "packaging")
			reads := map[ports.TaskID]int{}
			policy := g.repository.FrozenSpec
			g.repository.FrozenSpec = func(ctx context.Context, b ports.TaskBinding) (ports.FrozenSpec, error) {
				reads[b.ID]++
				return policy(ctx, b)
			}
			after := g.tick(t)
			packaging, publish := child(after, "packaging"), child(after, "publish")
			checks, err := g.store.CurrentChecks(g.ctx, packaging.Task.ID, &packagingRun.RunID)
			must(t, err)
			if packaging.State != "passed" || packaging.Artifact == nil || packaging.Artifact.RunID != packagingRun.RunID ||
				len(checks) != 1 || checks[0].State != "passed" || checks[0].Proof.Source != ports.ProofHostCheck ||
				checks[0].Proof.Binding.ProductID == nil || *checks[0].Proof.Binding.ProductID != packaging.Artifact.ProductID {
				t.Fatalf("packaging did not pass with a bound host check: %s", packaging.Document)
			}
			receipts, err := g.authority.ReadReceipts(g.ctx, "fixture", ports.ReceiptsRequest{ParentID: g.parentID, Consumer: "handoff"})
			must(t, err)
			if !slices.ContainsFunc(receipts.Receipts, func(r ports.ParentReceipt) bool {
				return r.Kind == "passed" && r.ChildID != nil && *r.ChildID == packaging.Task.ID &&
					r.RunID != nil && *r.RunID == packagingRun.RunID && r.CurrentGeneration && r.CurrentRun
			}) {
				t.Fatal("packaging has no current passed receipt")
			}
			if scenario.name == "unchanged" {
				// QueryChild and ExportChild each check one snapshot. Running
				// RetainProduct also reads policy, before its per-file Git export.
				if reads[research.Task.ID] != 2 || reads[packaging.Task.ID] <= 2 {
					t.Fatalf("policy reads for pinned and fresh products: research=%d packaging=%d", reads[research.Task.ID], reads[packaging.Task.ID])
				}
			}
			if scenario.ready {
				current := child(after, "research").Artifact
				if publish.State != "running" || publish.Manifest == nil ||
					!slices.Equal(publish.Manifest.Dependencies, []ports.DependencyProduct{*packaging.Artifact, *pin}) ||
					current == nil || *current != *pin ||
					string(g.git(g.repo.Root, "rev-parse", "--verify", ref)) != string(pin.Commit) {
					t.Fatalf("downstream did not launch with both pinned products: %s", publish.Document)
				}
			} else if publish.RunID != nil || publish.Manifest != nil || len(g.launches) != 2 {
				t.Fatalf("changed upstream evidence authorized a downstream launch: %s", publish.Document)
			}
		})
	}
}

func TestWorkflowManualAcceptanceBinding(t *testing.T) {
	g := newGitWorkflowFixture(t, []workflowNode{{name: "a", manual: true}, {name: "join", deps: []string{"a"}}}, true)
	g.tick(t)
	g.finish(t, "a")
	first := g.tick(t)
	accept := func(child ports.ChildSnapshot, note string) {
		t.Helper()
		if child.State != "awaiting_acceptance" || child.Artifact == nil || child.Manifest == nil || child.RunID == nil {
			t.Fatalf("missing manual gate: %+v", child)
		}
		bound := ports.AcceptanceBinding{ProductID: child.Artifact.ProductID, RunID: *child.RunID, Generation: child.Generation, InputSHA256: child.Manifest.Digest}
		ctl := parent.Control{Kind: ports.CommandAccept, Actor: "human", Fence: ports.ParentFence{ChildName: child.Task.ChildName}, Acceptance: &bound, Note: []byte(note)}
		wrong := bound
		wrong.ProductID = ports.ProductID("product-" + strings.Repeat("0", 64))
		ctl.Acceptance = &wrong
		requireCode(t, g.engine.ControlLocal(g.ctx, g.parentID, ctl), ports.ErrProductChanged)
		ctl.Acceptance = &bound
		must(t, g.engine.ControlLocal(g.ctx, g.parentID, ctl))
		now, err := g.authority.Parent(g.ctx, g.parentID)
		must(t, err)
		member := now.Final
		if child.Task.Kind != ports.FinalTask {
			member = now.Children[0]
		}
		if member.State != "passed" || member.Approval == nil || *member.Approval != bound {
			t.Fatalf("human receipt did not bind accepted member: %+v", member)
		}
	}
	if first.Children[1].State != "pending" || len(g.launches) != 1 {
		t.Fatal("join ran before manual acceptance")
	}
	accept(first.Children[0], "inspect child")
	g.tick(t)
	g.finish(t, "join")
	g.tick(t)
	g.finish(t, parent.Final)
	waiting := g.tick(t)
	if waiting.Status != "waiting_input" {
		t.Fatalf("final manual gate: %s", waiting.Status)
	}
	accept(waiting.Final, "inspect final")
	done := g.tick(t)
	if done.Status != "completed" {
		t.Fatalf("approved DAG state %s", done.Status)
	}
	requireCode(t, g.engine.ControlLocal(g.ctx, g.parentID, parent.Control{Kind: ports.CommandResume}), ports.ErrNotResumable)
	stable, err := g.authority.Parent(g.ctx, g.parentID)
	must(t, err)
	if !slices.Equal(done.Document, stable.Document) {
		t.Fatal("rejected resume changed acceptance")
	}
}

func TestWorkflowConflictedMergeRequiresBoundResolution(t *testing.T) {
	g := newGitWorkflowFixture(t, []workflowNode{{name: "a"}, {name: "b"}, {name: "join", deps: []string{"a", "b"}}}, false)
	fixtureExecutorFields(g.executor).Workers[ports.ProviderCodex] = workflowFixtureWorker(func(_ context.Context, r ports.WorkerRequest) (ports.WorkerResult, error) {
		return ports.WorkerResult{Status: ports.WorkerCompleted, Reported: true}, os.WriteFile(filepath.Join(r.Worktree, "collision.txt"), []byte(r.Dispatch.Run.Task.ChildName+"\n"), 0600)
	})
	g.tick(t)
	g.finish(t, "a")
	g.finish(t, "b")
	conflict := g.tick(t)
	join := conflict.Children[2]
	if join.State != "integration_conflict" || join.Manifest == nil {
		t.Fatalf("missing conflict: %s", join.State)
	}
	var m struct {
		Conflict    struct{ Paths []string }
		Integration struct {
			Path   string `json:"worktree_path"`
			Branch string
		}
	}
	must(t, json.Unmarshal(join.Manifest.Document, &m))
	if !slices.Contains(m.Conflict.Paths, "collision.txt") {
		t.Fatalf("wrong conflict paths: %v", m.Conflict.Paths)
	}
	resolve := func(oid ports.GitOID) error {
		return g.engine.ControlLocal(g.ctx, g.parentID, parent.Control{Kind: ports.CommandResolve, Fence: ports.ParentFence{ChildName: "join"}, Resolution: oid})
	}
	requireCode(t, resolve(conflict.Definition.Spec.Base), ports.ErrInvalidEvidence)
	wt := m.Integration.Path
	must(t, os.WriteFile(filepath.Join(wt, "collision.txt"), []byte("reviewed merge\n"), 0600))
	g.git(wt, "add", "collision.txt")
	prior := ports.GitOID(g.git(wt, "rev-parse", "HEAD"))
	requireCode(t, resolve(prior), ports.ErrInvalidEvidence)
	g.git(wt, "commit", "--no-edit")
	head := ports.GitOID(g.git(wt, "rev-parse", "HEAD"))
	untracked := filepath.Join(wt, "synthetic-untracked")
	must(t, os.WriteFile(untracked, []byte("dirty"), 0600))
	requireCode(t, resolve(head), ports.ErrInvalidEvidence)
	must(t, os.Remove(untracked))
	g.git(wt, "reset", "--hard", string(conflict.Definition.Spec.Base))
	requireCode(t, resolve(conflict.Definition.Spec.Base), ports.ErrInvalidEvidence)
	g.git(wt, "reset", "--hard", string(head))
	g.git(wt, "checkout", "--detach", string(head))
	requireCode(t, resolve(head), ports.ErrInvalidEvidence)
	g.git(wt, "checkout", m.Integration.Branch)
	must(t, resolve(head))
	ready := g.tick(t).Children[2]
	if ready.Manifest == nil || ready.Manifest.Resolution == nil || *ready.Manifest.Resolution != head || g.launch(t, "join").Task.ID != join.Task.ID {
		t.Fatalf("resolution not used: %+v", ready)
	}
}
