package parent

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/core/task"
)

// AuthorizePreview checks the actual target and every member whose pins
// or path declarations may appear. The entry point authorizes the root.
func AuthorizePreview(ctx context.Context, a ports.Authorizer, c ports.Caller, p *ports.ParentSnapshot, ch *ports.ChildSnapshot, q ports.MergePreviewQuery) error {
	if _, shared := ports.ProjectEvidence(ctx, c); shared && (q.Base != "" || contract.ValidOID(ports.GitOID(q.Left)) || contract.ValidOID(ports.GitOID(q.Right))) {
		// A project task share does not include arbitrary repository history.
		return contract.Error(ports.ErrForbidden, nil)
	}
	if p == nil {
		return nil
	}
	if a == nil {
		return contract.Error(ports.ErrForbidden, nil)
	}
	denied := contract.Error(ports.ErrForbidden, nil)
	if ch != nil {
		scope, err := a.Authorize(ctx, ports.AuthorityRequest{Caller: c, Operation: ports.OpEvidence, Task: &ports.TaskTarget{TaskID: p.Task.ID}})
		if err != nil || scope.Task == nil || scope.Task.ID != p.Task.ID {
			return denied
		}
	}
	if ch == nil && q.Mode != "pair" && q.Mode != "scope" {
		ch = &p.Final
	}
	if ch != nil && !MemberEvidenceAllowed(ctx, a, c, *ch) {
		return denied
	}
	// The scope projection authorizes all members before exposing paths.
	if q.Mode == "scope" {
		return nil
	}
	dependencies := map[string]bool{}
	if q.Mode != "pair" {
		definition := task.FinalDefinition(p.Definition)
		if ch.Task.ChildName != Final {
			for _, d := range p.Definition.Children {
				if d.Name == ch.Task.ChildName {
					definition = d
					break
				}
			}
		}
		for _, name := range definition.DependsOn {
			dependencies[name] = true
		}
	}
	for _, member := range p.Children {
		if q.Mode != "pair" && !dependencies[member.Task.ChildName] {
			continue
		}
		if q.Mode == "pair" && string(member.Task.ID) != q.Left && string(member.Task.ID) != q.Right {
			continue
		}
		if !MemberEvidenceAllowed(ctx, a, c, member) {
			return denied
		}
	}
	return nil
}

// PreviewInput resolves the supplied selectors against an authorized snapshot.
// Controllers and execution nodes must agree on the same placement and order.
func PreviewInput(b ports.TaskBinding, p *ports.ParentSnapshot, ch *ports.ChildSnapshot, standaloneBase ports.GitOID, query ports.MergePreviewQuery) (gitops.MergePreviewInput, error) {
	out := gitops.MergePreviewInput{Base: standaloneBase}
	unavailable := contract.Error(ports.ErrInvalidEvidence, nil)
	if query.Mode != "pair" && (p == nil || query.Mode != "" && query.Mode != string(gitops.PreviewOrdered)) {
		return out, unavailable
	}
	if p != nil {
		if ch == nil {
			ch = &p.Final
		}
		repo := p.Definition.Spec.Repo
		if d := p.Definition; d.Integration != nil {
			repo = d.NodeRepositories[d.Placement(ch.Task.ChildName, true)]
		}
		if p.Stop || repo.Key == "" || repo.Key != b.Repository.Key || repo.Root != b.Repository.Root {
			return out, unavailable
		}
		out.Base = p.Definition.Spec.Base
		if query.Mode != "pair" {
			ex, err := PreviewExecution(*p, ch.Task.ChildName)
			if err != nil {
				return out, unavailable
			}
			ex.Frozen.Repo = b.Repository
			in, err := DependencyPreviewInput(ex)
			if err != nil {
				return out, unavailable
			}
			return in, nil
		}
	}
	if query.Mode == "pair" {
		out.Mode = gitops.PreviewPair
		out.Algorithm = gitops.PreviewAlgorithm
		out.Repository = b.Repository.Key
		if query.Base != "" {
			out.Base = query.Base
		}
		for _, value := range []string{query.Left, query.Right} {
			if oid := ports.GitOID(value); contract.ValidOID(oid) {
				out.Candidates = append(out.Candidates, gitops.PreviewCandidate{Source: "explicit", Commit: oid})
				continue
			}
			if p == nil {
				return out, unavailable
			}
			candidate, err := PreviewProduct(*p, ports.TaskID(value))
			if err != nil {
				return out, unavailable
			}
			out.Candidates = append(out.Candidates, candidate)
		}
	}
	return out, nil
}
