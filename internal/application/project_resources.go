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
	authorize := func(tx ports.ProjectReadTx) error {
		if err := a.projectRole(tx, caller, q.Project, ports.IssueAdmin); err != nil {
			return err
		}
		return checkProjectRepo(tx, q.Project, q.Repository)
	}
	var prior *ports.ProjectResource
	err = writeProject(ctx, a.Repository, q.Project, func(tx ports.ProjectWriteTx) error {
		if err := authorize(tx); err != nil {
			return err
		}
		prior, _, err = readProjectRequest[ports.ProjectResource](tx, caller, key, "resource.capture", q)
		return err
	})
	if err != nil {
		return out, err
	}
	if err := a.checkResourcePlacement(ctx, caller, ports.OpProjectResourceCapture, q.Repository, q.Nodes, nil); err != nil {
		return out, err
	}
	if prior != nil {
		return *prior, nil
	}
	if q.Preview != "" && !a.LegacyBusiness {
		return out, api(ports.ErrUnsupportedCapability)
	}
	repo, declaration, snapshot, err := a.captureResource(ctx, caller, q)
	if err != nil {
		return out, err
	}
	if err := a.checkResourcePlacement(ctx, caller, ports.OpProjectResourceCapture, q.Repository, q.Nodes, &repo); err != nil {
		return out, err
	}
	err = writeProject(ctx, a.Repository, q.Project, func(tx ports.ProjectWriteTx) error {
		if err := authorize(tx); err != nil {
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
	for i, node := range q.Nodes {
		digest, e := local.Declaration(node, q.Repository, q.Preview)
		if e != nil {
			return repo, "", snapshot, e
		}
		if i != 0 && digest != declaration {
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

func (a *Projects) ResourceNodes(ctx context.Context, caller ports.Caller, project ports.ProjectID, alias ports.RepoAlias) ([]ports.NodeID, error) {
	if err := a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		if err := a.projectRole(tx, caller, project, ports.IssueRead); err != nil {
			return err
		}
		return checkProjectRepo(tx, project, alias)
	}); err != nil {
		return nil, err
	}
	if a.ResourceNode == nil {
		return nil, api(ports.ErrUnsupportedCapability)
	}
	if placement, ok := a.ResourceNode.(ports.PlacedProjectResources); ok {
		return placement.ResourceNodes(ctx, caller, alias)
	}
	if _, err := a.resourceRepository(ctx, caller, alias, ports.OpProjectResourceList); err != nil {
		return nil, err
	}
	return []ports.NodeID{"local"}, nil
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
			err := a.checkResourcePlacement(ctx, caller, ports.OpProjectResourceList, row.Summary.Repository, row.Summary.Nodes, &row.Repo)
			if accessDenied(err) || isCode(err, ports.ErrBindingChanged) {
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
	err = writeProject(ctx, a.Repository, project, func(tx ports.ProjectWriteTx) error {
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
	if err := a.checkResourcePlacement(ctx, caller, ports.OpProjectResourceRevoke, resource.Summary.Repository, resource.Summary.Nodes, &resource.Repo); err != nil {
		return out, err
	}
	var revoked ports.StoredProjectResource
	err = writeProject(ctx, a.Repository, project, func(tx ports.ProjectWriteTx) error {
		if err := a.projectRole(tx, caller, project, ports.IssueAdmin); err != nil {
			return err
		}
		current, err := tx.Resource(project, id)
		if err != nil {
			return err
		}
		if resource.Repo != current.Repo || resource.Summary.Digest != current.Summary.Digest {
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
	if err := checkProjectRepo(tx, target.Project, resource.Summary.Repository); err != nil {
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

func (a *Projects) authorizedEnvironment(ctx context.Context, caller ports.Caller, target *ports.ResourceTarget,
	op ports.Operation, teardown bool) (resource ports.StoredProjectResource, err error) {
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		resource, err = a.environmentAccess(tx, caller, *target, op, teardown)
		return err
	})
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
	if placed, ok := a.ResourceNode.(ports.PlacedProjectResources); ok {
		bound, err = placed.TaskPlacement(ctx, target.Task, bound)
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
	target.Placement = bound.Node
	return resource, nil
}

type resourceEffect struct {
	Placement  *ports.NodeBinding
	Repository ports.Repository
	Snapshot   ports.SHA256
	Phase      string `json:",omitempty"`
}

func (r resourceEffect) matches(other *resourceEffect) bool {
	return other != nil && r.Repository == other.Repository && r.Snapshot == other.Snapshot &&
		record.Equal(r.Placement, other.Placement)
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
	target.Placement = nil
	if action == ports.ResourceStatus {
		resource, err := a.authorizedEnvironment(ctx, caller, &target, ports.OpProjectResourceStatus, false)
		if err != nil {
			return out, err
		}
		return a.ResourceNode.Environment(ctx, target, resource, nil, action, "")
	}
	teardown := action == ports.ResourceStop || action == ports.ResourceCleanup
	if !teardown && action != ports.ResourcePrepare && action != ports.ResourceStart {
		return out, api(ports.ErrUsage)
	}
	retired := !teardown && !a.LegacyBusiness
	body := []any{target, action}
	var intent *resourceEffect
	var digest ports.SHA256
	nodeTarget := target
	resource, err := a.authorizedEnvironment(ctx, caller, &nodeTarget, ports.OpProjectResourceAction, true)
	if err != nil {
		return out, err
	}
	err = dispatchWriteProject(ctx, a.Repository, target.Project, func(tx ports.ProjectWriteTx) error {
		current, err := a.environmentAccess(tx, caller, target, ports.OpProjectResourceAction, true)
		if err != nil {
			return err
		}
		if current.Repo != resource.Repo || current.Summary.Digest != resource.Summary.Digest || current.Summary.Revoked != resource.Summary.Revoked {
			return api(ports.ErrBindingChanged)
		}
		prior, hash, err := readProjectRequest[resourceEffectReceipt](tx, caller, key, resourceEffectOperation, body)
		digest = hash
		if err != nil {
			return err
		}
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
		if retired {
			return api(ports.ErrUnsupportedCapability)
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
	resource, err = a.authorizedEnvironment(ctx, caller, &nodeTarget, ports.OpProjectResourceAction, true)
	if err != nil {
		return out, a.rejectUnissuedEnvironment(ctx, caller, target.Project, key, body, digest, err)
	}
	err = a.Repository.Read(ctx, func(tx ports.ProjectReadTx) error {
		if !sameResourceNode(nodeTarget.Placement, intent.Placement) || resource.Repo != intent.Repository || resource.Summary.Digest != intent.Snapshot {
			return api(ports.ErrBindingChanged)
		}
		readOnly = retired || !record.Equal(nodeTarget.Placement, intent.Placement) || !teardown && resource.Summary.Revoked
		if !teardown && !readOnly {
			var err error
			entries, err = tx.ResourceEntries(target.Resource)
			return err
		}
		return nil
	})
	if err != nil {
		return out, a.rejectUnissuedEnvironment(ctx, caller, target.Project, key, body, digest, err)
	}
	if readOnly && intent.Phase == "prepared" {
		code := ports.ErrBindingChanged
		if retired {
			code = ports.ErrUnsupportedCapability
		} else if resource.Summary.Revoked {
			code = ports.ErrForbidden
		}
		return out, a.rejectUnissuedEnvironment(ctx, caller, target.Project, key, body, digest, api(code))
	}
	effect, err := projectDigest([]any{caller.Principal, key})
	if err != nil {
		return out, err
	}
	if !readOnly {
		intent, out, err = a.issueEnvironment(ctx, caller, key, target, teardown, resource, intent, body, digest)
		if err != nil {
			return out, a.rejectUnissuedEnvironment(ctx, caller, target.Project, key, body, digest, err)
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
	// Settle a witnessed effect even if the initiating grant has changed.
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	var revokedDuringRun bool
	err = dispatchWriteProject(settle, a.Repository, target.Project, func(tx ports.ProjectWriteTx) error {
		current, err := tx.Resource(target.Project, target.Resource)
		if err != nil {
			return err
		}
		revokedDuringRun = !teardown && !readOnly && current.Summary.Revoked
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
		if !intent.matches(prior.Pending) {
			return api(ports.ErrBindingChanged)
		}
		if revokedDuringRun {
			out = ports.ResourceEnvironment{Rejection: ports.ErrForbidden}
		}
		doc, err := json.Marshal(out)
		if err != nil {
			return err
		}
		return tx.SettleRequest(caller.Principal, key, digest, doc)
	})
	if revokedDuringRun {
		resource.Summary.Revoked = true
		_, _ = a.ResourceNode.Environment(settle, nodeTarget, resource, nil, ports.ResourceCleanup, "")
	}
	if err != nil {
		return ports.ResourceEnvironment{State: "unknown"}, err
	}
	if out.Rejection != "" {
		return out, api(out.Rejection)
	}
	// Recheck access before returning a settled receipt. Receipt-only recovery
	// can read a revoked resource while preserving the binding used for the lookup.
	current, err := a.authorizedEnvironment(settle, caller, &target, ports.OpProjectResourceAction, teardown || readOnly)
	if err != nil {
		return ports.ResourceEnvironment{}, err
	}
	if current.Repo != intent.Repository || current.Summary.Digest != intent.Snapshot || !record.Equal(target.Placement, nodeTarget.Placement) {
		return ports.ResourceEnvironment{}, api(ports.ErrBindingChanged)
	}
	return out, nil
}

func (a *Projects) issueEnvironment(ctx context.Context, caller ports.Caller, key ports.RequestKey, target ports.ResourceTarget,
	teardown bool, resource ports.StoredProjectResource, frozen *resourceEffect, body any, digest ports.SHA256) (intent *resourceEffect, out ports.ResourceEnvironment, err error) {
	err = dispatchWriteProject(ctx, a.Repository, target.Project, func(tx ports.ProjectWriteTx) error {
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
		if !frozen.matches(intent) {
			return api(ports.ErrBindingChanged)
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

func (a *Projects) rejectUnissuedEnvironment(ctx context.Context, caller ports.Caller, project ports.ProjectID, key ports.RequestKey, body any, digest ports.SHA256, cause error) error {
	if !definitiveDispatchDenial(cause) {
		return cause
	}
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	err := dispatchWriteProject(settle, a.Repository, project, func(tx ports.ProjectWriteTx) error {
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
	target.Placement = nil
	resource, err := a.authorizedEnvironment(ctx, caller, &target, ports.OpProjectResourceContent, false)
	if err != nil {
		return out, err
	}
	if !a.LegacyBusiness {
		return out, api(ports.ErrUnsupportedCapability)
	}
	return a.ResourceNode.Content(ctx, target, resource, path)
}
