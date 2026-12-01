package application

import (
	"context"
	"slices"
	"strings"
	"unicode"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
)

func (a *Projects) resourceRepository(ctx context.Context, caller ports.Caller, alias ports.RepoAlias, op ports.Operation) (ports.Repository, error) {
	if a.ResourceAuth == nil {
		return ports.Repository{}, api(ports.ErrUnsupportedCapability)
	}
	scope, err := a.ResourceAuth.Authorize(ctx, ports.AuthorityRequest{Caller: caller, Repo: &alias, Operation: op})
	if err != nil {
		return ports.Repository{}, err
	}
	if scope.Repo == nil || scope.Repo.Alias != alias {
		return ports.Repository{}, api(ports.ErrBindingChanged)
	}
	return *scope.Repo, nil
}

func (a *Projects) CaptureResource(ctx context.Context, caller ports.Caller, key ports.RequestKey, q ports.CaptureProjectResource) (out ports.ProjectResource, err error) {
	if !contract.ValidAlias(string(q.Repository)) || len(q.Paths) > 128 || len(q.Nodes) == 0 || len(q.Nodes) > 32 ||
		q.Preview != "" && !contract.ValidAlias(q.Preview) {
		return out, api(ports.ErrUsage)
	}
	q.Paths = slices.Clone(q.Paths)
	q.Nodes = slices.Clone(q.Nodes)
	slices.Sort(q.Paths)
	slices.Sort(q.Nodes)
	q.Paths, q.Nodes = slices.Compact(q.Paths), slices.Compact(q.Nodes)
	for _, path := range q.Paths {
		if !validText(path, 1024, true) || strings.ContainsRune(path, '\\') || strings.ContainsFunc(path, unicode.IsControl) {
			return out, api(ports.ErrUsage)
		}
		for _, component := range strings.Split(path, "/") {
			if component == "" || component == "." || component == ".." || strings.EqualFold(component, ".git") {
				return out, api(ports.ErrUsage)
			}
		}
	}
	for _, node := range q.Nodes {
		if !contract.ValidToken(string(node)) {
			return out, api(ports.ErrUsage)
		}
	}
	if a.ResourceNode == nil {
		return out, api(ports.ErrUnsupportedCapability)
	}
	err = a.Repository.Write(ctx, func(tx ports.ProjectWriteTx) error {
		if err := a.projectRole(tx, caller, q.Project, ports.IssueAdmin); err != nil {
			return err
		}
		project, err := tx.Project(q.Project)
		if err != nil {
			return err
		}
		if !slices.Contains(project.Repositories, q.Repository) {
			return api(ports.ErrForbidden)
		}
		repo, err := a.resourceRepository(ctx, caller, q.Repository, ports.OpProjectResourceCapture)
		if err != nil {
			return err
		}
		out, err = projectRequest(tx, caller, key, "resource.capture", q, func() (ports.ProjectResource, error) {
			var declaration ports.SHA256
			for _, node := range q.Nodes {
				digest, err := a.ResourceNode.Declaration(node, q.Repository, q.Preview)
				if err != nil {
					return out, err
				}
				if declaration != "" && digest != declaration {
					return out, api(ports.ErrBindingChanged)
				}
				declaration = digest
			}
			snapshot, err := a.ResourceNode.Capture(ctx, repo, q.Paths)
			if err != nil {
				return out, err
			}
			id, err := contract.NewID("resource")
			if err != nil {
				return out, err
			}
			now, err := tx.Now()
			if err != nil {
				return out, err
			}
			files := make([]ports.SnapshotFile, 0, len(snapshot.Entries))
			for _, entry := range snapshot.Entries {
				files = append(files, entry.SnapshotFile)
			}
			summary := ports.ProjectResource{ID: ports.ProjectResourceID(id), Project: q.Project, Repository: repo.Alias,
				Base: snapshot.Base, Selected: append([]string{}, q.Paths...), Files: files, Nodes: q.Nodes, Preview: q.Preview,
				PreviewSHA: declaration, CreatedBy: caller.Principal, CreatedAt: now.UTC()}
			summary.Digest, err = projectDigest([]any{"snapshot.v1", repo.Alias, summary.Base, summary.Selected, files})
			if err != nil {
				return out, err
			}
			return summary, tx.InsertResource(ports.StoredProjectResource{Summary: summary, Repo: repo}, snapshot.Entries)
		})
		return err
	})
	return
}

func (a *Projects) ProjectResources(ctx context.Context, caller ports.Caller, project ports.ProjectID,
	cursor string, size int) (out ports.ProjectPage[ports.ProjectResource], err error) {
	limit, err := pageLimit(size)
	if err != nil || cursor != "" && !contract.ValidID(cursor, "resource") {
		return out, api(ports.ErrUsage)
	}
	out.Items = []ports.ProjectResource{}
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		if err := a.projectRole(tx, caller, project, ports.IssueRead); err != nil {
			return err
		}
		after := ports.ProjectResourceID(cursor)
		for {
			rows, err := tx.Resources(project, after, 100)
			if err != nil {
				return err
			}
			for _, row := range rows {
				after = row.Summary.ID
				repo, err := a.resourceRepository(ctx, caller, row.Summary.Repository, ports.OpProjectResourceList)
				if accessDenied(err) || err == nil && repo != row.Repo {
					continue
				}
				if err != nil {
					return err
				}
				if len(out.Items) == limit {
					out.HasMore = true
					return nil
				}
				out.Items = append(out.Items, row.Summary)
				out.NextCursor = string(after)
			}
			if len(rows) < 100 {
				return nil
			}
		}
	})
	return
}

func (a *Projects) RevokeResource(ctx context.Context, caller ports.Caller, key ports.RequestKey, project ports.ProjectID,
	id ports.ProjectResourceID) (out ports.ProjectResource, err error) {
	var revoked ports.StoredProjectResource
	err = a.Repository.Write(ctx, func(tx ports.ProjectWriteTx) error {
		if err := a.projectRole(tx, caller, project, ports.IssueAdmin); err != nil {
			return err
		}
		resource, err := tx.Resource(project, id)
		if err != nil {
			return err
		}
		allowed, err := a.resourceRepository(ctx, caller, resource.Summary.Repository, ports.OpProjectResourceRevoke)
		if err != nil {
			return err
		}
		if allowed != resource.Repo {
			return api(ports.ErrBindingChanged)
		}
		revoked = resource
		revoked.Summary.Revoked = true
		out, err = projectRequest(tx, caller, key, "resource.revoke", []any{project, id}, func() (ports.ProjectResource, error) {
			resource.Summary.Revoked = true
			return resource.Summary, tx.RevokeResource(id)
		})
		return err
	})
	if err == nil && a.ResourceNode != nil {
		err = a.ResourceNode.CleanupResource(ctx, revoked)
	}
	return
}

func (a *Projects) authorizedEnvironment(ctx context.Context, tx ports.ProjectReadTx, caller ports.Caller, target ports.ResourceTarget,
	op ports.Operation, teardown bool) (resource ports.StoredProjectResource, err error) {
	if a.Tasks == nil || a.ResourceNode == nil {
		return resource, api(ports.ErrUnsupportedCapability)
	}
	if err := a.projectRole(tx, caller, target.Project, ports.IssueRead); err != nil {
		return resource, err
	}
	resource, err = tx.Resource(target.Project, target.Resource)
	if err != nil {
		return resource, err
	}
	if resource.Summary.Revoked && !teardown && op != ports.OpProjectResourceStatus {
		return resource, api(ports.ErrForbidden)
	}
	if !slices.Contains(resource.Summary.Nodes, target.Node) {
		return resource, api(ports.ErrForbidden)
	}
	link, err := tx.PrimaryLink(a.Repository.Control(), target.Task.TaskID)
	if err != nil {
		return resource, err
	}
	if link.Root == "" {
		return resource, api(ports.ErrNotFound)
	}
	issue, err := a.AuthorizeIssueIn(tx, caller, link.Issue, ports.IssueRead)
	if err != nil {
		return resource, err
	}
	if issue.Issue.Project != target.Project {
		return resource, api(ports.ErrNotFound)
	}
	allowed, err := a.resourceRepository(ctx, caller, resource.Summary.Repository, op)
	if err != nil {
		return resource, err
	}
	if allowed != resource.Repo {
		return resource, api(ports.ErrBindingChanged)
	}
	bound, err := a.Tasks.AuthorizeTask(ctx, caller, target.Task, op)
	if err != nil {
		return resource, err
	}
	if !bindingForTarget(bound, target.Task) || bound.Repository.Key != allowed.Key || bound.Repository.Root != allowed.Root {
		return resource, api(ports.ErrBindingChanged)
	}
	if op == ports.OpProjectResourceAction && caller.Principal != link.Owner && issue.Role != ports.ProjectAdmin {
		return resource, api(ports.ErrForbidden)
	}
	if err := a.ResourceNode.Authorize(target.Node, bound); err != nil {
		return resource, err
	}
	return resource, nil
}

func (a *Projects) ResourceEnvironment(ctx context.Context, caller ports.Caller, key ports.RequestKey, target ports.ResourceTarget,
	action ports.ResourceAction) (out ports.ResourceEnvironment, err error) {
	if action == ports.ResourceStatus {
		err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
			resource, err := a.authorizedEnvironment(ctx, tx, caller, target, ports.OpProjectResourceStatus, false)
			if err != nil {
				return err
			}
			out, err = a.ResourceNode.Environment(ctx, target, resource, nil, action, "")
			return err
		})
		return
	}
	teardown := action == ports.ResourceStop || action == ports.ResourceCleanup
	if !teardown && action != ports.ResourcePrepare && action != ports.ResourceStart {
		return out, api(ports.ErrUsage)
	}
	write := a.Repository.Write
	if teardown {
		write = a.Repository.DispatchWrite
	}
	err = write(ctx, func(tx ports.ProjectWriteTx) error {
		resource, err := a.authorizedEnvironment(ctx, tx, caller, target, ports.OpProjectResourceAction, teardown)
		if err != nil {
			return err
		}
		out, err = projectRequest(tx, caller, key, "resource.environment", []any{target, action}, func() (ports.ResourceEnvironment, error) {
			var entries []ports.SnapshotEntry
			if action == ports.ResourcePrepare || action == ports.ResourceStart {
				entries, err = tx.ResourceEntries(target.Resource)
				if err != nil {
					return out, err
				}
			}
			effect, err := projectDigest([]any{caller.Principal, key})
			if err != nil {
				return out, err
			}
			return a.ResourceNode.Environment(ctx, target, resource, entries, action, ports.RequestKey(effect))
		})
		return err
	})
	return
}

func (a *Projects) PreviewContent(ctx context.Context, caller ports.Caller, target ports.ResourceTarget, path string) (out ports.PreviewContent, err error) {
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		resource, err := a.authorizedEnvironment(ctx, tx, caller, target, ports.OpProjectResourceContent, false)
		if err != nil {
			return err
		}
		out, err = a.ResourceNode.Content(ctx, target, resource, path)
		return err
	})
	return
}
