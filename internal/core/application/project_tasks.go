package application

import (
	"context"

	"github.com/Aias00/agent-task-orchestrator/internal/core/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/core/ports"
)

// ProjectTaskAuthority uses the native task service. Lookup is read-only and
// checks the frozen caller/arguments/key against a durable authority receipt.
type ProjectTaskAuthority interface {
	AuthorizeTask(context.Context, ports.Caller, ports.TaskTarget, ports.Operation) (ports.TaskBinding, error)
	Prepare(context.Context, ports.Caller, ports.SpecSource) (*ports.Repository, error)
	Submit(context.Context, ports.Caller, ports.SubmitRequest) (ports.SubmissionReceipt, error)
	Lookup(context.Context, ports.Caller, ports.SubmitRequest) (*ports.TaskBinding, error)
}

// ProjectEvidenceGrant carries a current, owner-shared link to a trusted task
// reader. The reader still resolves concrete DAG members and authorizes the
// requested evidence operation and repository policy at the task authority.
type ProjectEvidenceGrant interface {
	AuthorizeSharedTask(context.Context, ports.Caller, ports.IssueTaskLink, ports.TaskTarget, ports.Operation) (ports.TaskBinding, error)
}

func rootTask(task ports.TaskBinding) bool {
	return contract.ValidID(string(task.ID), "task") && task.ParentID == nil &&
		(task.Kind == ports.StandaloneTask || task.Kind == ports.ParentTask)
}

func (a *Projects) LinkIssueTask(ctx context.Context, caller ports.Caller, q ports.LinkIssueTask) (out ports.IssueTaskLink, err error) {
	if !validText(q.Purpose, 256, true) || q.Share && !q.Primary {
		return out, api(ports.ErrUsage)
	}
	if err := contract.RequireID(string(q.Root), "task"); err != nil {
		return out, err
	}
	if _, err := a.AuthorizeIssue(ctx, caller, q.Issue, ports.IssueWrite); err != nil {
		return out, err
	}
	if a.Tasks == nil {
		return out, api(ports.ErrUnsupportedCapability)
	}
	target, err := a.Tasks.AuthorizeTask(ctx, caller, ports.TaskTarget{TaskID: q.Root}, ports.OpStatus)
	if err != nil {
		return out, err
	}
	if target.ID != q.Root || !rootTask(target) {
		return out, api(ports.ErrUsage)
	}
	if target.Owner == "" && trustedLocal(caller) {
		target.Owner = caller.Principal // Historical local standalone rows have no explicit owner.
	}
	if q.Primary && target.Owner != caller.Principal {
		return out, api(ports.ErrForbidden)
	}
	var projects []ports.ProjectID
	var primaryProject, relatedProject ports.ProjectID
	var relatedPrimary ports.IssueID
	if _, ok := a.Repository.(ports.ScopedProjectRepository); ok {
		if err := a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
			visible, err := tx.Issue(q.Issue, caller.Principal)
			if err == nil {
				primaryProject = visible.Issue.Project
				projects = append(projects, primaryProject)
			} else if !accessDenied(err) {
				return err
			}
			prior, err := tx.PrimaryLink(a.Repository.Control(), q.Root)
			if err != nil {
				return err
			}
			if prior.Root != "" && prior.Issue != q.Issue {
				if rel, err := tx.Issue(prior.Issue, caller.Principal); err == nil {
					relatedPrimary = prior.Issue
					relatedProject = rel.Issue.Project
					projects = append(projects, relatedProject)
				} else if !accessDenied(err) {
					return err
				}
			}
			return nil
		}); err != nil {
			return out, err
		}
	}
	err = writeProjects(ctx, a.Repository, projects, false, func(tx ports.ProjectWriteTx) error {
		if err := verifyIssueProject(tx, q.Issue, primaryProject); err != nil {
			return err
		}
		if relatedPrimary != "" {
			if err := verifyIssueProject(tx, relatedPrimary, relatedProject); err != nil {
				return err
			}
		}
		out, err = changeIssue(a, tx, caller, q.IssueMutation, ports.IssueWrite, "issue.task_linked", q,
			func(i *ports.Issue, event *ports.IssueEvent) (ports.IssueTaskLink, error) {
				link := ports.IssueTaskLink{Issue: i.ID, Control: a.Repository.Control(), Root: q.Root,
					Purpose: q.Purpose, Primary: q.Primary, Shared: q.Share, Owner: target.Owner, Actor: caller.Principal}
				prior, err := tx.PrimaryLink(link.Control, link.Root)
				if err != nil {
					return ports.IssueTaskLink{}, err
				}
				if q.Primary && prior.Root != "" && prior.Issue != i.ID {
					return ports.IssueTaskLink{}, api(ports.ErrRequestConflict)
				}
				if !q.Primary && prior.Root != "" && prior.Issue != i.ID {
					if _, err := a.AuthorizeIssueIn(tx, caller, prior.Issue, ports.IssueRead); err != nil {
						return ports.IssueTaskLink{}, err
					}
				}
				event.Fields = []string{"task_links"}
				if err := tx.PutLink(link); err != nil {
					return ports.IssueTaskLink{}, err
				}
				return publicIssueTaskLink(link), nil
			})
		return err
	})
	return out, err
}

func publicIssueTaskLink(link ports.IssueTaskLink) ports.IssueTaskLink {
	link.Owner, link.Actor, link.RequestKey = "", "", ""
	return link
}

func projectEvidenceOperation(op ports.Operation) bool {
	switch op {
	case ports.OpStatus, ports.OpDiff, ports.OpTrace, ports.OpReviews, ports.OpEvidence,
		ports.OpArtifact, ports.OpArtifactRead, ports.OpBinding, ports.OpInputList:
		return true
	default:
		return false
	}
}

func bindingForTarget(binding ports.TaskBinding, target ports.TaskTarget) bool {
	if target.ChildTaskID != nil {
		return binding.ID == *target.ChildTaskID && binding.ParentID != nil && *binding.ParentID == target.TaskID &&
			(binding.Kind == ports.ChildTask || binding.Kind == ports.FinalTask)
	}
	return target.TaskID == binding.ID && rootTask(binding)
}

func (a *Projects) linkCandidates(ctx context.Context, caller ports.Caller, issue ports.IssueID) (out []ports.IssueTaskLink, err error) {
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		visible, err := a.AuthorizeIssueIn(tx, caller, issue, ports.IssueRead)
		if err != nil {
			return err
		}
		links, err := tx.Links(issue)
		if err != nil {
			return err
		}
		for _, link := range links {
			if visible.Role == ports.ProjectGuest && !link.Shared || link.Control != a.Repository.Control() {
				continue
			}
			if !link.Primary {
				primary, err := tx.PrimaryLink(link.Control, link.Root)
				if err != nil {
					return err
				}
				if primary.Root != "" && primary.Issue != issue {
					if _, err := a.AuthorizeIssueIn(tx, caller, primary.Issue, ports.IssueRead); ports.Is(err, ports.ErrNotFound) {
						continue
					} else if err != nil {
						return err
					}
				}
			}
			out = append(out, link)
		}
		return nil
	})
	return out, err
}

func (a *Projects) authorizeLink(ctx context.Context, caller ports.Caller, link ports.IssueTaskLink, target ports.TaskTarget, op ports.Operation) (context.Context, error) {
	if a.Tasks == nil {
		return ctx, api(ports.ErrNotFound)
	}
	binding, err := a.Tasks.AuthorizeTask(ctx, caller, target, op)
	if err == nil && bindingForTarget(binding, target) {
		return ctx, nil
	}
	if err != nil && !accessDenied(err) {
		return ctx, err
	}
	if link.Shared {
		if delegated, ok := a.Tasks.(ProjectEvidenceGrant); ok {
			binding, err = delegated.AuthorizeSharedTask(ctx, caller, link, target, op)
			if err == nil && bindingForTarget(binding, target) {
				return ports.WithProjectEvidence(ctx, caller, link), nil
			}
			if err != nil && !accessDenied(err) {
				return ctx, err
			}
		}
	}
	return ctx, api(ports.ErrNotFound)
}

func accessDenied(err error) bool {
	return ports.Is(err, ports.ErrNotFound) || ports.Is(err, ports.ErrForbidden) || ports.Is(err, ports.ErrAuthRequired)
}

func (a *Projects) IssueTaskLinks(ctx context.Context, caller ports.Caller, issue ports.IssueID) ([]ports.IssueTaskLink, error) {
	links, err := a.linkCandidates(ctx, caller, issue)
	if err != nil {
		return nil, err
	}
	checked := make(map[ports.IssueTaskLink]bool, len(links))
	for _, link := range links {
		_, err := a.authorizeLink(ctx, caller, link, ports.TaskTarget{TaskID: link.Root}, ports.OpStatus)
		if err == nil {
			checked[link] = true
		} else if !accessDenied(err) {
			return nil, err
		}
	}
	// The task authority may have taken time to answer. Recheck current issue
	// membership, shares and links before returning any task identifiers.
	links, err = a.linkCandidates(ctx, caller, issue)
	if err != nil {
		return nil, err
	}
	out := []ports.IssueTaskLink{}
	for _, link := range links {
		if checked[link] {
			out = append(out, publicIssueTaskLink(link))
		}
	}
	return out, nil
}

func (a *Projects) AuthorizeIssueTask(ctx context.Context, caller ports.Caller, issue ports.IssueID, target ports.TaskTarget, op ports.Operation) error {
	_, err := a.IssueTaskContext(ctx, caller, issue, target, op)
	return err
}

func (a *Projects) IssueTaskContext(ctx context.Context, caller ports.Caller, issue ports.IssueID, target ports.TaskTarget, op ports.Operation) (context.Context, error) {
	if !projectEvidenceOperation(op) {
		return ctx, api(ports.ErrForbidden)
	}
	links, err := a.linkCandidates(ctx, caller, issue)
	if err != nil {
		return ctx, err
	}
	for _, link := range links {
		if link.Root != target.TaskID {
			continue
		}
		authorized, err := a.authorizeLink(ctx, caller, link, target, op)
		if err != nil {
			return ctx, err
		}
		current, err := a.linkCandidates(ctx, caller, issue)
		if err != nil {
			return ctx, err
		}
		for _, candidate := range current {
			if candidate == link {
				return authorized, nil
			}
		}
	}
	return ctx, api(ports.ErrNotFound)
}
