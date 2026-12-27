package runtime

import (
	"context"
	"errors"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type resultDispatch struct {
	ports.VerificationTx
	stop error
}

func (d resultDispatch) OpenCheckDispatch(context.Context, ports.CheckRequest) (ports.EventRef, error) {
	return ports.EventRef{}, d.stop
}

type resultPolicyRows struct{ ports.TaskRows }

func (resultPolicyRows) Questions(context.Context, *ports.TaskID, *string) ([]ports.Question, error) {
	return nil, nil
}

func TestResultCheckResetAndPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, decision       string
		kind                 ports.RunKind
		verifyOnly, dispatch bool
	}{
		{"denied", "DENY", ports.RunInitial, false, false},
		{"allowed", "ALLOW", ports.RunInitial, false, true},
		{"normal resume asks", "ASK", ports.RunResume, false, false},
		{"approved verification resume", "ASK", ports.RunResume, true, true},
		{"fresh recheck asks", "ASK", ports.RunRecheck, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy, err := contract.ParseActionPolicy([]byte(`{"version":1,"actions":{"host_check":"` + tc.decision + `"}}`))
			if err != nil {
				t.Fatal(err)
			}
			stop := errors.New("reached dispatch")
			r := execution{
				engine:          &Executor{ActionPolicy: policy, Rows: resultPolicyRows{}, Verify: resultDispatch{stop: stop}},
				binding:         ports.RunBinding{RunID: "current", Attempt: 3},
				prep:            ports.RunPreparation{Kind: tc.kind, VerificationOnly: tc.verifyOnly},
				executionResult: &ports.ExecutionResult{Checks: []string{"passed"}, ChecksOmitted: 1},
			}
			r.task.Spec.Contract.Acceptance = []ports.Criterion{{ID: "check", Kind: ports.CommandCriterion}}
			_, _, err = r.check(t.Context(), ports.Product{ID: "product"})
			if tc.dispatch && err != stop || !tc.dispatch && codeOf(err, "") != ports.ErrForbidden {
				t.Fatalf("dispatch = %t, got %v", tc.dispatch, err)
			}
			if len(r.executionResult.Checks) != 0 || r.executionResult.ChecksOmitted != 0 {
				t.Fatal("previous check evidence survived a new check")
			}
			if tc.decision == "ASK" && (r.product == nil || r.product.Run.RunID != r.binding.RunID || r.product.ProducingAttempt != r.binding.Attempt) {
				t.Fatalf("unbound candidate: %+v", r.product)
			}
		})
	}
}

type resultProducts struct {
	ports.Products
	current ports.Product
	diff    ports.DiffView
}

func (p resultProducts) Snapshot(context.Context, ports.Worktree) (ports.Product, error) {
	return p.current, nil
}
func (p resultProducts) Diff(context.Context, ports.Worktree, bool) (ports.DiffView, error) {
	return p.diff, nil
}

func TestResultSnapshotCapture(t *testing.T) {
	p := ports.Product{ID: "product", Base: "base"}
	fixture := resultProducts{current: p, diff: ports.DiffView{Base: "base", Files: []ports.DiffFile{{Path: "src/main.go"}, {Path: "../private"}}}}
	r := execution{engine: &Executor{Products: fixture, Redact: func(s string) string { return s }}, executionResult: &ports.ExecutionResult{ProductID: "old", Checks: []string{"passed"}, Risks: []string{"old risk"}}}
	if _, err := r.productObservation(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	got := r.executionResult
	if !got.FilesKnown || len(got.Files) != 1 || got.Omitted != 1 || len(got.Checks) != 0 || len(got.Risks) != 0 {
		t.Fatalf("capture: %+v", got)
	}
	fixture.current.ID = "changed"
	r.engine.Products = fixture
	if _, err := r.productObservation(context.Background(), p); err == nil {
		t.Fatal("snapshot mismatch accepted")
	}
	fixture.current = p
	fixture.diff.Base = "different"
	r.engine.Products = fixture
	if _, err := r.productObservation(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if got.FilesKnown || len(got.Files) > 0 {
		t.Fatal("unbound diff exposed")
	}
}

func TestResultChecksInvalidation(t *testing.T) {
	p := ports.Product{ID: "product"}
	b := ports.RunBinding{Task: ports.TaskBinding{ID: "task"}, RunID: "run", Attempt: 2}
	r := execution{executionResult: &ports.ExecutionResult{TaskID: "task", RunID: "run", Attempt: 2, ProductID: p.ID, Checks: []string{"passed"}}}
	failure := ports.ErrProductChanged
	set := ports.CheckSet{Run: b, Binding: ports.ProofBinding{ProductID: &p.ID}, Failure: &failure, Receipts: []ports.CheckReceipt{{State: "passed"}}}
	r.captureResultChecks(p, set)
	if len(r.executionResult.Checks) != 1 || r.executionResult.Checks[0] != "invalidated" {
		t.Fatal(r.executionResult)
	}
	set.Failure = nil
	set.Run.Attempt = 1
	r.captureResultChecks(p, set)
	if len(r.executionResult.Checks) != 0 {
		t.Fatal("stale checks retained")
	}
	set.Run = b
	set.Receipts = make([]ports.CheckReceipt, 101)
	for i := range set.Receipts {
		set.Receipts[i].State = "passed"
	}
	set.Receipts[100].State = "failed"
	r.captureResultChecks(p, set)
	if r.executionResult.ChecksOmitted != 1 {
		t.Fatal("truncation hidden")
	}
	r.task.Spec.CheckFiles = &ports.FrozenCheckFiles{Digest: "current"}
	set.Receipts = []ports.CheckReceipt{
		{State: "passed", CheckFilesSHA256: "previous"},
		{State: "failed", CheckFilesSHA256: "current"},
		{State: "passed", CheckFilesSHA256: "current"},
	}
	r.captureResultChecks(p, set)
	got := r.executionResult.Checks
	if len(got) != 3 || got[0] != "invalidated" || got[1] != "failed" || got[2] != "passed" || r.executionResult.ChecksOmitted != 0 {
		t.Fatalf("check file binding: %+v", r.executionResult)
	}
}
