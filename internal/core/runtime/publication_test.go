package runtime

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

type publicationRows struct {
	ports.TaskRows
	task ports.TaskRecord
}

func (r publicationRows) Task(context.Context, ports.TaskID) (ports.TaskRecord, error) {
	return r.task, nil
}

type publicationFenceFixture struct {
	ports.GitFinalizationTx
	candidateState ports.EffectState
	revision       ports.Revision
}

func (p publicationFenceFixture) OpenPublication(_ context.Context, candidate ports.GitCandidate, _ ports.InputSnapshot) (ports.GitPublication, error) {
	return ports.GitPublication{Candidate: candidate, State: p.candidateState}, nil
}

func (p publicationFenceFixture) PublishAndFinish(ctx context.Context, _ ports.GitCandidate, outcome ports.RunOutcome,
	effect func(context.Context) (ports.GitPublication, error)) (ports.GitPublication, error) {
	if outcome.ExpectedRevision != p.revision {
		return ports.GitPublication{}, invalid(ports.ErrBindingChanged)
	}
	return effect(ctx)
}

type publicationProductFixture struct {
	ports.Products
	product  ports.Product
	observed ports.EffectState
	cas      int
	reads    int
}

func (p *publicationProductFixture) Snapshot(context.Context, ports.Worktree) (ports.Product, error) {
	return p.product, nil
}

func (p *publicationProductFixture) Diff(context.Context, ports.Worktree, bool) (ports.DiffView, error) {
	return ports.DiffView{}, nil
}

func (p *publicationProductFixture) PublishRefCAS(_ context.Context, c ports.GitCandidate) (ports.GitPublication, error) {
	p.cas++
	return ports.GitPublication{Candidate: c, State: ports.EffectApplied, RefHead: &c.Commit}, nil
}

func (p *publicationProductFixture) ReconcileRef(_ context.Context, c ports.GitCandidate) (ports.GitPublication, error) {
	p.reads++
	head := c.Expected
	if p.observed == ports.EffectApplied {
		head = c.Commit
	}
	return ports.GitPublication{Candidate: c, State: p.observed, RefHead: &head}, nil
}

func TestR2LocalPublicationObservesPriorCandidateWithoutCAS(t *testing.T) {
	home := t.TempDir()
	t.Setenv("ATO_HOME", home)
	t.Setenv("CODEX_HOME", filepath.Join(home, "codex"))
	run := ports.RunBinding{Task: ports.TaskBinding{ID: "fixture-task"}, RunID: "fixture-run"}
	product := ports.Product{ID: "fixture-product", Run: run, Base: "fixture-base", Branch: "ato/fixture-task"}
	c := ports.GitCandidate{Run: run, Product: product, Expected: product.Base, Commit: "fixture-commit", Ref: "refs/heads/ato/fixture-task"}
	row := ports.TaskRecord{Revision: 7, Product: &product, HostGit: &ports.GitPublication{Candidate: c, State: ports.EffectUnknown}}
	policy, err := contract.ParseActionPolicy([]byte(`{"version":1,"actions":{"git_publication":"DENY"}}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name       string
		open       ports.EffectState
		ref        ports.EffectState
		cas, reads int
		want       ports.ErrorCode
		policy     contract.ActionPolicy
	}{
		{name: "fresh", open: ports.EffectPrepared, ref: ports.EffectPrepared, cas: 1},
		{name: "prior-ref-still-old", open: ports.EffectUnknown, ref: ports.EffectPrepared, reads: 1, want: ports.ErrRequestUnresolved},
		{name: "prior-ref-is-candidate", open: ports.EffectUnknown, ref: ports.EffectApplied, reads: 1},
		{name: "publication-denied", open: ports.EffectPrepared, want: ports.ErrForbidden, policy: policy},
	} {
		t.Run(test.name, func(t *testing.T) {
			revision := row.Revision
			if test.open == ports.EffectPrepared {
				revision++
			}
			p := &publicationProductFixture{product: product, observed: test.ref}
			execution := execution{binding: run, task: row, wt: ports.Worktree{Ref: product.Branch},
				engine: &Executor{Rows: publicationRows{task: row}, Products: p, ActionPolicy: test.policy,
					Publication: publicationFenceFixture{candidateState: test.open, revision: revision}}}
			err := execution.publish(context.Background())
			if codeOf(err, "") != test.want || (test.want == "" && err != nil) || p.cas != test.cas || p.reads != test.reads {
				t.Fatalf("publication effect at wrong ref: err=%v cas=%d reads=%d", err, p.cas, p.reads)
			}
		})
	}
}
