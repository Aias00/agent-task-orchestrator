package integrationtests

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/verification"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/platform"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/provider"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

func TestRetryReviewPackageFallback(t *testing.T) {
	for _, name := range []string{"inline-budget", "direct-files"} {
		t.Run(name, func(t *testing.T) {
			r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "codex"}}, nil)
			git := fixtureGit(t, r.localFixture)
			r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
				write := func(name string, content []byte) {
					t.Helper()
					must(t, os.WriteFile(filepath.Join(req.Worktree, name), content, 0600))
				}
				if name == "inline-budget" {
					write("large.txt", bytes.Repeat([]byte("X"), 160<<10))
					must(t, os.Symlink(filepath.Join(r.root, "outside"), filepath.Join(req.Worktree, "external")))
				} else {
					large := bytes.Repeat([]byte("X"), (1<<20)+1)
					write("large-tracked.txt", large)
					write("app.py", []byte("original fixture\n"))
					git(req.Worktree, "add", "large-tracked.txt", "app.py")
					git(req.Worktree, "commit", "-m", "fixture intermediate commit")
					git(req.Worktree, "update-index", "--assume-unchanged", "large-tracked.txt")
					git(req.Worktree, "update-index", "--assume-unchanged", "app.py")
					write("large-untracked.txt", large)
					write("app.py", []byte("normal tracked edit\n"))
					write("new.txt", []byte("normal untracked edit\n"))
				}
				return ports.WorkerResult{Reported: true, Status: ports.WorkerCompleted}
			}
			reviews := 0
			r.onReview = func(req ports.ReviewRequest) ports.ReviewResult {
				reviews++
				want := []string{"patch_exceeds_inline_budget", `"large.txt"`, `"external"`, `"symlink"`, "Inspect links without following external targets", "git ls-files --others --exclude-standard"}
				reject := []string{"\n\nCumulative patch\n", r.root}
				if name == "direct-files" {
					want = []string{"large-tracked.txt", "large-untracked.txt", "file_exceeds_collection_limit", "+normal tracked edit", "+normal untracked edit"}
					reject = []string{"patch_exceeds_collection_limit", r.root}
				}
				for _, token := range want {
					if !strings.Contains(req.Prompt, token) {
						t.Fatalf("missing %q in package: %s", token, req.Prompt)
					}
				}
				for _, token := range reject {
					if strings.Contains(req.Prompt, token) {
						t.Fatalf("unexpected inline data %q", token)
					}
				}
				return regressionVerdict("approve")
			}
			r.run(t, "completed", "")
			if reviews != 1 {
				t.Fatalf("reviews=%d", reviews)
			}
		})
	}
}

func retryManualCriterion(c map[string]any) {
	criteria := c["acceptance"].([]map[string]any)
	c["acceptance"] = append(criteria, map[string]any{"id": "ubuntu", "kind": "manual", "description": "Supply Ubuntu result"})
}

func TestRetryStatusEvidenceUsesPersistedSnapshotAndAcceptanceFencesDrift(t *testing.T) {
	r := newReviewRegression(t, nil, nil, retryManualCriterion)
	r.app.Products, r.app.Worktrees, r.app.Locks = r.engine.Products, r.engine.Worktrees, r.engine.Locks
	status := func() ports.StatusView {
		view, err := r.queries.Status(r.ctx, auth.LocalCaller(), ports.StatusRequest{Target: ports.TaskTarget{TaskID: taskOne}, CheckHistory: true})
		must(t, err)
		return view
	}
	worker := r.onWorker
	r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
		rows := status().Criteria
		if len(rows) != 2 || rows[0].State != "pending" || rows[1].State != "pending" {
			t.Fatalf("unrun criteria have evidence: %+v", rows)
		}
		result := worker(req)
		result.Summary = "All platforms passed"
		return result
	}
	first := r.run(t, "completed", "")
	before := status()
	if len(before.Criteria) != 2 || before.Criteria[0].State != "passed" || before.Criteria[1].State != "pending" {
		t.Fatalf("worker claim became manual evidence: %+v", before.Criteria)
	}
	check := before.Criteria[0].Source
	if check == nil || check.Binding.ProductID == nil || *check.Binding.ProductID != first.Product.ID || check.Binding.Base == nil ||
		*check.Binding.Base != first.Spec.Base || check.Binding.RunID == nil || *check.Binding.RunID != runOne || *check.Binding.Attempt != 1 {
		t.Fatalf("wrong host evidence: %+v", check)
	}
	req := ports.AcceptRequest{Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: taskOne}}}
	_, err := r.app.Accept(r.ctx, auth.LocalCaller(), req)
	must(t, err)
	if got := status().Criteria[1]; got.State != "passed" || got.Source == nil || got.Source.Source != ports.ProofHuman {
		t.Fatalf("human receipt did not apply: %+v", got)
	}
	must(t, os.WriteFile(filepath.Join(first.Worktree.Path, "unrelated.txt"), []byte("drift"), 0600))
	observed := status()
	if observed.Criteria[0].State != "passed" || observed.Criteria[1].State != "passed" {
		t.Fatalf("persisted status unexpectedly performed a worktree observation: %+v", observed.Criteria)
	}
	_, err = r.app.Accept(r.ctx, auth.LocalCaller(), req)
	requireCode(t, err, ports.ErrProductChanged)
	r.prep.ChecksOnly = true
	r.prepareRecheck(t)
	r.run(t, "completed", "")
	refreshed := status()
	if refreshed.Criteria[0].State != "passed" || refreshed.Criteria[1].State != "pending" ||
		*refreshed.Criteria[0].Source.Binding.RunID != r.prep.RunID || r.workerCalls != 1 {
		t.Fatalf("recheck failed to rebind command evidence: %+v", refreshed.Criteria)
	}
}

func TestRetryLegacyReadKeepsUnboundRowsHistorical(t *testing.T) {
	r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "codex"}}, nil)
	initial := r.run(t, "completed", "")
	retrySQL(t, r, "UPDATE checks SET product_id=NULL,base_commit=NULL WHERE task_id=?", taskOne)
	retrySQL(t, r, `UPDATE reviews SET product_id=NULL,reviewer_sha256=NULL,verdict_json=json_remove(verdict_json,'$.assessments') WHERE task_id=?`, taskOne)
	checks, criteria, err := r.store.VerificationSnapshot(r.ctx, r.prep.Task, true)
	must(t, err)
	if len(checks) != 1 || checks[0].State != "passed" || len(criteria) != 1 || criteria[0].State != "pending" ||
		*criteria[0].Reason != "unbound_receipt" || criteria[0].Source.ReceiptID != checks[0].Proof.ReceiptID {
		t.Fatalf("historical rows granted current evidence: %+v / %+v", checks, criteria)
	}
	review, _, err := r.store.StatusReviews(r.ctx, initial, &r.prep.RunID)
	must(t, err)
	history, err := r.store.ReadReviews(r.ctx, taskOne, ports.ReviewsRequest{Section: pointer(ports.ReviewLegacy)})
	must(t, err)
	if decode[map[string]any](t, review)["current"] != false || len(history.Items) != 1 {
		t.Fatalf("legacy verdict absent or current: %s %+v", review, history)
	}
	row := decode[map[string]any](t, history.Items[0])
	if _, gotAssessments := row["assessments"]; row["verdict"] != "approve" || gotAssessments {
		t.Fatalf("legacy verdict gained assessments: %+v", row)
	}
	r.prep.ChecksOnly = true
	r.prepareRecheck(t)
	r.run(t, "blocked", "REVIEW_REQUIRED")
	r.prep.ChecksOnly = false
	r.prepareRecheck(t)
	r.run(t, "completed", "")
}

func TestRetryCumulativePackageThroughCodexAdapter(t *testing.T) {
	r := newReviewRegression(t, map[string]any{"agent": map[string]any{"kind": "codex"}, "max_review_rounds": 2},
		map[string]any{"protected_paths": []string{"README.md"}}, retryManualCriterion)
	const secret = "synthetic-private-review-token"
	pkgs := r.engine.Packages.(verification.Packages)
	pkgs.ProtectedValues = []string{secret}
	r.engine.Packages = pkgs
	git := fixtureGit(t, r.localFixture)
	write := func(root, name, text string) {
		t.Helper()
		must(t, os.WriteFile(filepath.Join(root, name), []byte(text), 0600))
	}
	r.onWorker = func(req ports.WorkerRequest) ports.WorkerResult {
		if r.workerCalls == 1 {
			write(req.Worktree, "app.py", "first uncommitted edit\n")
			write(req.Worktree, "from-first.txt", "first addition\n")
		} else {
			_, criteria, err := r.store.VerificationSnapshot(r.ctx, r.prep.Task, false)
			must(t, err)
			if criteria[0].Reason == nil || *criteria[0].Reason != "superseded_check" {
				t.Fatalf("prior check claimed the next attempt: %+v", criteria)
			}
			git(req.Worktree, "add", ".")
			git(req.Worktree, "commit", "-m", "first worker repair")
			git(req.Worktree, "update-index", "--assume-unchanged", "app.py")
			write(req.Worktree, "app.py", "second uncommitted edit\n")
			write(req.Worktree, "new-file.txt", "new untracked file\n")
			write(req.Worktree, "binary.dat", "a\x00b")
			write(req.Worktree, "sensitive.txt", secret)
		}
		return ports.WorkerResult{Reported: true, Status: ports.WorkerCompleted}
	}
	reviewCalls := 0
	executable := filepath.Join(r.root, "synthetic-codex")
	must(t, os.WriteFile(executable, nil, 0700))
	r.engine.Reviewers[ports.ProviderCodex] = provider.Adapter{Config: provider.Config{
		Executables: map[ports.ProviderKind]string{ports.ProviderCodex: executable}, Env: []string{},
	}, Exec: fixtureExec(func(ctx context.Context, req ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
		reviewCalls++
		i := slices.Index(req.Argv, "--sandbox")
		s := slices.Index(req.Argv, "--output-schema")
		o := slices.Index(req.Argv, "-o")
		if min(i, s, o) < 0 || req.Argv[i+1] != "read-only" || req.Role != ports.ProcessReviewer {
			t.Fatalf("invalid reviewer command: %q", req.Argv)
		}
		schema, err := os.ReadFile(req.Argv[s+1])
		must(t, err)
		judgment := decode[struct{ Required []string }](t, schema)
		if !slices.Contains(judgment.Required, "assessments") {
			t.Fatalf("reviewer schema lacks two assessments: %s", schema)
		}
		product, err := r.engine.Products.Snapshot(ctx, *r.prep.Worktree)
		must(t, err)
		prompt := string(req.Stdin)
		for _, token := range []string{"+first addition", string(r.prep.Frozen.Base), string(product.ID), "README.md", "Supply Ubuntu result", "host_check", "temporary files only"} {
			if !strings.Contains(prompt, token) {
				t.Fatalf("round %d prompt lacks %s", reviewCalls, token)
			}
		}
		v := map[string]any{"verdict": "approve", "summary": "reviewed", "checked_items": []string{}, "residual_risks": []string{}, "findings": []any{},
			"assessments": map[string]any{"requirements": map[string]string{"conclusion": "needs_evidence", "summary": "Ubuntu result missing"},
				"code_quality": map[string]string{"conclusion": "pass", "summary": "Quality checked"}, "missing_evidence": []string{"ubuntu: run checks"}}}
		if reviewCalls == 1 {
			v["checked_items"] = []string{"criterion fixture\nrule correct branch\noriginal case fail | empty | app.py#handle | failed\nvariant case pass | missing | CLI | passed", "criterion ubuntu\nrule verify platform\noriginal case unverified | platform | CLI | pending\nvariant case unverified | platform | API | pending"}
			v["verdict"] = "request_changes"
			v["findings"] = []map[string]string{{"id": "F1", "severity": "blocker", "file": "app.py", "lines": "L1", "category": "correctness",
				"title": "Fix bug", "evidence": "incorrect branch", "required_fix": "item empty | app.py#handle | change the condition" + fixtureCases}}
		} else {
			v["checked_items"] = []string{"recheck F1 resolved\nrule 1 pass | empty | app.py#handle | passed\noriginal empty | passed\nvariant absent | passed"}
			for _, token := range []string{"+second uncommitted edit", "-# fixture baseline", "+new untracked file", "binary.dat", "patch_contains_redactions", "Fix bug"} {
				if !strings.Contains(prompt, token) {
					t.Fatalf("cumulative review lacks %s", token)
				}
			}
			if strings.Contains(prompt, secret) || strings.Contains(prompt, "+first uncommitted edit") {
				t.Fatal("cumulative package exposed secret or stale patch")
			}
		}
		doc, err := contract.Encode(v)
		must(t, err)
		must(t, os.WriteFile(req.Argv[o+1], doc, 0600))
		return ports.ProcessResult{Code: platform.OK, ExitCode: pointer(0), Cleanup: ports.ProcessExited}, nil
	})}
	row := r.run(t, "completed", "")
	if reviewCalls != 2 || r.workerCalls != 2 || string(git(row.Worktree.Path, "ls-files", "-v", "--", "app.py")) != "h app.py" {
		t.Fatal("review altered the worktree index or round count")
	}
	history, err := r.store.ReadReviews(r.ctx, taskOne, ports.ReviewsRequest{Section: pointer(ports.ReviewLegacy)})
	must(t, err)
	if len(history.Items) != 2 {
		t.Fatalf("history=%+v", history)
	}
	last := decode[struct {
		ProductID   ports.ProductID `json:"product_id"`
		Assessments struct {
			MissingEvidence []string `json:"missing_evidence"`
		}
	}](t, history.Items[1])
	raw := decode[map[string]json.RawMessage](t, history.Items[1])
	assessments := decode[map[string]json.RawMessage](t, raw["assessments"])
	if last.ProductID != row.Product.ID || !bytes.Contains(assessments["requirements"], []byte("needs_evidence")) ||
		!bytes.Contains(assessments["code_quality"], []byte("Quality checked")) || !slices.Equal(last.Assessments.MissingEvidence, []string{"ubuntu: run checks"}) ||
		row.Acceptance != nil {
		t.Fatalf("lost independent review assessments or recorded a human acceptance: %s", history.Items[1])
	}
	view, err := r.queries.Status(r.ctx, auth.LocalCaller(), ports.StatusRequest{Target: ports.TaskTarget{TaskID: taskOne}})
	must(t, err)
	status := presentation.New().Status(view)
	wire, err := contract.Encode(status["review"])
	must(t, err)
	statusReview := decode[map[string]json.RawMessage](t, wire)
	if !bytes.Equal(statusReview["assessments"], raw["assessments"]) {
		t.Fatalf("status and history disagree on the two assessments: %s / %s", wire, raw["assessments"])
	}

	_, criteria, err := r.store.VerificationSnapshot(r.ctx, r.prep.Task, false)
	must(t, err)
	if criteria[1].State != "pending" {
		t.Fatalf("manual criterion gained a verdict: %+v", criteria)
	}
}
