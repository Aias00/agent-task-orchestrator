package integrationtests

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

type retryPublicationProducts struct {
	ports.Products
	prepares, publishes, reconciles int
}

func (p *retryPublicationProducts) PrepareCommit(ctx context.Context, wt ports.Worktree, c ports.GitCandidate) (ports.GitCandidate, error) {
	p.prepares++
	return p.Products.PrepareCommit(ctx, wt, c)
}

func (p *retryPublicationProducts) PublishRefCAS(ctx context.Context, c ports.GitCandidate) (ports.GitPublication, error) {
	p.publishes++
	return p.Products.PublishRefCAS(ctx, c)
}

func (p *retryPublicationProducts) ReconcileRef(ctx context.Context, c ports.GitCandidate) (ports.GitPublication, error) {
	p.reconciles++
	return p.Products.ReconcileRef(ctx, c)
}

func retryOptIn(c map[string]any) { c["commit_on_completion"] = true }

func TestRetryPublishedContentChecksOnlyRecheck(t *testing.T) {
	for _, reviewer := range []struct {
		name   string
		config map[string]any
		turns  int
	}{
		{"single", map[string]any{"agent": map[string]any{"kind": "claude"}}, 1},
		{"panel", map[string]any{"members": []any{
			map[string]any{"id": "one", "agent": map[string]any{"kind": "claude"}},
			map[string]any{"id": "two", "agent": map[string]any{"kind": "codex"}},
		}}, 2},
	} {
		t.Run(reviewer.name, func(t *testing.T) {
			r := newReviewRegression(t, reviewer.config, nil, retryOptIn)
			reviewCalls := 0
			r.onReview = func(ports.ReviewRequest) ports.ReviewResult {
				reviewCalls++
				return regressionVerdict("approve")
			}
			products := &retryPublicationProducts{Products: r.engine.Products}
			r.engine.Products = products
			initial := r.run(t, "completed", "")
			if initial.HostGit == nil || initial.HostGit.State != ports.EffectApplied || initial.HostGit.Candidate.Commit == initial.Spec.Base {
				t.Fatalf("initial publication missing: %+v", initial.HostGit)
			}
			checkCalls := 0
			r.onCheck = func(ports.ExecRequest) int {
				checkCalls++
				return 0
			}
			r.prep.ChecksOnly = true
			r.prepareRecheck(t)
			rechecked := r.run(t, "completed", "")
			if got := prSnapshot(t, r, string(initial.HostGit.Candidate.Commit)); !got.Accepted || got.Comparison != "aligned" || got.Verdict != "approve" {
				t.Fatalf("rechecked: %+v", got)
			}
			if r.workerCalls != 1 || reviewCalls != reviewer.turns || checkCalls != 1 || products.prepares != 1 || products.publishes != 1 || products.reconciles < 2 {
				t.Fatalf("calls worker=%d review=%d check=%d prepare=%d publish=%d observe=%d", r.workerCalls, reviewCalls, checkCalls, products.prepares, products.publishes, products.reconciles)
			}
			original := decode[map[string]json.RawMessage](t, initial.Product.Document)
			current := decode[map[string]json.RawMessage](t, rechecked.Product.Document)
			if !bytes.Equal(original["host_finalization"], current["host_finalization"]) || rechecked.Product.ID != initial.Product.ID ||
				rechecked.Product.Run.RunID != r.prep.RunID {
				t.Fatalf("published or check provenance changed incorrectly: %s -> %s", initial.Product.Document, rechecked.Product.Document)
			}
			head := fixtureGit(t, r.localFixture)(r.repo.Root, "rev-parse", initial.HostGit.Candidate.Ref)
			if string(head) != string(initial.HostGit.Candidate.Commit) {
				t.Fatalf("task ref moved: %s", head)
			}
			must(t, os.WriteFile(filepath.Join(initial.Worktree.Path, "unrelated.txt"), []byte("drift"), 0600))
			r.prepareRecheck(t)
			refused := r.run(t, "blocked", ports.ErrProductChanged)
			if checkCalls != 1 || products.publishes != 1 || !bytes.Equal(refused.Product.Document, rechecked.Product.Document) {
				t.Fatalf("drift reached checks/publication or replaced product: %+v", refused.Product)
			}
			must(t, os.Remove(filepath.Join(initial.Worktree.Path, "unrelated.txt")))
			git := fixtureGit(t, r.localFixture)
			var foreign string
			r.onCheck = func(ports.ExecRequest) int {
				checkCalls++
				c := initial.HostGit.Candidate
				foreign = string(git(r.repo.Root, "commit-tree", string(c.Tree), "-p", string(c.Commit), "-m", "same tree concurrent update"))
				git(r.repo.Root, "update-ref", c.Ref, foreign, string(c.Commit))
				return 0
			}
			r.prepareRecheck(t)
			conflict := r.run(t, "blocked", ports.ErrHostGitConflict)
			if checkCalls != 2 || products.prepares != 1 || products.publishes != 1 ||
				!bytes.Equal(conflict.Product.Document, rechecked.Product.Document) ||
				string(git(r.repo.Root, "rev-parse", initial.HostGit.Candidate.Ref)) != foreign {
				t.Fatalf("settlement accepted or overwrote a concurrent ref: %+v", conflict.Product)
			}
		})
	}
}

// legacyTaskPublisher models the pre-auto-landing host effect. The real
// settlement path persists the completed receipt used by the later recheck.
type legacyTaskPublisher struct {
	ports.Products
	git func(string, ...string) []byte
}

func (p legacyTaskPublisher) PrepareCommit(ctx context.Context, wt ports.Worktree, c ports.GitCandidate) (ports.GitCandidate, error) {
	c, err := p.Products.PrepareCommit(ctx, wt, c)
	if err != nil || c.Commit == c.Expected {
		return c, err
	}
	msg := "Complete ATO task " + string(wt.Task.ID) + "\n\nVerified run: " + string(c.Run.RunID) + "\nProduct: " + string(c.Product.ID)
	c.Commit = ports.GitOID(p.git(wt.Path, "commit-tree", string(c.Tree), "-p", string(c.Expected), "-m", msg))
	return c, nil
}

func (p legacyTaskPublisher) PublishRefCAS(_ context.Context, c ports.GitCandidate) (ports.GitPublication, error) {
	p.git(c.Run.Task.Repository.Root, "update-ref", "--no-deref", c.Ref, string(c.Commit), string(c.Expected))
	return ports.GitPublication{Candidate: c, State: ports.EffectApplied, RefHead: &c.Commit}, nil
}

func TestRetryRecheckLegacyTaskPublication(t *testing.T) {
	requireGitIntegration(t)
	r := newReviewRegression(t, nil, nil, retryOptIn)
	git := fixtureGit(t, r.localFixture)
	git(r.repo.Root, "branch", "-M", "main")
	products := r.engine.Products
	r.engine.Products = legacyTaskPublisher{Products: products, git: git}
	initial := r.run(t, "completed", "")
	c := initial.HostGit.Candidate
	if c.Commit == c.Expected || initial.HostGit.State != ports.EffectApplied || string(git(r.repo.Root, "rev-parse", c.Ref)) != string(c.Commit) {
		t.Fatal("expected a completed task-ref publication with a changed product")
	}

	r.engine.Products = products
	r.prep.ChecksOnly = true
	r.prepareRecheck(t)
	row := r.run(t, "completed", "")
	oldReceipt := decode[map[string]json.RawMessage](t, initial.Product.Document)["host_finalization"]
	newReceipt := decode[map[string]json.RawMessage](t, row.Product.Document)["host_finalization"]
	if !bytes.Equal(newReceipt, oldReceipt) || string(git(r.repo.Root, "rev-parse", "main")) != string(c.Expected) ||
		string(git(r.repo.Root, "rev-parse", c.Ref)) != string(c.Commit) || len(git(r.repo.Root, "for-each-ref", "refs/ato/landed")) != 0 {
		t.Fatal("recheck changed the legacy receipt or publication")
	}
}

func TestRetryUpgradeWitnessedLegacyCandidate(t *testing.T) {
	requireGitIntegration(t)
	r := newReviewRegression(t, nil, nil, retryOptIn)
	git := fixtureGit(t, r.localFixture)
	git(r.repo.Root, "branch", "-M", "main")
	products := r.engine.Products
	r.engine.Products = retryPublicationFault{
		Products: legacyTaskPublisher{Products: products, git: git},
		afterCAS: func(ports.GitPublication) error { return errors.New("lost legacy settlement") },
	}
	requireCode(t, r.engine.Execute(r.ctx, r.prep), ports.ErrStateCorrupt)
	pending, err := r.store.Task(r.ctx, taskOne)
	must(t, err)
	c := pending.HostGit.Candidate
	if pending.HostGit.State != ports.EffectUnknown || string(git(r.repo.Root, "rev-parse", c.Ref)) != string(c.Commit) ||
		string(git(r.repo.Root, "rev-parse", "main")) != string(c.Expected) {
		t.Fatal("expected only the legacy task branch CAS to have completed")
	}
	r.engine.Products = products
	retryPrepareKind(t, r, ports.RunHostGit)
	landed := r.run(t, "completed", "")
	if landed.HostGit.Candidate.Commit != c.Commit || string(git(r.repo.Root, "rev-parse", "main")) != string(c.Commit) {
		t.Fatal("upgraded host did not land the original candidate")
	}
	git(r.repo.Root, "update-ref", "-d", "refs/ato/landed/"+string(c.Commit)+"/refs/heads/main", string(c.Commit))
	git(r.repo.Root, "reset", "--hard", string(c.Expected))
	r.prep.ChecksOnly = true
	r.prepareRecheck(t)
	r.run(t, "blocked", ports.ErrHostGitConflict)
}

func TestRetryRecheckMissingPrimaryLanding(t *testing.T) {
	requireGitIntegration(t)
	r := newReviewRegression(t, nil, nil, retryOptIn)
	git := fixtureGit(t, r.localFixture)
	git(r.repo.Root, "branch", "-M", "main")
	initial := r.run(t, "completed", "")
	c := initial.HostGit.Candidate
	ref := "refs/ato/landed/" + string(c.Commit) + "/refs/heads/main"
	git(r.repo.Root, "update-ref", "-d", ref, string(c.Commit))
	git(r.repo.Root, "reset", "--hard", string(c.Expected))
	r.prep.ChecksOnly = true
	r.prepareRecheck(t)
	r.run(t, "blocked", ports.ErrHostGitConflict)
	if string(git(r.repo.Root, "rev-parse", "main")) != string(c.Expected) ||
		string(git(r.repo.Root, "rev-parse", c.Ref)) != string(c.Commit) {
		t.Fatal("recheck changed the restored refs")
	}
}

func TestRetryHostGitRequiresExplicitOptIn(t *testing.T) {
	for _, name := range []string{"absent", "false"} {
		t.Run(name, func(t *testing.T) {
			r := newReviewRegression(t, nil, nil, func(c map[string]any) {
				c["authorization"] = "Commit to the task branch."
				if name == "false" {
					c["commit_on_completion"] = false
				}
			})
			worker := r.onWorker
			r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
				if req.Sandbox.Mode != ports.SandboxWorkspaceWrite || strings.Contains(req.Prompt, "commits the verified product") {
					t.Fatalf("free text changed Git delivery or sandbox: %s / %s", req.Prompt, req.Sandbox.Mode)
				}
				return worker(req)
			}
			row := r.run(t, "completed", "")
			head := fixtureGit(t, r.localFixture)(r.repo.Root, "rev-parse", row.Worktree.Ref)
			if row.HostGit != nil || string(head) != string(row.Spec.Base) {
				t.Fatalf("published without opt-in: %s, %+v", head, row.HostGit)
			}
		})
	}
}

func TestRetryHostGitRejectsRawModeChange(t *testing.T) {
	r := newReviewRegression(t, nil, map[string]any{"protected_paths": []string{"app.py"}}, retryOptIn,
		func(c map[string]any) { c["max_attempts"] = 1 })
	git := fixtureGit(t, r.localFixture)
	git(r.repo.Root, "config", "core.filemode", "false")
	r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
		must(t, os.Chmod(filepath.Join(req.Worktree, "app.py"), 0755))
		return ports.WorkerResult{Reported: true, Status: ports.WorkerCompleted}
	}
	r.onCheck = func(ports.ExecRequest) int { t.Fatal("raw protected mode change reached checks"); return 0 }
	row := r.run(t, "blocked", ports.ErrGuardrailViolation)
	head := git(r.repo.Root, "rev-parse", row.Worktree.Ref)
	if row.HostGit != nil || string(head) != string(row.Spec.Base) {
		t.Fatalf("published protected mode change: %s / %+v", head, row.HostGit)
	}
}

type retryPublicationFault struct {
	ports.Products
	beforePrepare func(ports.Worktree) error
	beforeCAS     func(ports.GitCandidate)
	afterCAS      func(ports.GitPublication) error
}

func (p retryPublicationFault) PrepareCommit(ctx context.Context, wt ports.Worktree, c ports.GitCandidate) (ports.GitCandidate, error) {
	if p.beforePrepare != nil {
		if err := p.beforePrepare(wt); err != nil {
			return c, err
		}
	}
	return p.Products.PrepareCommit(ctx, wt, c)
}

func (p retryPublicationFault) PublishRefCAS(ctx context.Context, c ports.GitCandidate) (ports.GitPublication, error) {
	if p.beforeCAS != nil {
		p.beforeCAS(c)
	}
	pub, err := p.Products.PublishRefCAS(ctx, c)
	if err == nil && p.afterCAS != nil {
		err = p.afterCAS(pub)
	}
	return pub, err
}

func TestRetryHostGitCASPreservesCompetingRef(t *testing.T) {
	r := newReviewRegression(t, nil, nil, retryOptIn)
	git := fixtureGit(t, r.localFixture)
	var foreign string
	r.engine.Products = retryPublicationFault{Products: r.engine.Products, beforeCAS: func(c ports.GitCandidate) {
		tree := string(git(r.repo.Root, "rev-parse", string(c.Expected)+"^{tree}"))
		foreign = string(git(r.repo.Root, "commit-tree", tree, "-p", string(c.Expected), "-m", "concurrent commit"))
		git(r.repo.Root, "update-ref", c.Ref, foreign, string(c.Expected))
	}}
	row := r.run(t, "blocked", ports.ErrHostGitConflict)
	if foreign == "" || string(git(r.repo.Root, "rev-parse", row.Worktree.Ref)) != foreign || row.HostGit == nil ||
		row.HostGit.Reason == nil || *row.HostGit.Reason != ports.ErrHostGitConflict {
		t.Fatalf("conflicting update was overwritten or lost: %+v", row.HostGit)
	}
}

func retrySQL(t *testing.T, r *reviewRegression, query string, args ...any) {
	t.Helper()
	db := openSQLite(t, r.path)
	defer db.Close()
	result, err := db.ExecContext(r.ctx, query, args...)
	must(t, err)
	count, err := result.RowsAffected()
	must(t, err)
	if count != 1 {
		t.Fatalf("fixture affected %d rows", count)
	}
}

func TestRetryHostGitFencesStopAndOwnerLoss(t *testing.T) {
	for _, name := range []string{"stop", "owner"} {
		t.Run(name, func(t *testing.T) {
			r := newReviewRegression(t, nil, nil, retryOptIn)
			r.engine.Products = retryPublicationFault{Products: r.engine.Products, beforePrepare: func(ports.Worktree) error {
				if name == "stop" {
					_, err := r.store.RequestStop(r.ctx, ports.StopRequest{TaskID: taskOne, ExpectedRun: &r.prep.RunID})
					must(t, err)
				} else {
					retrySQL(t, r, "UPDATE runs SET pid_identity=? WHERE id=?", "different-owner", r.prep.RunID)
				}
				return nil
			}, beforeCAS: func(ports.GitCandidate) { t.Fatal("lost owner crossed ref fence") }}
			err := r.engine.Execute(r.ctx, r.prep)
			if name == "owner" {
				requireCode(t, err, ports.ErrBindingChanged)
			} else {
				must(t, err) // STOP fenced the ref and settled the original run.
			}
			row, err := r.store.Task(r.ctx, taskOne)
			must(t, err)
			head := fixtureGit(t, r.localFixture)(r.repo.Root, "rev-parse", row.Worktree.Ref)
			if string(head) != string(row.Spec.Base) || row.Summary.State == "completed" {
				t.Fatalf("publication escaped the fence: %s / %+v", head, row.Summary)
			}
		})
	}
}

func TestRetryHostGitResumesOnlyVerifiedProduct(t *testing.T) {
	r := newReviewRegression(t, nil, nil, retryOptIn)
	baseProducts := r.engine.Products
	git := fixtureGit(t, r.localFixture)
	wt := r.prep.Worktree
	path := filepath.Join(wt.Path, "app.py")
	r.engine.Products = retryPublicationFault{Products: baseProducts, beforePrepare: func(ports.Worktree) error {
		return os.WriteFile(path, []byte("drift after checks"), 0600)
	}}
	requireCode(t, r.engine.Execute(r.ctx, r.prep), ports.ErrProductChanged)
	if string(git(r.repo.Root, "rev-parse", wt.Ref)) != string(wt.Base) {
		t.Fatal("prepared a commit for drifted product")
	}
	must(t, os.WriteFile(path, []byte("# turn 1"), 0600))
	retryPrepareKind(t, r, ports.RunHostGit)
	r.engine.Products = retryPublicationFault{Products: baseProducts, beforePrepare: func(ports.Worktree) error {
		return contract.Error(ports.ErrHostGitFailed, nil)
	}}
	requireCode(t, r.engine.Execute(r.ctx, r.prep), ports.ErrHostGitFailed)
	if string(git(r.repo.Root, "rev-parse", wt.Ref)) != string(wt.Base) {
		t.Fatal("failed preparation moved the ref")
	}
	retryPrepareKind(t, r, ports.RunHostGit)
	r.engine.Products = baseProducts
	row := r.run(t, "completed", "")
	doc := decode[map[string]json.RawMessage](t, row.Product.Document)
	data := decode[map[string]any](t, doc["host_finalization"])
	history, _, err := r.store.VerificationSnapshot(r.ctx, r.prep.Task, true)
	must(t, err)
	if msg := string(git(wt.Task.Repository.Root, "show", "-s", "--format=%B", "HEAD")); !strings.Contains(msg, "Verified run: "+string(runOne)+"\n") {
		t.Fatalf("landing lost original verification run: %q", msg)
	}
	if got := prSnapshot(t, r, string(row.HostGit.Candidate.Commit)); !got.Accepted || got.Comparison != "aligned" || got.PublicationRun != r.prep.RunID {
		t.Fatalf("host retry: %+v", got)
	}
	if data["verified_run_id"] != string(runOne) || r.workerCalls != 1 || len(history) != 1 {
		t.Fatalf("resume reverified product or lost provenance: workers=%d checks=%v %s", r.workerCalls, history, row.Product.Document)
	}
}

func TestRetryHostGitLandsAfterCheckoutConflict(t *testing.T) {
	requireGitIntegration(t)
	r := newReviewRegression(t, nil, nil, retryOptIn)
	git := fixtureGit(t, r.localFixture)
	git(r.repo.Root, "branch", "-M", "main")
	path := filepath.Join(r.repo.Root, "app.py")
	must(t, os.WriteFile(path, []byte("local edit"), 0600))
	row := r.run(t, "blocked", ports.ErrHostGitConflict)
	c := row.HostGit.Candidate
	if row.HostGit.Conflict == nil {
		t.Fatal("original conflict evidence missing")
	}
	if string(git(r.repo.Root, "rev-parse", c.Ref)) != string(c.Commit) || string(git(r.repo.Root, "rev-parse", "main")) != string(c.Expected) {
		t.Fatal("missing task witness or premature primary branch update")
	}
	git(r.repo.Root, "restore", "--", "app.py")
	retryPrepareKind(t, r, ports.RunHostGit)
	pending, err := r.store.Task(r.ctx, taskOne)
	must(t, err)
	if pending.HostGit == nil || pending.HostGit.Conflict != nil {
		t.Fatalf("retry retained stale conflict evidence: %+v", pending.HostGit)
	}
	row = r.run(t, "completed", "")
	if row.HostGit.Candidate.Commit != c.Commit || string(git(r.repo.Root, "rev-parse", "main")) != string(c.Commit) ||
		len(git(r.repo.Root, "status", "--porcelain=v1")) != 0 || r.workerCalls != 1 {
		t.Fatal("host retry failed to land the witnessed candidate")
	}
}

func TestRetryHostGitRejectsMismatchedCheckOnRecovery(t *testing.T) {
	r := newReviewRegression(t, nil, nil, retryOptIn)
	baseProducts := r.engine.Products
	r.engine.Products = retryPublicationFault{Products: baseProducts, beforePrepare: func(ports.Worktree) error {
		return contract.Error(ports.ErrHostGitFailed, nil)
	}}
	requireCode(t, r.engine.Execute(r.ctx, r.prep), ports.ErrHostGitFailed)
	retrySQL(t, r, "UPDATE checks SET product_id=? WHERE task_id=?", "product-"+strings.Repeat("1", 64), taskOne)
	retryPrepareKind(t, r, ports.RunHostGit)
	r.engine.Products = retryPublicationFault{Products: baseProducts, beforeCAS: func(ports.GitCandidate) {
		t.Fatal("published after receipt tampering")
	}}
	requireCode(t, r.engine.Execute(r.ctx, r.prep), ports.ErrChecksRequired)
	head := fixtureGit(t, r.localFixture)(r.repo.Root, "rev-parse", r.prep.Worktree.Ref)
	if string(head) != string(r.prep.Frozen.Base) || r.workerCalls != 1 {
		t.Fatalf("invalid receipt moved the branch or triggered a worker: %s / %d", head, r.workerCalls)
	}
}

func TestRetryHostGitRecoversLostSettlementWithoutNewEffects(t *testing.T) {
	r := newReviewRegression(t, nil, nil, retryOptIn)
	git := fixtureGit(t, r.localFixture)
	p := &retryPublicationProducts{Products: r.engine.Products}
	lost := errors.New("synthetic loss after ref update")
	r.engine.Products = retryPublicationFault{Products: p, afterCAS: func(pub ports.GitPublication) error {
		if pub.State != ports.EffectApplied || pub.RefHead == nil {
			t.Fatalf("effect did not precede crash: %+v", pub)
		}
		return lost
	}}
	requireCode(t, r.engine.Execute(r.ctx, r.prep), ports.ErrStateCorrupt)
	pending, err := r.store.Task(r.ctx, taskOne)
	must(t, err)
	if pending.HostGit == nil || pending.HostGit.Candidate.Commit == "" || pending.HostGit.State != ports.EffectUnknown ||
		string(git(r.repo.Root, "rev-parse", pending.Worktree.Ref)) != string(pending.HostGit.Candidate.Commit) {
		t.Fatalf("unsettled ref update lost its candidate: %+v", pending.HostGit)
	}
	retryPrepareKind(t, r, ports.RunHostGit)
	r.engine.Products = p
	row := r.run(t, "completed", "")
	events, err := r.store.Events(r.ctx, taskOne, nil, 200)
	must(t, err)
	completions := 0
	for _, e := range events {
		if e.Kind == "host_git_finalization" && decode[map[string]any](t, e.Detail)["state"] == "completed" {
			completions++
		}
	}
	if row.HostGit == nil || row.HostGit.Candidate.Commit != pending.HostGit.Candidate.Commit ||
		row.Product.ID != pending.Product.ID || row.Acceptance != nil || completions != 1 ||
		r.workerCalls != 1 || p.prepares != 1 || p.publishes != 1 || p.reconciles != 1 {
		t.Fatalf("recovery repeated effects: publication=%+v worker=%d operations=%+v", row.HostGit, r.workerCalls, p)
	}
}

func TestRetryHostGitCleanupUncertaintyFencesPublication(t *testing.T) {
	r := newReviewRegression(t, nil, nil, retryOptIn)
	worker := r.onWorker
	r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
		must(t, req.Hooks.Exec.Started(ports.ProcessGroup{Leader: ports.ProcessIdentity{PID: 123456, Birth: "synthetic"}, PGID: 123456}))
		return worker(req)
	}
	r.onCheck = func(ports.ExecRequest) int { t.Fatal("unresolved child reached checks"); return 0 }
	requireCode(t, r.engine.Execute(r.ctx, r.prep), ports.ErrCleanupBlocked)
	row, err := r.store.Task(r.ctx, taskOne)
	must(t, err)
	run, err := r.store.Run(r.ctx, r.prep.RunID)
	must(t, err)
	head := fixtureGit(t, r.localFixture)(r.repo.Root, "rev-parse", row.Worktree.Ref)
	if row.HostGit != nil || row.Product != nil || run.Child == nil || string(head) != string(row.Spec.Base) {
		t.Fatalf("unverified child lost the publication fence: head=%s, row=%+v, run=%+v", head, row, run)
	}
}

func TestRetryHostGitWorkerBlockResumesNormally(t *testing.T) {
	r := newReviewRegression(t, nil, nil, retryOptIn)
	r.onWorker = func(ports.WorkerRequest) ports.WorkerResult {
		status := ports.WorkerCompleted
		if r.workerCalls == 1 {
			status = ports.WorkerBlocked
		}
		return ports.WorkerResult{Reported: true, Status: status}
	}
	blocked := r.run(t, "blocked", "WORKER_BLOCKED")
	if blocked.HostGit != nil {
		t.Fatalf("worker blocker created a publication: %+v", blocked.HostGit)
	}
	retryPrepareKind(t, r, ports.RunResume)
	done := r.run(t, "completed", "")
	if r.workerCalls != 2 || done.HostGit == nil || done.HostGit.State != ports.EffectApplied || done.HostGit.Candidate.Commit != done.Spec.Base {
		t.Fatalf("resume did not run the worker or created a no-op commit: %d, %+v", r.workerCalls, done.HostGit)
	}
}

func TestRetryHostGitWorkspaceWritesAndRetainsEvidence(t *testing.T) {
	r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "codex"}}, nil, retryOptIn, retryManualCriterion)
	git := fixtureGit(t, r.localFixture)
	wt := r.prep.Worktree
	gitdir := string(git(wt.Path, "rev-parse", "--absolute-git-dir"))
	index := filepath.Join(gitdir, "index")
	before, err := os.ReadFile(index)
	must(t, err)
	info, err := os.Stat(gitdir)
	must(t, err)
	mode := info.Mode().Perm()
	t.Cleanup(func() { _ = os.Chmod(gitdir, mode) })
	blob := []byte{0, 1, 0xff}
	r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
		if req.Sandbox.Mode != ports.SandboxWorkspaceWrite || !strings.Contains(req.Prompt, "The ATO host manages Git metadata") {
			t.Fatalf("host Git changed sandbox or omitted the delivery boundary: %s", req.Prompt)
		}
		must(t, os.Chmod(gitdir, 0500))
		must(t, os.WriteFile(filepath.Join(req.Worktree, "new.bin"), blob, 0755))
		must(t, os.Symlink("new.bin", filepath.Join(req.Worktree, "link")))
		must(t, os.Remove(filepath.Join(req.Worktree, "README.md")))
		must(t, os.WriteFile(filepath.Join(req.Worktree, ".gitignore"), []byte("node_modules/\n.env.synthetic\n"), 0600))
		must(t, os.Mkdir(filepath.Join(req.Worktree, "node_modules"), 0700))
		must(t, os.WriteFile(filepath.Join(req.Worktree, "node_modules", "fixture"), []byte("outside product"), 0600))
		must(t, os.WriteFile(filepath.Join(req.Worktree, ".env.synthetic"), []byte("ignored"), 0600))
		runtime := filepath.Join(req.Worktree, ".codex", "tasks")
		must(t, os.MkdirAll(runtime, 0700))
		must(t, os.WriteFile(filepath.Join(runtime, "fixture"), []byte("private runtime"), 0600))
		return ports.WorkerResult{Reported: true, Status: ports.WorkerCompleted, Summary: "Updated src/example.go and added startup instructions."}
	}
	r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
		if string(git(req.Worktree, "rev-parse", "HEAD")) != string(wt.Base) {
			t.Fatal("review ran after publication")
		}
		info, err := os.Stat(gitdir)
		must(t, err)
		if info.Mode().Perm() != 0500 {
			t.Fatal("review requires writing Git metadata")
		}
		return regressionVerdict("approve")
	}
	baseProducts := r.engine.Products
	r.engine.Products = retryPublicationFault{Products: baseProducts, beforePrepare: func(ports.Worktree) error {
		return os.Chmod(gitdir, mode)
	}}
	published := r.run(t, "completed", "")
	run, err := r.store.Run(r.ctx, published.Product.Run.RunID)
	must(t, err)
	var stage struct {
		Result *ports.ExecutionResult `json:"execution_result"`
	}
	must(t, json.Unmarshal(run.Stage, &stage))
	if stage.Result == nil || stage.Result.Summary != "Updated src/example.go and added startup instructions." || stage.Result.ProductID != published.Product.ID {
		t.Fatalf("publication lost result: %s", run.Stage)
	}
	commit := string(published.HostGit.Candidate.Commit)
	if string(git(r.repo.Root, "rev-parse", wt.Ref)) != commit || string(git(r.repo.Root, "rev-parse", commit+"^")) != string(wt.Base) ||
		string(git(r.repo.Root, "rev-parse", "HEAD")) != commit || !bytes.Equal(git(r.repo.Root, "show", commit+":new.bin"), blob) ||
		published.Acceptance != nil || published.Product.ID != published.HostGit.Candidate.Product.ID {
		t.Fatalf("published the wrong product: %+v", published.HostGit)
	}
	tree := string(git(r.repo.Root, "ls-tree", "-r", commit))
	for _, token := range []string{"100755 blob", "120000 blob"} {
		if !strings.Contains(tree, token) {
			t.Fatalf("missing %s from tree %s", token, tree)
		}
	}
	for _, token := range []string{"README.md", "node_modules/", ".codex/tasks/", ".env.synthetic"} {
		if strings.Contains(tree, token) {
			t.Fatalf("published excluded %s", token)
		}
	}
	after, err := os.ReadFile(index)
	must(t, err)
	if !bytes.Equal(before, after) {
		t.Fatal("publication rewrote the checkout index")
	}
	_, evidence, err := r.store.VerificationSnapshot(r.ctx, r.prep.Task, false)
	must(t, err)
	if got := prSnapshot(t, r, commit); got.Accepted || got.Comparison != "incomparable" || got.Verdict != "approve" || len(got.Checks) != 1 || got.Checks[0].State != "passed" {
		t.Fatalf("pending manual: %+v", got)
	}
	if got := prSnapshot(t, r, strings.Repeat("f", 40)); got.Accepted || got.Comparison != "incomparable" {
		t.Fatalf("manual pending on another head: %+v", got)
	}
	if len(evidence) != 2 || evidence[0].State != "passed" || evidence[1].State != "pending" {
		t.Fatalf("review granted human acceptance: %+v", evidence)
	}
	review, _, err := r.store.StatusReviews(r.ctx, published, &r.prep.RunID)
	must(t, err)
	if decode[map[string]any](t, review)["current"] != true {
		t.Fatalf("publication lost review evidence: %s", review)
	}
	r.app.Products, r.app.Worktrees, r.app.Locks = baseProducts, r.engine.Worktrees, r.engine.Locks
	req := ports.AcceptRequest{Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: taskOne}}}
	accepted, err := r.app.Accept(r.ctx, auth.LocalCaller(), req)
	must(t, err)
	if got := prSnapshot(t, r, commit); !got.Accepted || got.Comparison != "aligned" {
		t.Fatalf("bound decision: %+v", got)
	}
	if got := prSnapshot(t, r, strings.Repeat("f", 40)); !got.Accepted || got.Comparison != "diverged" {
		t.Fatalf("accepted on different commit: %+v", got)
	}

	_, err = r.app.Cleanup(r.ctx, auth.LocalCaller(), ports.CleanupRequest{TaskID: taskOne, Confirm: true})
	must(t, err)
	cleaned, err := r.store.Task(r.ctx, taskOne)
	must(t, err)
	if got := prSnapshot(t, r, commit); !got.Accepted || got.Comparison != "aligned" {
		t.Fatalf("cleaned: %+v", got)
	}
	if cleaned.Product.RetainedCommit == nil || string(*cleaned.Product.RetainedCommit) != commit || cleaned.Acceptance == nil ||
		!bytes.Equal(cleaned.Acceptance.Detail, accepted.Detail) || cleaned.WorktreeState != "removed" {
		t.Fatalf("cleanup lost commit or acceptance: %+v", cleaned)
	}
}

func TestRetryHostGitUncertainCandidateDoesNotReissueCAS(t *testing.T) {
	r := newReviewRegression(t, nil, nil, retryOptIn)
	wt := r.prep.Worktree
	file := filepath.Join(wt.Path, "app.py")
	git := fixtureGit(t, r.localFixture)
	products := &retryPublicationProducts{Products: r.engine.Products}
	r.engine.Products = retryPublicationFault{Products: products, beforeCAS: func(ports.GitCandidate) {
		must(t, os.WriteFile(file, []byte("drift after candidate saved"), 0600))
	}}
	requireCode(t, r.engine.Execute(r.ctx, r.prep), ports.ErrProductChanged)
	pending, err := r.store.Task(r.ctx, taskOne)
	must(t, err)
	if pending.HostGit == nil || pending.HostGit.State != ports.EffectUnknown || pending.HostGit.Candidate.Commit == "" ||
		string(git(r.repo.Root, "rev-parse", wt.Ref)) != string(wt.Base) {
		t.Fatalf("expected durable candidate and original ref: %+v", pending.HostGit)
	}
	must(t, os.WriteFile(file, []byte("# turn 1"), 0600))
	retryPrepareKind(t, r, ports.RunHostGit)
	r.engine.Products = products
	requireCode(t, r.engine.Execute(r.ctx, r.prep), ports.ErrRequestUnresolved)
	final, err := r.store.Task(r.ctx, taskOne)
	must(t, err)
	if string(git(r.repo.Root, "rev-parse", wt.Ref)) != string(wt.Base) || final.HostGit.Candidate.Commit != pending.HostGit.Candidate.Commit ||
		products.prepares != 1 || products.publishes != 1 || products.reconciles != 1 || r.workerCalls != 1 {
		t.Fatalf("recovery issued a new effect: %+v / %+v", final.HostGit, products)
	}
}

func TestReviewBlockedResumePublishesOldDiff(t *testing.T) {
	t.Run("no edits", func(t *testing.T) { testBlockedResumeKeepsOldDiff(t, false) })
	t.Run("submodule checkout only", func(t *testing.T) { testBlockedResumeKeepsOldDiff(t, true) })
}

func testBlockedResumeKeepsOldDiff(t *testing.T, moveSubmodule bool) {
	t.Helper()
	r := newReviewRegression(t, nil, nil, retryOptIn)
	git := fixtureGit(t, r.localFixture)
	base := string(git(r.repo.Root, "rev-parse", "HEAD"))
	wt := *r.prep.Worktree
	var second string
	var before ports.ProductID
	r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
		w := ports.WorkerResult{Reported: true, Status: ports.WorkerBlocked, ExitCode: new(0), NextStep: "Missing interface, do not ship."}
		module := filepath.Join(req.Worktree, "module")
		if r.workerCalls == 1 {
			must(t, os.WriteFile(filepath.Join(req.Worktree, "app.py"), []byte("# partial work from run one"), 0600))
			if moveSubmodule {
				git(req.Worktree, "init", "--object-format=sha1", module)
				git(module, "commit", "--allow-empty", "-m", "first submodule commit")
				first := string(git(module, "rev-parse", "HEAD"))
				git(module, "commit", "--allow-empty", "-m", "second submodule commit")
				second = string(git(module, "rev-parse", "HEAD"))
				git(module, "checkout", "--detach", first)
				git(req.Worktree, "add", "--", "module")
			}
			product, err := r.engine.Products.Snapshot(r.ctx, wt)
			must(t, err)
			before = product.ID
		} else {
			if moveSubmodule {
				git(module, "checkout", "--detach", second)
				if got := string(git(module, "rev-parse", "HEAD")); got != second {
					t.Fatalf("submodule checkout did not move: %s", got)
				}
			}
			product, err := r.engine.Products.Snapshot(r.ctx, wt)
			must(t, err)
			if product.ID != before {
				t.Fatalf("resume changed publication identity: %s to %s", before, product.ID)
			}
			w.AcceptanceSuggestions = []string{"fixture"}
		}
		return w
	}
	r.run(t, "blocked", "WORKER_BLOCKED")
	key := ports.RequestKey("before-resume")
	_, err := r.app.InputAdd(r.ctx, auth.LocalCaller(), ports.InputAddRequest{Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: taskOne}, Key: &key}, Text: "The earlier implementation is incomplete. Replace the partial work."})
	must(t, err)
	retryPrepareKind(t, r, ports.RunResume)
	must(t, r.engine.Execute(r.ctx, r.prep))
	row, err := r.store.Task(r.ctx, taskOne)
	must(t, err)
	head := string(git(r.repo.Root, "rev-parse", "HEAD"))
	taskHead := string(git(r.repo.Root, "rev-parse", wt.Ref))
	if head != base || taskHead != base || row.Summary.State != "blocked" || row.Summary.Blocker == nil ||
		*row.Summary.Blocker != "WORKER_BLOCKED" || r.workerCalls != 2 || row.HostGit != nil {
		t.Fatalf("resume published or adopted the old product: state=%s head=%s task_head=%s base=%s content=%q worker_calls=%d host_git=%+v",
			row.Summary.State, head, taskHead, base, git(r.repo.Root, "show", "HEAD:app.py"), r.workerCalls, row.HostGit)
	}
}
