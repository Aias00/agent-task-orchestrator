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
	// Phase A: verify DB membership, repository link, and active write fence
	// without holding the collaboration write lock across Git/RPC calls.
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
		return nil
	})
	if err != nil {
		return out, err
	}
	repo, err := a.resourceRepository(ctx, caller, q.Repository, ports.OpProjectResourceCapture)
	if err != nil {
		return out, err
	}
	var replayed bool
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		out, replayed, err = projectReplay[ports.ProjectResource](tx, caller, key, "resource.capture", q)
		return err
	})
	if err != nil || replayed {
		return out, err
	}
	// Phase B: inspect node declarations and capture the snapshot outside any DB transaction.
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
	confirmed, err := a.resourceRepository(ctx, caller, q.Repository, ports.OpProjectResourceCapture)
	if err != nil {
		return out, err
	}
	if confirmed != repo {
		return out, api(ports.ErrBindingChanged)
	}
	// Phase C: re-verify collaboration authorization and commit the captured snapshot.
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
		out, err = projectRequest(tx, caller, key, "resource.capture", q, func() (ports.ProjectResource, error) {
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
	after := ports.ProjectResourceID(cursor)
	for {
		var rows []ports.StoredProjectResource
		err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
			if err := a.projectRole(tx, caller, project, ports.IssueRead); err != nil {
				return err
			}
			var err error
			rows, err = tx.Resources(project, after, 100)
			return err
		})
		if err != nil {
			return out, err
		}
		for _, row := range rows {
			after = row.Summary.ID
			repo, err := a.resourceRepository(ctx, caller, row.Summary.Repository, ports.OpProjectResourceList)
			if accessDenied(err) || err == nil && repo != row.Repo {
				continue
			}
			if err != nil {
				return out, err
			}
			if len(out.Items) == limit {
				out.HasMore = true
				return out, nil
			}
			out.Items = append(out.Items, row.Summary)
			out.NextCursor = string(after)
		}
		if len(rows) < 100 {
			return out, nil
		}
	}
}

func (a *Projects) RevokeResource(ctx context.Context, caller ports.Caller, key ports.RequestKey, project ports.ProjectID,
	id ports.ProjectResourceID) (out ports.ProjectResource, err error) {
	var resource ports.StoredProjectResource
	err = a.Repository.Write(ctx, func(tx ports.ProjectWriteTx) error {
		if err := a.projectRole(tx, caller, project, ports.IssueAdmin); err != nil {
			return err
		}
		var err error
		resource, err = tx.Resource(project, id)
		return err
	})
	if err != nil {
		return out, err
	}
	allowed, err := a.resourceRepository(ctx, caller, resource.Summary.Repository, ports.OpProjectResourceRevoke)
	if err != nil {
		return out, err
	}
	if allowed != resource.Repo {
		return out, api(ports.ErrBindingChanged)
	}
	var revoked ports.StoredProjectResource
	err = a.Repository.Write(ctx, func(tx ports.ProjectWriteTx) error {
		if err := a.projectRole(tx, caller, project, ports.IssueAdmin); err != nil {
			return err
		}
		current, err := tx.Resource(project, id)
		if err != nil {
			return err
		}
		if allowed != current.Repo {
			return api(ports.ErrBindingChanged)
		}
		revoked = current
		revoked.Summary.Revoked = true
		out, err = projectRequest(tx, caller, key, "resource.revoke", []any{project, id}, func() (ports.ProjectResource, error) {
			current.Summary.Revoked = true
			return current.Summary, tx.RevokeResource(id)
		})
		return err
	})
	if err == nil && a.ResourceNode != nil {
		err = a.ResourceNode.CleanupResource(ctx, revoked)
	}
	return
}

type envAuth struct {
	resource ports.StoredProjectResource
	owner    ports.PrincipalID
	role     ports.ProjectRole
}

func (a *Projects) authorizedEnvironmentDB(tx ports.ProjectReadTx, caller ports.Caller, target ports.ResourceTarget,
	op ports.Operation, teardown bool) (out envAuth, err error) {
	if a.Tasks == nil || a.ResourceNode == nil {
		return out, api(ports.ErrUnsupportedCapability)
	}
	if err := a.projectRole(tx, caller, target.Project, ports.IssueRead); err != nil {
		return out, err
	}
	out.resource, err = tx.Resource(target.Project, target.Resource)
	if err != nil {
		return out, err
	}
	if out.resource.Summary.Revoked && !teardown && op != ports.OpProjectResourceStatus {
		return out, api(ports.ErrForbidden)
	}
	if !slices.Contains(out.resource.Summary.Nodes, target.Node) {
		return out, api(ports.ErrForbidden)
	}
	link, err := tx.PrimaryLink(a.Repository.Control(), target.Task.TaskID)
	if err != nil {
		return out, err
	}
	if link.Root == "" {
		return out, api(ports.ErrNotFound)
	}
	issue, err := a.AuthorizeIssueIn(tx, caller, link.Issue, ports.IssueRead)
	if err != nil {
		return out, err
	}
	if issue.Issue.Project != target.Project {
		return out, api(ports.ErrNotFound)
	}
	out.owner, out.role = link.Owner, issue.Role
	return out, nil
}

func (a *Projects) authorizeEnvironmentExternal(ctx context.Context, caller ports.Caller, target ports.ResourceTarget,
	op ports.Operation, auth envAuth) error {
	allowed, err := a.resourceRepository(ctx, caller, auth.resource.Summary.Repository, op)
	if err != nil {
		return err
	}
	if allowed != auth.resource.Repo {
		return api(ports.ErrBindingChanged)
	}
	bound, err := a.Tasks.AuthorizeTask(ctx, caller, target.Task, op)
	if err != nil {
		return err
	}
	if !bindingForTarget(bound, target.Task) || bound.Repository.Key != allowed.Key || bound.Repository.Root != allowed.Root {
		return api(ports.ErrBindingChanged)
	}
	if op == ports.OpProjectResourceAction && caller.Principal != auth.owner && auth.role != ports.ProjectAdmin {
		return api(ports.ErrForbidden)
	}
	return a.ResourceNode.Authorize(target.Node, bound)
}

func (a *Projects) ResourceEnvironment(ctx context.Context, caller ports.Caller, key ports.RequestKey, target ports.ResourceTarget,
	action ports.ResourceAction) (out ports.ResourceEnvironment, err error) {
	if action == ports.ResourceStatus {
		var auth envAuth
		err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
			var err error
			auth, err = a.authorizedEnvironmentDB(tx, caller, target, ports.OpProjectResourceStatus, false)
			return err
		})
		if err != nil {
			return out, err
		}
		if err = a.authorizeEnvironmentExternal(ctx, caller, target, ports.OpProjectResourceStatus, auth); err != nil {
			return out, err
		}
		return a.ResourceNode.Environment(ctx, target, auth.resource, nil, action, "")
	}
	teardown := action == ports.ResourceStop || action == ports.ResourceCleanup
	if !teardown && action != ports.ResourcePrepare && action != ports.ResourceStart {
		return out, api(ports.ErrUsage)
	}
	write := a.Repository.Write
	if teardown {
		write = a.Repository.DispatchWrite
	}
	// Phase A: verify DB authorization and write/drain fence without holding
	// the lock across task authorization, Git worktree, or preview execution.
	var auth envAuth
	err = write(ctx, func(tx ports.ProjectWriteTx) error {
		var err error
		auth, err = a.authorizedEnvironmentDB(tx, caller, target, ports.OpProjectResourceAction, teardown)
		return err
	})
	if err != nil {
		return out, err
	}
	if err = a.authorizeEnvironmentExternal(ctx, caller, target, ports.OpProjectResourceAction, auth); err != nil {
		return out, err
	}
	var entries []ports.SnapshotEntry
	var replayed bool
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		var err error
		out, replayed, err = projectReplay[ports.ResourceEnvironment](tx, caller, key, "resource.environment", []any{target, action})
		if err != nil || replayed {
			return err
		}
		if action == ports.ResourcePrepare || action == ports.ResourceStart {
			entries, err = tx.ResourceEntries(target.Resource)
		}
		return err
	})
	if err != nil || replayed {
		return out, err
	}
	effect, err := projectDigest([]any{caller.Principal, key})
	if err != nil {
		return out, err
	}
	// Phase B: run checkout/preview effect outside any collaboration DB transaction.
	envView, err := a.ResourceNode.Environment(ctx, target, auth.resource, entries, action, ports.RequestKey(effect))
	if err != nil {
		return out, err
	}
	// Phase C: re-check DB authorization and record idempotent receipt.
	var revokedDuringRun bool
	err = write(ctx, func(tx ports.ProjectWriteTx) error {
		if _, err := a.authorizedEnvironmentDB(tx, caller, target, ports.OpProjectResourceAction, teardown); err != nil {
			if !teardown && isCode(err, ports.ErrForbidden) {
				if current, readErr := tx.Resource(target.Project, target.Resource); readErr == nil && current.Summary.Revoked {
					revokedDuringRun = true
				}
			}
			return err
		}
		out, err = projectRequest(tx, caller, key, "resource.environment", []any{target, action}, func() (ports.ResourceEnvironment, error) {
			return envView, nil
		})
		return err
	})
	if err != nil && revokedDuringRun {
		_, _ = a.ResourceNode.Environment(context.WithoutCancel(ctx), target, auth.resource, nil, ports.ResourceCleanup, "")
	}
	return out, err
}

func (a *Projects) PreviewContent(ctx context.Context, caller ports.Caller, target ports.ResourceTarget, path string) (out ports.PreviewContent, err error) {
	var auth envAuth
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		var err error
		auth, err = a.authorizedEnvironmentDB(tx, caller, target, ports.OpProjectResourceContent, false)
		return err
	})
	if err != nil {
		return out, err
	}
	if err = a.authorizeEnvironmentExternal(ctx, caller, target, ports.OpProjectResourceContent, auth); err != nil {
		return out, err
	}
	return a.ResourceNode.Content(ctx, target, auth.resource, path)
}
