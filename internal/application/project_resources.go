package application

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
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
	authorize := func(tx ports.ProjectReadTx, expected *ports.Repository) error {
		if err := a.projectRole(tx, caller, q.Project, ports.IssueAdmin); err != nil {
			return err
		}
		if err := checkProjectRepo(tx, q.Project, q.Repository); err != nil {
			return err
		}
		return a.checkResourcePlacement(ctx, caller, ports.OpProjectResourceCapture, q.Repository, q.Nodes, expected)
	}
	var prior *ports.ProjectResource
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		if err := authorize(tx, nil); err != nil {
			return err
		}
		prior, _, err = readProjectRequest[ports.ProjectResource](tx, caller, key, "resource.capture", q)
		return err
	})
	if err != nil {
		return out, err
	}
	if prior != nil {
		return *prior, nil
	}
	repo, declaration, snapshot, err := a.captureResource(ctx, caller, q)
	if err != nil {
		return out, err
	}
	err = a.Repository.Write(ctx, func(tx ports.ProjectWriteTx) error {
		if err := authorize(tx, &repo); err != nil {
			return err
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

func (a *Projects) captureResource(ctx context.Context, caller ports.Caller, q ports.CaptureProjectResource) (repo ports.Repository, declaration ports.SHA256, snapshot ports.ResourceSnapshot, err error) {
	if placement, ok := a.ResourceNode.(ports.PlacedProjectResources); ok {
		return placement.CapturePlacement(ctx, caller, q)
	}
	local, ok := a.ResourceNode.(ports.LocalProjectResourceNode)
	if !ok {
		return repo, "", snapshot, api(ports.ErrUnsupportedCapability)
	}
	repo, err = a.resourceRepository(ctx, caller, q.Repository, ports.OpProjectResourceCapture)
	if err != nil {
		return
	}
	for _, node := range q.Nodes {
		digest, e := local.Declaration(node, q.Repository, q.Preview)
		if e != nil {
			return repo, "", snapshot, e
		}
		if declaration != "" && digest != declaration {
			return repo, "", snapshot, api(ports.ErrBindingChanged)
		}
		declaration = digest
	}
	snapshot, err = local.Capture(ctx, repo, q.Paths)
	return
}

func (a *Projects) checkResourcePlacement(ctx context.Context, caller ports.Caller, op ports.Operation, alias ports.RepoAlias, nodes []ports.NodeID, expected *ports.Repository) error {
	if placement, ok := a.ResourceNode.(ports.PlacedProjectResources); ok {
		for _, node := range nodes {
			if err := placement.CheckPlacement(ctx, caller, op, alias, node); err != nil {
				return err
			}
		}
		return nil
	}
	repo, err := a.resourceRepository(ctx, caller, alias, op)
	if err == nil && expected != nil && repo != *expected {
		return api(ports.ErrBindingChanged)
	}
	return err
}

func (a *Projects) ResourceNodes(ctx context.Context, caller ports.Caller, project ports.ProjectID, alias ports.RepoAlias) (out []ports.NodeID, err error) {
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		if err := a.projectRole(tx, caller, project, ports.IssueRead); err != nil {
			return err
		}
		if err := checkProjectRepo(tx, project, alias); err != nil {
			return err
		}
		if placement, ok := a.ResourceNode.(ports.PlacedProjectResources); ok {
			out, err = placement.ResourceNodes(ctx, caller, alias)
			return err
		}
		if _, err := a.resourceRepository(ctx, caller, alias, ports.OpProjectResourceList); err != nil {
			return err
		}
		out = []ports.NodeID{"local"}
		return nil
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
				err := a.checkResourcePlacement(ctx, caller, ports.OpProjectResourceList, row.Summary.Repository, row.Summary.Nodes, &row.Repo)
				if accessDenied(err) || isCode(err, ports.ErrBindingChanged) {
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
		if err := a.checkResourcePlacement(ctx, caller, ports.OpProjectResourceRevoke, resource.Summary.Repository, resource.Summary.Nodes, &resource.Repo); err != nil {
			return err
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

func (a *Projects) environmentAccess(tx ports.ProjectReadTx, caller ports.Caller, target ports.ResourceTarget,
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
	if op == ports.OpProjectResourceAction && caller.Principal != link.Owner && issue.Role != ports.ProjectAdmin {
		return resource, api(ports.ErrForbidden)
	}
	return resource, nil
}

func (a *Projects) authorizedEnvironment(ctx context.Context, tx ports.ProjectReadTx, caller ports.Caller, target ports.ResourceTarget,
	op ports.Operation, teardown bool, placement **ports.NodeBinding) (ports.StoredProjectResource, error) {
	resource, err := a.environmentAccess(tx, caller, target, op, teardown)
	if err != nil {
		return resource, err
	}
	if err := a.checkResourcePlacement(ctx, caller, op, resource.Summary.Repository, []ports.NodeID{target.Node}, &resource.Repo); err != nil {
		return resource, err
	}
	bound, err := a.Tasks.AuthorizeTask(ctx, caller, target.Task, op)
	if err != nil {
		return resource, err
	}
	if placement, ok := a.ResourceNode.(ports.PlacedProjectResources); ok {
		bound, err = placement.TaskPlacement(ctx, target.Task, bound)
		if err != nil {
			return resource, err
		}
	}
	if !bindingForTarget(bound, target.Task) || bound.Repository.Key != resource.Repo.Key || bound.Repository.Root != resource.Repo.Root {
		return resource, api(ports.ErrBindingChanged)
	}
	if err := a.ResourceNode.Authorize(target.Node, bound); err != nil {
		return resource, err
	}
	*placement = bound.Node
	return resource, nil
}

type resourceEffect struct {
	Placement  *ports.NodeBinding
	Repository ports.Repository
	Snapshot   ports.SHA256
	Phase      string `json:",omitempty"`
}

type resourceEffectReceipt struct {
	ports.ResourceEnvironment
	Pending *resourceEffect `json:"pending,omitempty"`
}

const resourceEffectOperation = "resource.environment"

func sameResourceNode(a, b *ports.NodeBinding) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Cluster == b.Cluster && a.Node == b.Node
}

func (a *Projects) readEnvironmentReceipt(ctx context.Context, target ports.ResourceTarget, resource ports.StoredProjectResource,
	action ports.ResourceAction, key ports.RequestKey) (ports.ResourceEnvironment, error) {
	if node, ok := a.ResourceNode.(ports.ProjectResourceReceiptLookup); ok {
		prior, err := node.EnvironmentReceipt(ctx, target, resource, action, key)
		if err != nil {
			return ports.ResourceEnvironment{}, err
		}
		if prior != nil {
			return *prior, nil
		}
	}
	return ports.ResourceEnvironment{}, api(ports.ErrRequestUnresolved)
}

func (a *Projects) ResourceEnvironment(ctx context.Context, caller ports.Caller, key ports.RequestKey, target ports.ResourceTarget,
	action ports.ResourceAction) (out ports.ResourceEnvironment, err error) {
	if action == ports.ResourceStatus {
		err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
			resource, err := a.authorizedEnvironment(ctx, tx, caller, target, ports.OpProjectResourceStatus, false, &target.Placement)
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
	target.Placement = nil
	body := []any{target, action}
	var intent *resourceEffect
	var digest ports.SHA256
	var resource ports.StoredProjectResource
	nodeTarget := target
	check := func(tx ports.ProjectReadTx) error {
		var err error
		resource, err = a.authorizedEnvironment(ctx, tx, caller, target, ports.OpProjectResourceAction, true, &nodeTarget.Placement)
		return err
	}
	if err := a.Repository.Read(ctx, check); err != nil {
		return out, err
	}
	err = a.Repository.DispatchWrite(ctx, func(tx ports.ProjectWriteTx) error {
		current, err := a.environmentAccess(tx, caller, target, ports.OpProjectResourceAction, true)
		if err != nil {
			return err
		}
		if current.Repo != resource.Repo || current.Summary.Digest != resource.Summary.Digest || current.Summary.Revoked != resource.Summary.Revoked {
			return api(ports.ErrBindingChanged)
		}
		prior, hash, err := readProjectRequest[resourceEffectReceipt](tx, caller, key, resourceEffectOperation, body)
		if err != nil {
			return err
		}
		digest = hash
		if prior != nil {
			out, intent = prior.ResourceEnvironment, prior.Pending
			if intent == nil {
				return nil
			}
			if !sameResourceNode(intent.Placement, nodeTarget.Placement) || intent.Repository != resource.Repo ||
				intent.Snapshot != resource.Summary.Digest {
				return api(ports.ErrBindingChanged)
			}
			return nil
		}
		if !teardown && current.Summary.Revoked {
			return api(ports.ErrForbidden)
		}
		if !teardown && tx.Mode() != ports.ProjectsActive {
			return api(ports.ErrRuntimeDraining)
		}
		intent = &resourceEffect{Placement: nodeTarget.Placement, Repository: resource.Repo, Snapshot: resource.Summary.Digest, Phase: "prepared"}
		doc, err := json.Marshal(resourceEffectReceipt{Pending: intent})
		if err != nil {
			return err
		}
		return tx.SaveResourceRequest(caller.Principal, key, digest, doc)
	})
	if err != nil || intent == nil {
		if err == nil && out.Rejection != "" {
			err = api(out.Rejection)
		}
		return out, err
	}
	var entries []ports.SnapshotEntry
	var readOnly bool
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		if err := check(tx); err != nil {
			return err
		}
		if !sameResourceNode(nodeTarget.Placement, intent.Placement) || resource.Repo != intent.Repository || resource.Summary.Digest != intent.Snapshot {
			return api(ports.ErrBindingChanged)
		}
		readOnly = !record.Equal(nodeTarget.Placement, intent.Placement) || !teardown && resource.Summary.Revoked
		if !teardown && !readOnly {
			var err error
			entries, err = tx.ResourceEntries(target.Resource)
			return err
		}
		return nil
	})
	if err != nil {
		return out, a.rejectUnissuedEnvironment(ctx, caller, key, body, digest, err)
	}
	if readOnly && intent.Phase == "prepared" {
		code := ports.ErrBindingChanged
		if resource.Summary.Revoked {
			code = ports.ErrForbidden
		}
		return out, a.rejectUnissuedEnvironment(ctx, caller, key, body, digest, api(code))
	}
	effect, err := projectDigest([]any{caller.Principal, key})
	if err != nil {
		return out, err
	}
	if !readOnly {
		intent, out, err = a.issueEnvironment(ctx, caller, key, target, teardown, resource, intent, body, digest)
		if err != nil {
			return out, a.rejectUnissuedEnvironment(ctx, caller, key, body, digest, err)
		}
		if intent == nil {
			if out.Rejection != "" {
				return out, api(out.Rejection)
			}
			return out, nil
		}
		out, err = a.ResourceNode.Environment(ctx, nodeTarget, resource, entries, action, ports.RequestKey(effect))
	}
	if readOnly || isCode(err, ports.ErrNodeIdentityMismatch) {
		out, err = a.readEnvironmentReceipt(ctx, nodeTarget, resource, action, ports.RequestKey(effect))
	}
	if err != nil && out.Rejection == "" {
		out.State = "unknown"
		return out, err
	}
	// Settlement needs the original binding and key even if access changed
	// while the node was acting. Any subsequent replay checks current access.
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	err = a.Repository.DispatchWrite(settle, func(tx ports.ProjectWriteTx) error {
		prior, _, err := readProjectRequest[resourceEffectReceipt](tx, caller, key, resourceEffectOperation, body)
		if err != nil {
			return err
		}
		if prior == nil {
			return api(ports.ErrStateCorrupt)
		}
		if prior.Pending == nil {
			out = prior.ResourceEnvironment
			return nil
		}
		if prior.Pending.Repository != intent.Repository || prior.Pending.Snapshot != intent.Snapshot ||
			!record.Equal(prior.Pending.Placement, intent.Placement) {
			return api(ports.ErrBindingChanged)
		}
		doc, err := json.Marshal(out)
		if err != nil {
			return err
		}
		return tx.SettleRequest(caller.Principal, key, digest, doc)
	})
	if err != nil {
		out = ports.ResourceEnvironment{State: "unknown"}
	} else if out.Rejection != "" {
		err = api(out.Rejection)
	}
	return
}

func (a *Projects) issueEnvironment(ctx context.Context, caller ports.Caller, key ports.RequestKey, target ports.ResourceTarget,
	teardown bool, resource ports.StoredProjectResource, frozen *resourceEffect, body any, digest ports.SHA256) (intent *resourceEffect, out ports.ResourceEnvironment, err error) {
	err = a.Repository.DispatchWrite(ctx, func(tx ports.ProjectWriteTx) error {
		current, err := a.environmentAccess(tx, caller, target, ports.OpProjectResourceAction, teardown)
		if err != nil {
			return err
		}
		if current.Repo != frozen.Repository || current.Summary.Digest != frozen.Snapshot || current.Summary.Revoked != resource.Summary.Revoked {
			return api(ports.ErrBindingChanged)
		}
		prior, _, err := readProjectRequest[resourceEffectReceipt](tx, caller, key, resourceEffectOperation, body)
		if err != nil {
			return err
		}
		if prior == nil {
			return api(ports.ErrStateCorrupt)
		}
		intent = prior.Pending
		if intent == nil {
			out = prior.ResourceEnvironment
			return nil
		}
		if intent.Phase != "prepared" {
			return nil
		}
		intent.Phase = "issued"
		doc, err := json.Marshal(prior)
		if err != nil {
			return err
		}
		return tx.UpdateResourceRequest(caller.Principal, key, digest, doc)
	})
	return
}

func (a *Projects) rejectUnissuedEnvironment(ctx context.Context, caller ports.Caller, key ports.RequestKey, body any, digest ports.SHA256, cause error) error {
	if !definitiveDispatchDenial(cause) {
		return cause
	}
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	err := a.Repository.DispatchWrite(settle, func(tx ports.ProjectWriteTx) error {
		prior, _, err := readProjectRequest[resourceEffectReceipt](tx, caller, key, resourceEffectOperation, body)
		if err != nil || prior == nil || prior.Pending == nil || prior.Pending.Phase != "prepared" {
			return err
		}
		doc, err := json.Marshal(ports.ResourceEnvironment{Rejection: dispatchErrorCode(cause)})
		if err != nil {
			return err
		}
		return tx.SettleRequest(caller.Principal, key, digest, doc)
	})
	if err != nil {
		return err
	}
	return cause
}

func (a *Projects) PreviewContent(ctx context.Context, caller ports.Caller, target ports.ResourceTarget, path string) (out ports.PreviewContent, err error) {
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		resource, err := a.authorizedEnvironment(ctx, tx, caller, target, ports.OpProjectResourceContent, false, &target.Placement)
		if err != nil {
			return err
		}
		out, err = a.ResourceNode.Content(ctx, target, resource, path)
		return err
	})
	return
}
