package verification

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

type rowFixture struct {
	ports.TaskRows
	row ports.TaskRecord
}

func (f rowFixture) Task(_ context.Context, id ports.TaskID) (ports.TaskRecord, error) {
	if f.row.Worktree.Task.ID != id {
		return ports.TaskRecord{}, contract.Error(ports.ErrNotFound, nil)
	}
	return f.row, nil
}

type productFixture struct {
	ports.Products
	ids   []ports.ProductID
	reads int
}

func (p *productFixture) Snapshot(_ context.Context, wt ports.Worktree) (ports.Product, error) {
	index := min(p.reads, len(p.ids)-1)
	p.reads++
	return ports.Product{ID: p.ids[index], Base: wt.Base, Branch: wt.Ref}, nil
}

type checkExecFunc func(context.Context, ports.ExecRequest, ports.ExecHooks) (ports.ProcessResult, error)
type checkExec struct {
	ports.Exec
	run checkExecFunc
}

func (e checkExec) Run(ctx context.Context, req ports.ExecRequest, hooks ports.ExecHooks) (ports.ProcessResult, error) {
	return e.run(ctx, req, hooks)
}

type checkTx struct {
	ports.VerificationTx
	opened int
	saved  []ports.CheckSet
}

func (f *checkTx) OpenCheckDispatch(_ context.Context, req ports.CheckRequest) (ports.EventRef, error) {
	f.opened++
	return ports.EventRef{SourceInstance: "fixture", TaskID: req.Binding.Task.ID, RunID: &req.Binding.RunID, ID: 1}, nil
}

func (f *checkTx) SaveChecks(_ context.Context, set ports.CheckSet) error {
	f.saved = append(f.saved, set)
	return nil
}

func verifyFixture(t *testing.T) (ports.RunBinding, ports.Worktree, ports.ProductID) {
	id := ports.TaskID("task-11111111111141118111111111111111")
	work := ports.Worktree{Task: ports.TaskBinding{ID: id}, Path: t.TempDir(), Ref: "refs/heads/fixture",
		Base: ports.GitOID(strings.Repeat("a", 40))}
	run := ports.RunBinding{Task: work.Task, RunID: "run-11111111111141118111111111111111", Owner: "fixture", Attempt: 3}
	return run, work, ports.ProductID("product-" + strings.Repeat("a", 64))
}

func TestHostChecksUsesFrozenArgvAndRecordedAttempt(t *testing.T) {
	run, work, product := verifyFixture(t)
	criteria := []ports.Criterion{
		{ID: "first", Kind: ports.CommandCriterion, Checks: [][]string{{"synthetic", "argument with spaces"}, {"synthetic", "$literal"}, {"skip-after-fail"}}},
		{ID: "manual", Kind: ports.ManualCriterion, Description: "Human judgment"},
		{ID: "second", Kind: ports.CommandCriterion, Checks: [][]string{{"second", "--flag"}}},
	}
	tx := &checkTx{}
	var calls [][]string
	checks := Checks{Tx: tx,
		Tasks:                    rowFixture{row: ports.TaskRecord{Worktree: &work, Spec: ports.FrozenSpec{Contract: ports.WorkerContract{Acceptance: criteria}}}},
		Products:                 &productFixture{ids: []ports.ProductID{product}},
		Env:                      []string{"RPC=synthetic-credential", "ALIAS=synthetic-credential", "PATH=/usr/bin"},
		TransportCredentialNames: []string{"RPC"},
		Exec: checkExec{run: func(_ context.Context, req ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
			if req.Role != ports.ProcessCheck || req.Directory != work.Path || !req.NewSession || !slices.Equal(req.Env, []string{"PATH=/usr/bin"}) {
				t.Fatalf("incorrect host invocation: %+v", req)
			}
			calls = append(calls, req.Argv)
			exit, code := 0, ports.ErrorCode("OK")
			if len(calls) == 2 {
				exit, code = 9, "PROCESS_ERROR"
			}
			return ports.ProcessResult{Code: code, ExitCode: &exit, Cleanup: ports.ProcessExited, Stdout: []byte("synthetic-credential")}, nil
		}}}
	in := ports.CheckRequest{Binding: run, Worktree: work, Criteria: criteria, Snapshot: &product,
		Inputs: ports.InputSnapshot{Digest: contract.SHA256([]byte("[]"))}}
	set, err := checks.RunChecks(context.Background(), in)
	want := [][]string{{"synthetic", "argument with spaces"}, {"synthetic", "$literal"}, {"second", "--flag"}}
	if err != nil || set.Passed || !reflect.DeepEqual(calls, want) || tx.opened != 1 || len(tx.saved) != 1 || len(set.Receipts) != 2 {
		t.Fatalf("unexpected check result: %+v, calls %v, %v", set, calls, err)
	}
	first := set.Receipts[0]
	if first.Diagnostic == nil || first.Diagnostic.CommandIndex != 2 || first.Diagnostic.ExitCode != 9 ||
		first.Proof.Binding.Attempt == nil || *first.Proof.Binding.Attempt != 3 || strings.Contains(first.Excerpt, "synthetic-credential") {
		t.Fatalf("incorrect invocation evidence: %+v", first)
	}
	receipt, err := contract.CheckReceiptDigest(run.Task.ID, first.Criterion, first.State, first.Invocations)
	if err != nil || first.Proof.ReceiptID != string(receipt) {
		t.Fatal("check receipt digest did not use the frozen ordered invocations")
	}
	in.Criteria = []ports.Criterion{{ID: "unauthorized", Kind: ports.CommandCriterion, Checks: [][]string{{"unfrozen"}}}}
	_, err = checks.RunChecks(context.Background(), in)
	if err == nil || len(calls) != 3 {
		t.Fatal("unfrozen argv reached independent host execution")
	}
}

func TestCheckProductDriftCannotCreateApproval(t *testing.T) {
	run, work, product := verifyFixture(t)
	changed := ports.ProductID("product-" + strings.Repeat("b", 64))
	criteria := []ports.Criterion{{ID: "mutated", Kind: ports.CommandCriterion, Checks: [][]string{{"fixture"}}}}
	tx := &checkTx{}
	checks := Checks{Tx: tx, Products: &productFixture{ids: []ports.ProductID{product, changed, product}},
		Env: []string{}, Tasks: rowFixture{row: ports.TaskRecord{Worktree: &work, Spec: ports.FrozenSpec{Contract: ports.WorkerContract{Acceptance: criteria}}}},
		Exec: checkExec{run: func(_ context.Context, _ ports.ExecRequest, _ ports.ExecHooks) (ports.ProcessResult, error) {
			exit := 0
			return ports.ProcessResult{Code: "OK", ExitCode: &exit, Cleanup: ports.ProcessExited}, nil
		}}}
	set, err := checks.RunChecks(context.Background(), ports.CheckRequest{Binding: run, Worktree: work, Criteria: criteria,
		Snapshot: &product, Inputs: ports.InputSnapshot{Digest: contract.SHA256([]byte("[]"))}})
	var api *ports.APIError
	if !errors.As(err, &api) || api.Code != ports.ErrProductChanged || set.Passed || len(tx.saved) != 1 || set.Failure == nil || *set.Failure != ports.ErrProductChanged ||
		len(set.Receipts) != 1 || set.Receipts[0].State != "passed" || set.Receipts[0].Proof.Binding.ProductID != nil ||
		tx.saved[0].Receipts[0].Proof.ReceiptID != set.Receipts[0].Proof.ReceiptID {
		t.Fatalf("product drift was lost: %+v, %v", set, err)
	}
}

type reviewPackageFixture struct {
	ports.ReviewPackages
	calls     int
	mutatedAt int
}

func (p *reviewPackageFixture) PrepareReview(_ context.Context, pkg ports.ReviewPackage) (ports.ReviewRequest, ports.MutationWitness, error) {
	cfg := pkg.Contract.Reviewer
	agent, mode := cfg.Agent, cfg.SessionMode
	if id := pkg.Binding.MemberID; id != nil {
		for _, member := range cfg.Members {
			if member.ID == *id {
				agent, mode = member.Agent, member.SessionMode
			}
		}
	}
	return ports.ReviewRequest{Binding: pkg.Binding, Worktree: pkg.Worktree.Path, Agent: agent, SessionMode: mode, AssessmentsRequired: true,
		Prompt: "synthetic immutable context"}, ports.MutationWitness{Before: contract.SHA256([]byte("tree"))}, nil
}

func (p *reviewPackageFixture) VerifyReadOnly(_ context.Context, _ ports.Worktree, before ports.MutationWitness) (ports.MutationWitness, error) {
	p.calls++
	after := before.Before
	if p.calls == p.mutatedAt {
		after = contract.SHA256([]byte("changed"))
	}
	return ports.MutationWitness{Before: before.Before, After: &after, State: ports.ObservationWitnessed}, nil
}

type materialFixture struct{ ports.TaskMaterialTx }

func (materialFixture) OfferInputs(_ context.Context, _ ports.RunBinding, _ ports.InputSnapshot, _ ports.ProcessRole, _ *string, digest ports.SHA256) (ports.EventRef, error) {
	if !contract.ValidSHA(digest) {
		return ports.EventRef{}, contract.Error(ports.ErrInvalidEvidence, nil)
	}
	return ports.EventRef{}, nil
}

type reviewFunc func(context.Context, ports.ReviewRequest) (ports.ReviewResult, error)

func (f reviewFunc) RunReview(ctx context.Context, req ports.ReviewRequest) (ports.ReviewResult, error) {
	return f(ctx, req)
}

func approved() ports.ReviewResult {
	return ports.ReviewResult{OK: true, Code: "OK", Verdict: &ports.ReviewVerdict{Verdict: "approve", Summary: "synthetic approval",
		Assessments: &ports.ReviewAssessments{Requirements: ports.Assessment{Conclusion: "pass", Summary: "checked requirement"},
			CodeQuality: ports.Assessment{Conclusion: "pass", Summary: "checked quality"}}}}
}

type reviewTx struct {
	ports.VerificationTx
	ports.ProofReader
	group    ports.ReviewGroup
	members  []ports.ReviewReceipt
	starts   []ports.ReviewPhase
	finished *ports.GroupFinish
	saved    int
}

func (r *reviewTx) SaveReview(_ context.Context, _ ports.ReviewReceipt) (ports.ProofRef, error) {
	r.saved++
	return ports.ProofRef{}, nil
}

func (r *reviewTx) BeginReviewGroup(_ context.Context, group ports.ReviewGroup) (ports.ReviewGroup, error) {
	group.ID = 123
	group.State = "running"
	r.group = group
	return group, nil
}

func (r *reviewTx) StartReviewMember(_ context.Context, b ports.ReviewerRequestBinding) error {
	r.starts = append(r.starts, b.Phase)
	return nil
}

func (r *reviewTx) SaveReviewMember(_ context.Context, receipt ports.ReviewReceipt) error {
	r.members = append(r.members, receipt)
	return nil
}

func (r *reviewTx) ReadReviewGroup(_ context.Context, _ ports.TaskID, id *int64) (*ports.ReviewGroup, error) {
	if id == nil {
		return nil, nil
	}
	g := r.group
	g.Members = slices.Clone(r.members)
	return &g, nil
}

func (r *reviewTx) FinishReviewGroup(_ context.Context, finish ports.GroupFinish) (ports.ReviewGroup, error) {
	r.finished = &finish
	if finish.AbortCode != nil {
		return ports.ReviewGroup{State: "incomplete"}, nil
	}
	g := r.group
	g.State, g.Verdict = "completed", approved().Verdict
	return g, nil
}

func TestReadOnlyReviewRejectsMutationEvenWithValidVerdict(t *testing.T) {
	run, work, product := verifyFixture(t)
	cfg := &ports.ReviewerConfig{Agent: ports.AgentSelection{Kind: ports.ProviderCodex}, SessionMode: "fresh_only",
		AllowedKinds: []ports.ProviderKind{ports.ProviderCodex}, MaxRounds: 1, Digest: contract.SHA256([]byte("fixed review"))}
	spec := ports.FrozenSpec{Digest: contract.SHA256([]byte("fixed spec")), Base: work.Base, Reviewer: cfg}
	row := ports.TaskRecord{Worktree: &work, Spec: spec, Reviewer: cfg, Revision: 1}
	input := ports.InputSnapshot{Digest: contract.SHA256([]byte("[]"))}
	tx := &reviewTx{}
	v := Reviews{Tasks: rowFixture{row: row}, Packages: &reviewPackageFixture{mutatedAt: 2},
		Tx: tx, Products: &productFixture{ids: []ports.ProductID{product}}, Materials: materialFixture{}, Env: []string{},
		Adapter: reviewFunc(func(_ context.Context, _ ports.ReviewRequest) (ports.ReviewResult, error) { return approved(), nil })}
	req := ReviewRun{Package: ports.ReviewPackage{Binding: ports.ReviewerRequestBinding{Run: run, Product: product, Round: 1,
		ConfigSHA: cfg.Digest, InputSHA: input.Digest}, Worktree: work, Contract: spec, Inputs: input}, RuntimeDir: t.TempDir()}
	result, err := v.RunReview(context.Background(), req)
	if err != nil || result.OK || result.Code != "MUTATION_VIOLATION" || result.Verdict != nil || tx.saved != 0 {
		t.Fatalf("mutated reviewer returned approval: %+v, %v", result, err)
	}
}

func TestCrossReviewUsesDurableInitialsAndFreshSettlementWitness(t *testing.T) {
	run, work, product := verifyFixture(t)
	doc := []byte(`{"policy":"all","max_review_rounds":3,"checklist":[],"design_docs":[],"cross_review":true,"members":[{"id":"cli","agent":{"kind":"codex"},"allowed_kinds":["codex"],"session_mode":"fresh_only","checklist":[]},{"id":"agy","agent":{"kind":"agy"},"allowed_kinds":["agy"],"session_mode":"fresh_only","checklist":[]}]}`)
	cfg, err := contract.ReadFrozenReviewer(doc, "")
	if err != nil {
		t.Fatal(err)
	}
	spec := ports.FrozenSpec{Digest: contract.SHA256([]byte("fixed cross spec")), Base: work.Base, Reviewer: cfg}
	row := ports.TaskRecord{Worktree: &work, Spec: spec, Reviewer: cfg, Revision: 47}
	input := ports.InputSnapshot{Digest: contract.SHA256([]byte("[]"))}
	tx := &reviewTx{}
	v := Reviews{Tasks: rowFixture{row: row}, Packages: &reviewPackageFixture{},
		Tx: tx, Proofs: tx, Products: &productFixture{ids: []ports.ProductID{product}}, Materials: materialFixture{}, Env: []string{},
		Adapter: reviewFunc(func(_ context.Context, req ports.ReviewRequest) (ports.ReviewResult, error) {
			if req.Binding.Phase == ports.ReviewResponse && (!strings.Contains(req.Prompt, "Frozen initial review receipts") ||
				!strings.Contains(req.Prompt, "synthetic approval") || strings.Contains(req.Prompt, "another response")) {
				t.Fatalf("cross-review context is not the original receipts: %s", req.Prompt)
			}
			result := approved()
			if req.Binding.Phase == ports.ReviewResponse {
				result.Verdict.Summary = "another response"
			}
			return result, nil
		})}
	req := ReviewRun{Package: ports.ReviewPackage{Binding: ports.ReviewerRequestBinding{Run: run, Product: product, Round: 1,
		ConfigSHA: cfg.Digest, InputSHA: input.Digest}, Worktree: work, Contract: spec, Inputs: input}, RuntimeDir: t.TempDir()}
	result, err := v.RunReview(context.Background(), req)
	want := []ports.ReviewPhase{ports.ReviewInitial, ports.ReviewInitial, ports.ReviewResponse, ports.ReviewResponse}
	if err != nil || !result.OK || !slices.Equal(tx.starts, want) || tx.finished == nil ||
		tx.finished.AbortCode != nil || tx.finished.Witness == nil || tx.finished.Witness.ExpectedTaskRevision != 47 ||
		tx.finished.Witness.Product.ID != product || tx.finished.Witness.Product.Run.RunID != run.RunID {
		t.Fatalf("cross-review settlement was unbound: result %+v, starts %v, finish %+v, error %v", result, tx.starts, tx.finished, err)
	}
}
