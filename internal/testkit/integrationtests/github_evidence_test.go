package integrationtests

import (
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/transport/auth"
)

func prSnapshot(t *testing.T, r *reviewRegression, head string) presentation.PRTask {
	t.Helper()
	row, active, err := r.store.WatchdogTarget(r.ctx, taskOne)
	must(t, err)
	checks, criteria, err := r.store.VerificationSnapshot(r.ctx, row.Summary.Task, false)
	must(t, err)
	review, panel, err := r.store.StatusReviews(r.ctx, row, &row.Product.Run.RunID)
	must(t, err)
	return presentation.PRTaskEvidence(row, active, checks, criteria, review, panel, head)
}

// Use a real retained publication so a missing authorization cannot be
// mistaken for an incomparable tree-only product.
func TestPRManualRecheckCommit(t *testing.T) {
	r := newReviewRegression(t, nil, nil, retryOptIn, retryManualCriterion)
	r.app.Products, r.app.Worktrees, r.app.Locks = r.engine.Products, r.engine.Worktrees, r.engine.Locks
	initial := r.run(t, "completed", "")
	commit := string(initial.HostGit.Candidate.Commit)
	if got := prSnapshot(t, r, commit); got.Commit != initial.HostGit.Candidate.Commit || got.Accepted || got.Comparison != "incomparable" {
		t.Fatalf("published product awaiting a decision: %+v", got)
	}
	decide := func() {
		_, err := r.app.Accept(r.ctx, auth.LocalCaller(), ports.AcceptRequest{Mutation: ports.Mutation{Target: ports.TaskTarget{TaskID: taskOne}}})
		must(t, err)
	}
	decide()
	if got := prSnapshot(t, r, commit); !got.Accepted || got.Comparison != "aligned" {
		t.Fatal(got)
	}
	r.prepareRecheck(t)
	r.run(t, "completed", "")
	if got := prSnapshot(t, r, commit); got.Accepted || got.Comparison != "incomparable" || got.Run != r.prep.RunID || got.Run == initial.Product.Run.RunID {
		t.Fatal(got)
	}
	decide()
	if got := prSnapshot(t, r, commit); !got.Accepted || got.Comparison != "aligned" || got.Run != r.prep.RunID {
		t.Fatal(got)
	}
}
