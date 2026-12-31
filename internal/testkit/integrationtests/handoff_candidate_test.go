package integrationtests

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
	"github.com/Aias00/agent-task-orchestrator/internal/core/verification"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/host"
)

// This experiment has no scheduler hook, dependency gate, consumer or API.
// Run the producer on a real temporary Git/SQLite graph, pause at entry to the
// review adapter, then exercise only the separate candidate journal.
func TestIsolatedHandoffCandidate(t *testing.T) {
	if os.Getenv("ATO_TEST_CANDIDATE_WRITER") == "1" {
		trialWriter(t)
		return
	}
	requireGitIntegration(t)
	for _, committed := range []bool{false, true} {
		name := "uncommitted_with_material"
		if committed {
			name = "committed_empty_material"
		}
		t.Run(name, func(t *testing.T) {
			f, raw := prepareGitGraph(t, 2, "true", false, graphChild{name: "fix"}, graphChild{name: "bench", dependsOn: []string{"fix"}})
			spec := editableRepairSpec(t, raw)
			producer := spec["children"].([]any)[0].(map[string]any)
			producer["reviewer"] = map[string]any{"agent": map[string]any{"kind": "claude"}}
			admitRepairFixture(t, f, spec)
			setupFinalRepair(f)
			identity, err := (platform.Inspector{}).Identify(f.ctx, os.Getpid())
			must(t, err)
			f.process.self, f.queries.Runtime = &identity, f.executor.RuntimeRoot
			// The historical reader intentionally lacks live execution witnesses.
			backend := f.engine.Backend.(parent.LocalBackend)
			backend.Runtime = &host.RuntimeHost{App: f.app, Queries: f.queries}
			f.engine.Backend = backend
			f.app.Worktrees, f.app.Products = f.repoGit, f.repoGit
			f.executor.Proof, f.executor.Publication = f.store, f.store
			f.executor.Packages = verification.Packages{Git: f.repoGit, Exec: platform.Executor{}, Env: []string{}}
			initial, err := f.authority.Parent(f.ctx, f.parentID)
			must(t, err)
			add := func(note string) {
				t.Helper()
				child := initial.Children[0].Task
				key := ports.RequestKey("material-" + note)
				_, err := f.authority.AppendParentInput(f.ctx, child,
					ports.RequestIntent{Caller: auth.LocalCaller(), Operation: ports.OpInputAdd, Key: key},
					ports.InputAddRequest{Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: child.ID}, Key: &key}, Text: note})
				must(t, err)
			}
			if !committed {
				add("first")
			}
			var dispatch ports.DispatchIntent
			f.executor.Workers[ports.ProviderCodex] = workflowFixtureWorker(func(_ context.Context, req ports.WorkerRequest) (ports.WorkerResult, error) {
				if dispatch.Ref.ID != 0 || req.Dispatch.Run.Task.ChildName != "fix" {
					t.Fatal("unexpected dispatch")
				}
				dispatch = req.Dispatch
				must(t, os.WriteFile(filepath.Join(req.Worktree, "fix.txt"), []byte("checked\n"), 0600))
				if committed {
					workflowGit(t, req.Worktree, "add", "--", "fix.txt")
					workflowGit(t, req.Worktree, "commit", "-m", "producer")
				}
				return ports.WorkerResult{Reported: true, Status: ports.WorkerCompleted}, nil
			})
			reviews := 0
			f.executor.Reviewers = map[ports.ProviderKind]ports.ReviewAdapter{ports.ProviderClaude: fixtureReviewFunc(func(req ports.ReviewRequest) ports.ReviewResult {
				reviews++
				before := f.tick(t)
				assertCandidateIsolated(t, f, before)
				observe := func() candidateObservation { return readCandidateObservation(t, f, dispatch, req.Binding) }
				wt := *f.launched[0].Worktree
				originalRefs := workflowGit(t, wt.Path, "for-each-ref", "--format=%(refname) %(objectname)")
				originalStatus := workflowGit(t, wt.Path, "status", "--porcelain")
				if (originalStatus == "") != committed {
					t.Fatal("wrong checkout fixture")
				}
				start := time.Now()
				observation := observe()
				source, state := observation.verify()
				if state != "current" || (source.Revision == 0) != committed {
					t.Fatalf("invalid initial observation: %s; run %s/%d, review %d, dispatch %d, generation %v, inputs %d/%d, checks %d, events %v",
						state, observation.run.State, observation.run.Binding.Attempt, req.Binding.Run.Attempt, dispatch.Ref.ID, dispatch.Run.Task.Generation,
						observation.material.Revision, dispatch.Inputs.Revision, len(observation.checks), observation.kinds)
				}
				readTime := time.Since(start)
				issuance, err := contract.NewID("request")
				must(t, err)
				step := trialStep{Proof: trialProof{Format: 1, Issue: issuance, Source: source}, Status: state}
				intent := step.interrupt(t, f.root, "intent")
				if intent.State != "intent" || intent.Version != 1 || step.run(t, f.root) != intent ||
					workflowGit(t, wt.Path, "for-each-ref", "refs/ato/workflow-candidates/") != "" {
					t.Fatal("intent replay issued an object or an extra row")
				}
				if fresh, state := observe().verify(); state != "current" || fresh != source {
					t.Fatal("stale intent")
				}
				start = time.Now()
				retained, err := f.repoGit.RetainProduct(f.ctx, wt, source.Product, false)
				must(t, err)
				if retained.Tree == nil || retained.Commit == nil || (*retained.Commit == source.Head) != committed ||
					workflowGit(t, wt.Path, "show", string(*retained.Commit)+":fix.txt") != "checked" ||
					workflowGit(t, wt.Path, "rev-parse", string(*retained.Commit)+"^{tree}") != string(*retained.Tree) {
					t.Fatal("candidate did not preserve the checked bytes")
				}
				after, state := observe().verify()
				if state != "current" || source != after {
					t.Fatalf("producer changed during retention: %s", state)
				}
				sealTime := time.Since(start)
				step.Proof.Commit, step.Proof.Tree = *retained.Commit, *retained.Tree
				recoverTrial(t, f, step, observe, readTime+sealTime)
				testTrialChanges(t, f, step, observation)
				testTrialBeforeRegistration(t, f, step)
				testTrialInterruptedSeal(t, f, step, observe)
				measureTrialRegistration(t, f, step, observe)
				if !committed {
					add("late")
				}
				live := observe()
				if committed {
					live.parent.Stop = true
				} // STOP injection stays in the fixture.
				changed := step
				changed.Proof.Source, changed.Status = live.verify()
				if !committed && changed.Status != "material_changed" || committed && changed.Status != "stopped" {
					t.Fatalf("missed producer change: %s", changed.Status)
				}
				withdrawn := changed.interrupt(t, f.root, "revoked")
				if withdrawn.State != "revoked" || withdrawn.Reason != changed.Status || step.run(t, f.root) != withdrawn ||
					!releaseTrial(t, f.root, step.Proof) || !releaseTrial(t, f.root, step.Proof) {
					t.Fatal("replayed issue revived a revoked trial or failed cleanup")
				}
				if workflowGit(t, wt.Path, "for-each-ref", "--format=%(refname) %(objectname)") != originalRefs ||
					workflowGit(t, wt.Path, "status", "--porcelain") != originalStatus {
					t.Fatal("retention changed the checkout or a branch")
				}
				assertCandidateIsolated(t, f, f.tick(t))
				return fixtureCoverage(t, req, initial.Definition.Children[0].Spec.Contract.Acceptance, regressionVerdict("approve"))
			})}
			f.tick(t)
			executeRepairRun(t, f, 0, "fix")
			// No post-review tick. The isolated test must never dispatch bench.
			if len(f.launched) != 1 || reviews != 1 {
				t.Fatalf("launches=%d reviews=%d", len(f.launched), reviews)
			}
		})
	}
}

func assertCandidateIsolated(t *testing.T, f *gitGraphFixture, p ports.ParentSnapshot) {
	t.Helper()
	a, b := p.Children[0], p.Children[1]
	if a.Task.ChildName != "fix" || a.State != "running" || a.Artifact != nil || a.Approval != nil || a.Input.Covered != nil ||
		b.Task.ChildName != "bench" || b.State != "pending" || b.Manifest != nil || b.RunID != nil || b.Artifact != nil ||
		p.Final.RunID != nil || p.Final.Manifest != nil || len(f.launched) != 1 || len(p.Graph) != 0 {
		t.Fatalf("candidate affected a strict graph: %s %s %s, launches=%d", a.State, b.State, p.Final.State, len(f.launched))
	}
	if filepath.Base(f.launched[0].Worktree.Path) == string(b.Task.ID) ||
		bytes.Contains([]byte(workflowGit(t, f.repo.Root, "worktree", "list", "--porcelain")), []byte(b.Task.ID)) {
		t.Fatal("consumer checkout exists")
	}
	if refs := workflowGit(t, f.repo.Root, "for-each-ref", "refs/ato/workflow-products/"); refs != "" {
		t.Fatal("formal product ref created")
	}
	row, err := f.store.Task(f.ctx, a.Task.ID)
	must(t, err)
	if row.Product != nil || row.Acceptance != nil {
		t.Fatal("candidate appeared as a formal product")
	}
	events, err := f.store.Events(f.ctx, a.Task.ID, nil, 200)
	must(t, err)
	for _, e := range events {
		if e.Kind == "task_input_covered" {
			t.Fatal("premature input coverage")
		}
	}
}

// All fields in the stable binding survive a restart. No file paths, text,
// prompts or review contents need to be copied into the journal.
type candidateSource struct {
	Repo, Graph, Spec, Reviewer, Manifest, Material, Checks, CheckFiles ports.SHA256
	Parent, Task, Checkout                                              ports.TaskID
	Key                                                                 string
	Epoch                                                               ports.Epoch
	GraphRevision, Revision                                             ports.Revision
	Generation                                                          ports.Generation
	Run                                                                 ports.RunID
	Attempt                                                             ports.Attempt
	Worker, Batch, Snapshot                                             ports.EventID
	Host                                                                ports.InstanceID
	Head, Base                                                          ports.GitOID
	Product                                                             ports.ProductID
}

type candidateObservation struct {
	parent   ports.ParentSnapshot
	run      ports.RunRecord
	task     ports.TaskRecord
	review   ports.ReviewerRequestBinding
	worker   ports.DispatchIntent
	material *ports.InputSnapshot
	checks   []ports.CheckReceipt
	product  ports.Product
	head     ports.GitOID
	events   []ports.Event
	kinds    []string
}

func readCandidateObservation(t *testing.T, f *gitGraphFixture, w ports.DispatchIntent, r ports.ReviewerRequestBinding) candidateObservation {
	t.Helper()
	p, err := f.authority.Parent(f.ctx, f.parentID)
	must(t, err)
	a := p.Children[0]
	rows, err := f.authority.ReadParentInputs(f.ctx, a.Task)
	must(t, err)
	material, err := task.FreezeInputRecords(a.Task.ID, rows)
	must(t, err)
	row, err := f.store.Task(f.ctx, a.Task.ID)
	must(t, err)
	run, err := f.store.Run(f.ctx, r.Run.RunID)
	must(t, err)
	checks, err := f.store.CurrentChecks(f.ctx, a.Task.ID, a.RunID)
	must(t, err)
	events, err := f.store.Events(f.ctx, a.Task.ID, nil, 200)
	must(t, err)
	if len(events) == 200 {
		t.Fatal("incomplete event page")
	}
	product, err := f.repoGit.Snapshot(f.ctx, *row.Worktree)
	must(t, err)
	obs := candidateObservation{parent: p, task: row, run: run, worker: w, review: r, material: &material, checks: checks, product: product,
		head: ports.GitOID(workflowGit(t, row.Worktree.Path, "rev-parse", "HEAD")), events: events}
	for _, e := range events {
		obs.kinds = append(obs.kinds, e.Kind)
	}
	return obs
}

func (o candidateObservation) verify() (candidateSource, string) {
	var missing candidateSource
	p, w, r := o.parent, o.worker, o.review
	a, spec := p.Children[0], o.task.Spec
	if p.Stop || o.task.Stop || o.run.Stop {
		return missing, "stopped"
	}
	if a.State == "unknown" || o.run.Child != nil || o.material == nil || a.Manifest == nil || a.RunID == nil ||
		spec.Reviewer == nil || o.task.Worktree == nil || w.Inputs.Ref == nil || len(o.checks) == 0 {
		return missing, "unknown"
	}
	if a.State != "running" || o.run.State != ports.RunRunning || a.Artifact != nil || o.task.Product != nil ||
		o.run.Kind != ports.RunInitial || *a.RunID != w.Run.RunID ||
		r.Run.RunID != w.Run.RunID || o.run.Binding.RunID != w.Run.RunID || w.Run.Task.ID != a.Task.ID ||
		w.Run.Attempt < 1 || r.Run.Attempt != w.Run.Attempt || w.Run.Owner != o.run.Binding.Owner || w.SpecSHA != spec.Digest || r.ConfigSHA != spec.Reviewer.Digest ||
		!ports.Equal(w.Run.Task.Generation, &a.Generation) || w.Ref.ID < 1 || w.Ref.TaskID != a.Task.ID || !ports.Equal(w.Ref.RunID, a.RunID) ||
		r.Phase != ports.ReviewInitial || a.Manifest.Base != o.product.Base || r.Product != o.product.ID ||
		!contract.ValidSHA(a.Manifest.Digest) || !contract.ValidOID(o.head) {
		return missing, "producer_changed"
	}
	// This single producer fixture is a root. Missing or unexpected parents
	// cannot be treated as already accepted ancestors.
	if len(a.Manifest.Dependencies) != 0 || len(p.Definition.Children[0].DependsOn) != 0 {
		return missing, "ancestors_changed"
	}
	input := w.Inputs
	if w.Inputs.Ref.TaskID != a.Task.ID || !ports.Equal(w.Inputs.Ref.RunID, a.RunID) || w.Inputs.Ref.ID <= 0 ||
		o.material.Revision != a.Input.Stored || o.material.Revision != input.Revision ||
		o.material.Digest != input.Digest || r.InputSHA != input.Digest {
		return missing, "material_changed"
	}
	criteria := spec.Contract.Acceptance
	if len(criteria) != len(o.checks) {
		return missing, "unknown"
	}
	var batch ports.EventID
	var receipts []string
	for i, c := range criteria {
		check := o.checks[i]
		proof := check.Proof
		b := proof.Binding
		if proof.Event == nil || b.Input == nil || b.Input.Ref == nil || proof.RowID == nil {
			return missing, "unknown"
		}
		id, err := contract.CheckEvidenceDigest(spec, b, check)
		if c.Kind != ports.CommandCriterion || c.ID != check.Criterion || check.State != "passed" || check.Superseded || check.Delegated != nil ||
			proof.Source != ports.ProofHostCheck || proof.Instance != w.Ref.SourceInstance || proof.Event.TaskID != a.Task.ID ||
			!ports.Equal(proof.Event.RunID, a.RunID) || proof.Event.ID <= 0 || i > 0 && proof.Event.ID != batch ||
			b.TaskID != a.Task.ID || !ports.Equal(b.RunID, a.RunID) || !ports.Equal(b.Attempt, &w.Run.Attempt) ||
			!ports.Equal(b.Generation, &a.Generation) || !ports.Equal(b.Base, &o.product.Base) || !ports.Equal(b.ProductID, &o.product.ID) ||
			b.Input.Revision != input.Revision || b.Input.Digest != input.Digest || b.Input.Ref.ID != input.Ref.ID ||
			check.CheckFilesSHA256 != spec.CheckFilesDigest() || err != nil || string(id) != proof.ReceiptID ||
			len(check.Invocations) != len(c.Checks) {
			return missing, "checks_changed"
		}
		for j, cmd := range check.Invocations {
			if !cmd.Passed || cmd.ExitCode != 0 || !slices.Equal(cmd.Argv, c.Checks[j]) {
				return missing, "checks_changed"
			}
		}
		batch = proof.Event.ID
		receipts = append(receipts, proof.ReceiptID)
	}
	if !o.resolved(batch) {
		return missing, "unknown"
	}
	digest, err := contract.Digest(receipts)
	if err != nil {
		return missing, "unknown"
	}
	checkout := a.Task.ID
	if o.task.Worktree.Task.LocalTaskID != nil {
		checkout = *o.task.Worktree.Task.LocalTaskID
	}
	return candidateSource{Repo: contract.SHA256([]byte(a.Task.Repository.Key)), Graph: p.Definition.Digest,
		Spec: spec.Digest, Reviewer: r.ConfigSHA, Manifest: a.Manifest.Digest, Material: input.Digest,
		Checks: digest, CheckFiles: spec.CheckFilesDigest(), Parent: p.Task.ID, Task: a.Task.ID, Key: a.Task.ChildName, Checkout: checkout,
		Epoch: p.Epoch, GraphRevision: ports.Revision(len(p.Graph)), Revision: input.Revision, Generation: a.Generation,
		Run: w.Run.RunID, Attempt: w.Run.Attempt, Worker: w.Ref.ID, Batch: batch, Snapshot: input.Ref.ID, Host: w.Ref.SourceInstance,
		Head: o.head, Base: o.product.Base, Product: o.product.ID}, "current"
}

func (o candidateObservation) resolved(batch ports.EventID) bool {
	var worker, finished, resolved bool
	for _, e := range o.events {
		if !ports.Equal(e.Ref.RunID, &o.worker.Run.RunID) {
			continue
		}
		var detail struct {
			ID      ports.EventID     `json:"dispatch_id"`
			Passed  bool              `json:"passed"`
			State   ports.EffectState `json:"state"`
			Failure *ports.ErrorCode  `json:"failure"`
		}
		if json.Unmarshal(e.Detail, &detail) != nil {
			return false
		}
		switch e.Kind {
		case "worker_dispatch_resolved":
			worker = detail.ID == o.worker.Ref.ID && detail.State == ports.EffectApplied
		case "checks_finished":
			finished = detail.ID == batch && detail.Passed && detail.Failure == nil
		case "verification_dispatch_resolved":
			if detail.ID == batch {
				resolved = detail.Passed && detail.Failure == nil
			}
		}
	}
	return worker && finished && resolved
}

func recoverTrial(t *testing.T, f *gitGraphFixture, step trialStep, observe func() candidateObservation, elapsed time.Duration) {
	t.Helper()
	ref := step.Proof.ref(t)
	// Stop between the two durable stores. Reconstruct the registration
	// only after rechecking the very same source and pinned Git objects.
	sealed := step.interrupt(t, f.root, "ref")
	if sealed.State != "sealed" || sealed.Version != 2 || sealed.Proof != step.Proof ||
		workflowGit(t, f.repo.Root, "rev-parse", ref) != string(step.Proof.Commit) {
		t.Fatal("orphan ref was treated as registered")
	}
	assertCandidateIsolated(t, f, f.tick(t))
	if current, state := observe().verify(); state != "current" || current != step.Proof.Source {
		t.Fatal("cannot recover original source")
	}
	saved := step.interrupt(t, f.root, "available")
	if saved.State != "available" || saved.Version != 3 || saved.Proof != step.Proof || step.run(t, f.root) != saved ||
		releaseTrial(t, f.root, step.Proof) {
		t.Fatal("replayed or released a live registration")
	}
	stat, err := os.Stat(filepath.Join(f.root, "trial.db"))
	must(t, err)
	raw, err := json.Marshal(step.Proof)
	must(t, err)
	t.Logf("material=%d, candidate=%s, commit=%s tree=%s, observe+retain+recheck=%s (journal/crash/replay excluded), proof=%d bytes, SQLite=%d bytes",
		step.Proof.Source.Revision, ref, step.Proof.Commit, step.Proof.Tree, elapsed, len(raw), stat.Size())
	assertCandidateIsolated(t, f, f.tick(t))
	for _, gap := range []string{"observation", "materials", "checks", "batch", "dispatch", "timeout"} {
		sample := observe()
		switch gap {
		case "observation":
			sample.parent.Children[0].State = "unknown"
		case "materials":
			sample.material = nil
		case "checks":
			sample.checks = nil
		case "batch":
			sample.checks[0].Proof.Event = nil
		case "dispatch":
			sample.events = nil
		case "timeout":
			// Exercise a real expired read without mutating the producer.
			ctx, cancel := context.WithDeadline(f.ctx, time.Now().Add(-time.Second))
			defer cancel()
			checks, err := f.store.CurrentChecks(ctx, step.Proof.Source.Task, &step.Proof.Source.Run)
			if err == nil || ctx.Err() != context.DeadlineExceeded {
				t.Fatal("expected read timeout")
			}
			sample.checks = checks
		}
		unknown := step
		unknown.Proof.Source, unknown.Status = sample.verify()
		if unknown.Status != "unknown" {
			t.Fatalf("%s: missing evidence became %s", gap, unknown.Status)
		}
		missing := unknown
		missing.Proof.Issue, err = contract.NewID("request")
		must(t, err)
		missing.Proof.Commit, missing.Proof.Tree = "", ""
		if missing.run(t, f.root).Version != 0 {
			t.Fatal("issued without evidence")
		}
		paused := unknown.run(t, f.root)
		if paused.State != "suspended" || paused.Version != saved.Version+1 || paused.Proof != saved.Proof || unknown.run(t, f.root) != paused {
			t.Fatalf("%s: uncertain source not paused", gap)
		}
		step.Proof.Source, step.Status = observe().verify()
		saved = step.run(t, f.root)
		if saved.State != "available" || saved.Version != paused.Version+1 || saved.Proof != paused.Proof {
			t.Fatal("mismatched recovery")
		}
	}
}

func testTrialChanges(t *testing.T, f *gitGraphFixture, original trialStep, observed candidateObservation) {
	t.Helper()
	git := func(args ...string) string { t.Helper(); return workflowGit(t, f.repo.Root, args...) }
	peer := original.Proof.ref(t)
	other := git("commit-tree", string(original.Proof.Tree), "-p", string(original.Proof.Commit), "-m", "same bytes, different lineage")
	for _, cause := range []string{"generation", "attempt", "manifest", "checks", "receipt", "reviewer", "input", "head", "ref", "stop"} {
		t.Run(cause, func(t *testing.T) {
			step := original
			key, err := contract.NewID("request")
			must(t, err)
			step.Proof.Issue = key
			ref := step.Proof.ref(t)
			intent := step
			intent.Proof.Commit, intent.Proof.Tree = "", ""
			if ref == peer || intent.run(t, f.root).State != "intent" || step.run(t, f.root).State != "available" {
				t.Fatal("independent issuance not recorded")
			}
			sample := observed
			sample.parent.Children = slices.Clone(observed.parent.Children)
			sample.checks = slices.Clone(observed.checks)
			member := &sample.parent.Children[0]
			switch cause {
			case "generation":
				member.Generation++
			case "attempt":
				sample.worker.Run.Attempt++
			case "manifest":
				manifest := *member.Manifest
				manifest.Digest = contract.SHA256([]byte("other manifest"))
				member.Manifest = &manifest
			case "checks":
				sample.checks[0].State = "failed"
			case "receipt":
				sample.checks[0].Proof.ReceiptID = "another-receipt"
			case "reviewer":
				sample.review.ConfigSHA = contract.SHA256([]byte("replaced"))
			case "input":
				sample.worker.Inputs.Digest = contract.SHA256([]byte("same revision, different input"))
			case "head":
				sample.head = ports.GitOID(other)
			case "ref":
				git("update-ref", ref, other, string(step.Proof.Commit))
			case "stop":
				sample.parent.Stop = true
			}
			changed := step
			changed.Proof.Source, changed.Status = sample.verify()
			retired := changed.run(t, f.root)
			if retired.State != "revoked" || retired.Version != 4 || retired.Proof != step.Proof || retired.Reason == "" ||
				step.run(t, f.root) != retired || intent.run(t, f.root) != retired {
				t.Fatal("withdrawal did not survive replay")
			}
			if cause == "ref" {
				if releaseTrial(t, f.root, step.Proof) || git("rev-parse", ref) != other {
					t.Fatal("deleted a replacement ref")
				}
				git("update-ref", "-d", ref, other) // Only this fixture wrote the replacement.
			} else if !releaseTrial(t, f.root, step.Proof) {
				t.Fatal("failed to retire owned trial ref")
			}
			if git("rev-parse", peer) != string(original.Proof.Commit) {
				t.Fatal("cleanup affected an unrelated candidate")
			}
		})
	}
}

func testTrialBeforeRegistration(t *testing.T, f *gitGraphFixture, step trialStep) {
	t.Helper()
	key, err := contract.NewID("request")
	must(t, err)
	step.Proof.Issue = key
	intent := step
	intent.Proof.Commit, intent.Proof.Tree = "", ""
	if intent.run(t, f.root).State != "intent" || step.interrupt(t, f.root, "ref").State != "sealed" {
		t.Fatal("missing interrupted seal")
	}
	changed := step
	changed.Proof.Source.Generation++
	retired := changed.run(t, f.root)
	if retired.State != "revoked" || retired.Version != 3 || step.run(t, f.root) != retired || !releaseTrial(t, f.root, step.Proof) {
		t.Fatal("a changed producer allowed orphan registration")
	}
}

func measureTrialRegistration(t *testing.T, f *gitGraphFixture, step trialStep, observe func() candidateObservation) {
	t.Helper()
	// Time a second, uninterrupted issue. The repository already has the
	// objects from recovery. Include all journal writes and ref verification.
	start := time.Now()
	source, state := observe().verify()
	key, err := contract.NewID("request")
	must(t, err)
	current := trialStep{Status: state, Proof: trialProof{Format: 1, Issue: key, Source: source}}
	if current.run(t, f.root).State != "intent" {
		t.Fatal("missing new intent")
	}
	retained, err := f.repoGit.RetainProduct(f.ctx, *f.launched[0].Worktree, source.Product, false)
	must(t, err)
	if !ports.Equal(retained.Commit, &step.Proof.Commit) || !ports.Equal(retained.Tree, &step.Proof.Tree) {
		t.Fatal("the original input did not produce the same immutable objects")
	}
	current.Proof.Source, current.Status = observe().verify()
	current.Proof.Commit, current.Proof.Tree = *retained.Commit, *retained.Tree
	if current.run(t, f.root).State != "available" {
		t.Fatal("registration failed")
	}
	t.Logf("warm registration=%s, launch count for bench and final=0", time.Since(start))
	current.Status = "trial_finished"
	if current.run(t, f.root).State != "revoked" || !releaseTrial(t, f.root, current.Proof) {
		t.Fatal("release after measurement")
	}
}

// A missing ref before registration and a lost ref after registration require
// different decisions, even when both reads follow a pause and a restart.
func testTrialInterruptedSeal(t *testing.T, f *gitGraphFixture, step trialStep, observe func() candidateObservation) {
	t.Helper()
	key, err := contract.NewID("request")
	must(t, err)
	step.Proof.Issue = key
	ref := step.Proof.ref(t)
	readRef := func() string { return workflowGit(t, f.repo.Root, "for-each-ref", "--format=%(objectname)", ref) }
	intent := step
	intent.Proof.Commit, intent.Proof.Tree = "", ""
	if intent.run(t, f.root).State != "intent" {
		t.Fatal("missing intent")
	}
	sealed := step.interrupt(t, f.root, "sealed")
	if sealed.State != "sealed" || sealed.Proof != step.Proof || sealed.Version != 2 || readRef() != "" {
		t.Fatal("expected only a sealed object before ref creation")
	}
	pause := func(prior trialRow) {
		t.Helper()
		missing := trialStep{Proof: trialProof{Issue: key}, Status: "unknown"}
		paused := missing.interrupt(t, f.root, "suspended")
		if paused.State != "suspended" || paused.Proof != prior.Proof || paused.Version != prior.Version+1 ||
			missing.run(t, f.root) != paused || readRef() != "" {
			t.Fatal("repeated missing observations changed the ref or lost the proof")
		}
		step.Proof.Source, step.Status = observe().verify()
		if step.Status != "current" || step.Proof != prior.Proof {
			t.Fatal("source changed during pause")
		}
	}
	pause(sealed)
	saved := step.run(t, f.root)
	if saved.State != "available" || saved.Version != 4 || step.run(t, f.root) != saved || readRef() != string(step.Proof.Commit) {
		t.Fatalf("interrupted seal was not registered exactly once: %s %s", saved.State, saved.Reason)
	}
	workflowGit(t, f.repo.Root, "update-ref", "-d", ref, string(step.Proof.Commit))
	pause(saved)
	retired := step.run(t, f.root)
	if retired.State != "revoked" || retired.Reason != "ref_changed" || step.run(t, f.root) != retired || readRef() != "" {
		t.Fatal("a previously registered ref was recreated after loss")
	}
	assertCandidateIsolated(t, f, f.tick(t))
}
