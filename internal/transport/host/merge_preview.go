package host

import (
	"context"
	"reflect"

	"github.com/Aias00/agent-task-orchestrator/internal/controlplane/presentation"
	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/parent"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/infra/github"
)

func (q *LocalQueries) cachePreview(id ports.TaskID, report gitops.MergePreviewResult) {
	// A failed cache write cannot change integration or dispatch.
	_ = (github.PreviewCache{Root: q.Layout.StateRoot}).Save(id, report)
}

type previewPlan struct {
	target   ports.TaskID
	repo     ports.Repository
	input    gitops.MergePreviewInput
	bindings gitops.PreviewBindings
}

func (q *LocalQueries) previewPlan(ctx context.Context, b ports.TaskBinding, p *ports.ParentSnapshot, ch *ports.ChildSnapshot, query ports.MergePreviewQuery) (previewPlan, error) {
	out := previewPlan{target: b.ID, repo: b.Repository, bindings: gitops.PreviewBindings{Products: map[ports.TaskID]ports.DependencyProduct{}}}
	unavailable := contract.Error(ports.ErrInvalidEvidence, nil)
	if p == nil {
		if query.Mode != "pair" || q.Store == nil {
			return out, unavailable
		}
		row, err := q.Store.Task(ctx, b.ID)
		if err != nil || !repoMatches(row.Spec.Repo, b.Repository) {
			return out, unavailable
		}
		out.input.Base = row.Spec.Base
	}
	var err error
	out.input, err = parent.PreviewInput(b, p, ch, out.input.Base, query)
	if err != nil {
		return out, err
	}
	if out.input.Mode == gitops.PreviewOrdered {
		if ch == nil {
			ch = &p.Final
		}
		out.target = ch.Task.ID
		out.bindings.Ordered = &out.input
	}
	for _, candidate := range out.input.Candidates {
		if candidate.Source != "product" {
			continue
		}
		for _, member := range p.Children {
			if member.Task.ID != candidate.TaskID {
				continue
			}
			if member.Artifact == nil || p.Definition.Integration == nil && !repoMatches(member.Task.Repository, b.Repository) {
				return out, unavailable
			}
			out.bindings.Products[candidate.TaskID] = *member.Artifact
			break
		}
	}
	return out, nil
}

func (plan previewPlan) git(git *gitops.Repository) gitops.Repository {
	r := *git
	r.PreviewAuthority = func(context.Context, ports.Repository, ports.TaskID) (gitops.PreviewBindings, error) {
		return plan.bindings, nil
	}
	return r
}

func (q *LocalQueries) mergeEvidence(ctx context.Context, c ports.Caller, req ports.EvidenceRequest, b ports.TaskBinding, p *ports.ParentSnapshot, ch *ports.ChildSnapshot) (ports.EvidenceView, error) {
	query := req.Preview
	if query == nil {
		return ports.EvidenceView{}, contract.Error(ports.ErrUsage, nil)
	}
	if err := parent.AuthorizePreview(ctx, q.Auth, c, p, ch, *query); err != nil {
		return ports.EvidenceView{}, err
	}
	if query.Mode == "scope" {
		if p == nil {
			return ports.EvidenceView{}, contract.Error(ports.ErrUsage, nil)
		}
		return presentation.ScopeEvidence(ctx, q.Auth, c, b, *p)
	}
	return q.runPreview(ctx, b, *query, func(refresh bool) (previewPlan, error) {
		if refresh {
			next, workflow, member, err := q.readTarget(ctx, c, ports.OpEvidence, req.Target, string(ports.EvidenceMergePreview))
			if err != nil {
				return previewPlan{}, err
			}
			if !reflect.DeepEqual(b, next) || (p == nil) != (workflow == nil) || workflow != nil && (p.Task.ID != workflow.Task.ID || p.Definition.Digest != workflow.Definition.Digest) {
				return previewPlan{}, contract.Error(ports.ErrBindingChanged, nil)
			}
			if err := parent.AuthorizePreview(ctx, q.Auth, c, workflow, member, *query); err != nil {
				return previewPlan{}, err
			}
			p, ch = workflow, member
		}
		return q.previewPlan(ctx, b, p, ch, *query)
	})
}

func (q *LocalQueries) runPreview(ctx context.Context, b ports.TaskBinding, query ports.MergePreviewQuery, load func(bool) (previewPlan, error)) (ports.EvidenceView, error) {
	if q.Git == nil {
		return presentation.MergeEvidence(b, nil, query.Cached, query.Cached)
	}
	plan, err := load(false)
	if err != nil {
		if !ports.Is(err, ports.ErrInvalidEvidence) {
			return ports.EvidenceView{}, err
		}
		return presentation.MergeEvidence(b, nil, query.Cached, query.Cached)
	}
	git := plan.git(q.Git)
	var report gitops.MergePreviewResult
	invalidSnapshots, missing := false, false
	if query.Cached {
		cache := github.PreviewCache{Root: q.Layout.StateRoot}
		var ok bool
		report, ok = cache.Load(plan.target, plan.input.Mode)
		if !ok {
			missing = true
		} else {
			// Check persistent objects only after comparing the authorized
			// selectors. Never feed a cached path or a temporary OID to Git.
			initial, err := git.CurrentPreviewInput(ctx, plan.repo, plan.input)
			invalidSnapshots = err != nil || report.Stale(initial) || git.CheckPreviewSnapshots(ctx, plan.repo, *initial, report.Steps...) != nil
		}
	} else {
		report = git.PreviewMerge(ctx, plan.repo, plan.input)
	}
	// A second authority read fences changes during computation and cache I/O.
	fresh, err := load(true)
	if err != nil && !ports.Is(err, ports.ErrInvalidEvidence) && !ports.Is(err, ports.ErrBindingChanged) {
		return ports.EvidenceView{}, err
	}
	if invalidSnapshots || err != nil || plan.target != fresh.target || plan.repo != fresh.repo {
		return presentation.MergeEvidence(b, nil, query.Cached, true)
	}
	if missing {
		return presentation.MergeEvidence(b, nil, true, false)
	}
	git = fresh.git(q.Git)
	current, err := git.CurrentPreviewInput(ctx, fresh.repo, fresh.input)
	if err != nil || report.Stale(current) {
		return presentation.MergeEvidence(b, nil, query.Cached, true)
	}
	if !report.ValidEvidence() {
		return presentation.MergeEvidence(b, nil, query.Cached, true)
	}
	if !query.Cached {
		q.cachePreview(plan.target, report)
	}
	return presentation.MergeEvidence(b, &report, query.Cached, false)
}
