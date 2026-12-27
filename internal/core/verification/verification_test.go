package verification

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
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
