package cluster

import (
	"context"
	"slices"
	"time"

	"github.com/Aias00/agent-task-orchestrator/internal/contract"
	"github.com/Aias00/agent-task-orchestrator/internal/gitops"
	"github.com/Aias00/agent-task-orchestrator/internal/ports"
	"github.com/Aias00/agent-task-orchestrator/internal/storage/record"
)

type ProjectResources struct {
	Service
	RPC RPCClient
}

var _ ports.PlacedProjectResources = ProjectResources{}

type projectCapture struct {
	Repo    ports.RepoAlias
	Paths   []string
	Preview string
}

type projectCaptureResult struct {
	Repo        ports.Repository
	Declaration ports.SHA256
	Snapshot    ports.ResourceSnapshot
}

type projectEnvironment struct {
	Target   ports.ResourceTarget
	Resource ports.StoredProjectResource
	Entries  []ports.SnapshotEntry
	Action   ports.ResourceAction
	Key      ports.RequestKey
	Path     string
}

func callProjectRPC[T any](ctx context.Context, a ProjectResources, node ports.NodeBinding, op string, args any) (T, error) {
	timeout := a.RPCTimeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	call, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return callRPC[T](a.RPC, call, node, op, args)
}

func (a ProjectResources) CheckPlacement(ctx context.Context, c ports.Caller, op ports.Operation, repo ports.RepoAlias, id ports.NodeID) error {
	_, err := a.authorize(ctx, c, op, nil, &repo, &id)
	return err
}

func (a ProjectResources) ResourceNodes(ctx context.Context, c ports.Caller, repo ports.RepoAlias) ([]ports.NodeID, error) {
	nodes, err := a.Nodes(ctx, c)
	if err != nil {
		return nil, err
	}
	out := []ports.NodeID{}
	for _, n := range nodes {
		if _, configured := a.RPC.Endpoints[n.Binding.Node]; configured && n.Binding.Cluster == a.RPC.Cluster &&
			n.Current && n.Ready && n.Binding.Instance != "" && slices.Contains(n.Repositories, repo) {
			out = append(out, n.Binding.Node)
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

func (a ProjectResources) currentNode(ctx context.Context, id ports.NodeID) (ports.NodeObservation, error) {
	node, err := (RemoteBackend{Inventory: a.Authority}).node(ctx, id)
	if err == nil && node.Binding.Cluster != a.RPC.Cluster {
		return ports.NodeObservation{}, contract.Error(ports.ErrBindingChanged, nil)
	}
	return node, err
}

func (a ProjectResources) CapturePlacement(ctx context.Context, c ports.Caller, q ports.CaptureProjectResource) (ports.Repository, ports.SHA256, ports.ResourceSnapshot, error) {
	var result projectCaptureResult
	if len(q.Nodes) != 1 {
		return result.Repo, "", result.Snapshot, contract.Error(ports.ErrUsage, nil)
	}
	id := q.Nodes[0]
	if err := a.CheckPlacement(ctx, c, ports.OpProjectResourceCapture, q.Repository, id); err != nil {
		return result.Repo, "", result.Snapshot, err
	}
	node, err := a.currentNode(ctx, id)
	if err == nil {
		if !node.Ready || !node.Current {
			err = contract.Error(ports.ErrNodeUnavailable, nil)
		} else {
			result, err = callProjectRPC[projectCaptureResult](ctx, a, node.Binding, "project_capture",
				projectCapture{Repo: q.Repository, Paths: q.Paths, Preview: q.Preview})
		}
	}
	if err == nil && (result.Repo.Alias != q.Repository || result.Repo.Key == "" || result.Repo.Root == "" ||
		!contract.ValidOID(result.Snapshot.Base) || q.Preview != "" && !contract.ValidSHA(result.Declaration)) {
		err = contract.Error(ports.ErrInvalidEvidence, nil)
	}
	return result.Repo, result.Declaration, result.Snapshot, err
}

func memberProjectBinding(p ports.ParentSnapshot, b ports.TaskBinding, cluster ports.ClusterID) (ports.TaskBinding, error) {
	id, err := site(p, b.ChildName, false)
	if err != nil {
		return b, err
	}
	repo := p.Definition.NodeRepositories[id]
	fields := record.Get[record.Object](record.Object{"spec": p.Definition.Document}, "spec")
	placement := record.Get[map[ports.NodeID]record.Object](fields, "capabilities")[id]
	instance := record.Get[ports.InstanceID](placement, "instance_id")
	if repo.Key == "" || repo.Root == "" || instance == "" {
		return b, contract.Error(ports.ErrBindingChanged, &b.ID)
	}
	b.Repository, b.Node = repo, &ports.NodeBinding{Cluster: cluster, Node: id, Instance: instance}
	return b, nil
}

func (a ProjectResources) TaskPlacement(ctx context.Context, t ports.TaskTarget, b ports.TaskBinding) (ports.TaskBinding, error) {
	if t.ChildTaskID == nil {
		return b, nil
	}
	p, err := a.Authority.Parent(ctx, t.TaskID)
	if err != nil {
		return b, err
	}
	for _, member := range append(slices.Clone(p.Children), p.Final) {
		if member.Task.ID == *t.ChildTaskID && member.Task.ID == b.ID {
			return memberProjectBinding(p, member.Task, a.RPC.Cluster)
		}
	}
	return b, contract.Error(ports.ErrBindingChanged, &b.ID)
}

func (a ProjectResources) Authorize(id ports.NodeID, b ports.TaskBinding) error {
	if b.Node == nil || b.Node.Node != id || b.Node.Cluster != a.RPC.Cluster || b.Node.Instance == "" || b.Kind == ports.ParentTask {
		return contract.Error(ports.ErrBindingChanged, &b.ID)
	}
	return nil
}

func (a ProjectResources) Environment(ctx context.Context, t ports.ResourceTarget, r ports.StoredProjectResource,
	entries []ports.SnapshotEntry, action ports.ResourceAction, key ports.RequestKey) (ports.ResourceEnvironment, error) {
	if t.Placement == nil || t.Placement.Node != t.Node {
		return ports.ResourceEnvironment{}, contract.Error(ports.ErrBindingChanged, nil)
	}
	binding := *t.Placement
	if action == ports.ResourceStop || action == ports.ResourceCleanup {
		node, err := a.currentNode(ctx, t.Node)
		if err != nil {
			return ports.ResourceEnvironment{}, err
		}
		binding = node.Binding
	}
	return callProjectRPC[ports.ResourceEnvironment](ctx, a, binding, "project_environment",
		projectEnvironment{Target: t, Resource: r, Entries: entries, Action: action, Key: key})
}

func (a ProjectResources) EnvironmentReceipt(ctx context.Context, t ports.ResourceTarget, r ports.StoredProjectResource,
	action ports.ResourceAction, key ports.RequestKey) (*ports.ResourceEnvironment, error) {
	node, err := a.currentNode(ctx, t.Node)
	if err != nil {
		return nil, err
	}
	return callProjectRPC[*ports.ResourceEnvironment](ctx, a, node.Binding, "project_environment_receipt",
		projectEnvironment{Target: t, Resource: r, Action: action, Key: key})
}

func (a ProjectResources) Content(ctx context.Context, t ports.ResourceTarget, r ports.StoredProjectResource, path string) (ports.PreviewContent, error) {
	if t.Placement == nil || t.Placement.Node != t.Node {
		return ports.PreviewContent{}, contract.Error(ports.ErrBindingChanged, nil)
	}
	return callProjectRPC[ports.PreviewContent](ctx, a, *t.Placement, "project_content",
		projectEnvironment{Target: t, Resource: r, Path: path})
}

func (a ProjectResources) CleanupResource(ctx context.Context, r ports.StoredProjectResource) error {
	if len(r.Summary.Nodes) != 1 || !r.Summary.Revoked {
		return contract.Error(ports.ErrBindingChanged, nil)
	}
	node, err := a.currentNode(ctx, r.Summary.Nodes[0])
	if err != nil {
		return err
	}
	_, err = callProjectRPC[struct{}](ctx, a, node.Binding, "project_cleanup", r)
	return err
}

func (a ProjectResources) AuthorizeAttachment(ctx context.Context, c ports.Caller, repo ports.RepoAlias) error {
	if _, err := a.authorize(ctx, c, ports.OpRepositories, nil, nil, nil); err != nil {
		return err
	}
	for id := range a.RPC.Endpoints {
		if err := a.CheckPlacement(ctx, c, ports.OpRepositories, repo, id); err == nil {
			return nil
		} else if !missing(err) {
			return err
		}
	}
	return contract.Error(ports.ErrNotFound, nil)
}

func (a ProjectResources) ReadAttachment(ctx context.Context, c ports.Caller, ref ports.GitAttachment, source *ports.GitAttachmentSource) (out ports.GitAttachmentData, err error) {
	if _, err := a.authorize(ctx, c, ports.OpRepositories, nil, nil, nil); err != nil {
		return out, err
	}
	var nodes []ports.NodeID
	if source != nil {
		nodes = []ports.NodeID{source.Node}
	} else {
		nodes, err = a.ResourceNodes(ctx, c, ref.Repository)
		if err != nil {
			return out, err
		}
	}
	var failure error = contract.Error(ports.ErrNotFound, nil)
	for _, id := range nodes {
		if err := a.CheckPlacement(ctx, c, ports.OpRepositories, ref.Repository, id); err != nil {
			if source != nil || !missing(err) {
				return out, err
			}
			continue
		}
		node, err := a.currentNode(ctx, id)
		if err == nil && source != nil && source.Cluster != node.Binding.Cluster {
			err = contract.Error(ports.ErrBindingChanged, nil)
		}
		if err != nil {
			failure = err
			continue
		}
		data, err := callProjectRPC[ports.GitAttachmentData](ctx, a, node.Binding, "project_attachment", ref)
		if err == nil {
			if data.Source.Node != id || data.Source.Cluster != node.Binding.Cluster ||
				data.Source.Repository.Alias != ref.Repository || data.Source.Repository.Key == "" ||
				source != nil && data.Source != *source {
				return out, contract.Error(ports.ErrBindingChanged, nil)
			}
			if err := a.CheckPlacement(ctx, c, ports.OpRepositories, ref.Repository, id); err != nil {
				return out, err
			}
			return data, nil
		}
		failure = err
	}
	return out, failure
}

func (h RPCHandler) projectRepo(ctx context.Context, alias ports.RepoAlias) (ports.Repository, error) {
	repo, err := h.Node.repository(ctx, ports.SpecSource{RepoAlias: alias})
	if err != nil {
		return repo, err
	}
	if h.ResolveRepository == nil {
		return repo, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	current, err := h.ResolveRepository(ctx, repo.Root)
	if err != nil || current.Root != repo.Root || current.Key != repo.Key {
		return repo, contract.Error(ports.ErrBindingChanged, nil)
	}
	return repo, nil
}

func (h RPCHandler) projectTarget(ctx context.Context, b ports.NodeBinding, q projectEnvironment, teardown bool) error {
	t, r := q.Target, q.Resource
	if t.Placement == nil || t.Placement.Cluster != b.Cluster || t.Placement.Node != b.Node ||
		t.Node != b.Node || !teardown && *t.Placement != b ||
		!slices.Contains(r.Summary.Nodes, b.Node) || t.Project != r.Summary.Project || t.Resource != r.Summary.ID ||
		!contract.ValidID(string(t.Task.TaskID), "task") {
		return contract.Error(ports.ErrBindingChanged, nil)
	}
	repo, err := h.projectRepo(ctx, r.Summary.Repository)
	if err != nil {
		return err
	}
	if repo != r.Repo {
		return contract.Error(ports.ErrBindingChanged, nil)
	}
	if t.Task.ChildTaskID == nil {
		row, err := h.Node.Authority.ClusterTask(ctx, t.Task.TaskID)
		if err != nil {
			return err
		}
		if row.Task.Repository != repo || row.Placement.Node != *t.Placement {
			return contract.Error(ports.ErrBindingChanged, nil)
		}
		return nil
	}
	if h.Node.Parent == nil {
		return contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	p, err := h.Node.Parent.Authority.Parent(ctx, t.Task.TaskID)
	if err != nil {
		return err
	}
	for _, member := range append(slices.Clone(p.Children), p.Final) {
		if member.Task.ID != *t.Task.ChildTaskID {
			continue
		}
		frozen, err := memberProjectBinding(p, member.Task, b.Cluster)
		if err != nil {
			return err
		}
		if frozen.Repository == repo && *frozen.Node == *t.Placement {
			return nil
		}
	}
	return contract.Error(ports.ErrBindingChanged, nil)
}

func (h RPCHandler) projectOperation(ctx context.Context, b ports.NodeBinding, req rpcRequest) (any, error) {
	if h.ProjectNode == nil {
		return nil, contract.Error(ports.ErrUnsupportedCapability, nil)
	}
	switch req.Operation {
	case "project_capture":
		return invoke(ctx, b, req, func(ctx context.Context, b ports.NodeBinding, q projectCapture) (out projectCaptureResult, err error) {
			out.Repo, err = h.projectRepo(ctx, q.Repo)
			if err == nil {
				out.Declaration, err = h.ProjectNode.Declaration(b.Node, q.Repo, q.Preview)
			}
			if err == nil {
				out.Snapshot, err = h.ProjectNode.Capture(ctx, out.Repo, q.Paths)
			}
			return
		})
	case "project_attachment":
		return invoke(ctx, b, req, func(ctx context.Context, b ports.NodeBinding, ref ports.GitAttachment) (out ports.GitAttachmentData, err error) {
			repo, err := h.projectRepo(ctx, ref.Repository)
			if err != nil {
				return out, err
			}
			out.Source = ports.GitAttachmentSource{Repository: repo, Cluster: b.Cluster, Node: b.Node}
			out.Text, err = gitops.ReadGitAttachment(ctx, repo, ref)
			return out, err
		})
	case "project_cleanup":
		return invoke(ctx, b, req, func(ctx context.Context, b ports.NodeBinding, r ports.StoredProjectResource) (struct{}, error) {
			repo, err := h.projectRepo(ctx, r.Summary.Repository)
			if err == nil && (r.Repo != repo || !slices.Contains(r.Summary.Nodes, b.Node) || !r.Summary.Revoked) {
				err = contract.Error(ports.ErrBindingChanged, nil)
			}
			if err != nil {
				return struct{}{}, err
			}
			return struct{}{}, h.ProjectNode.CleanupResource(ctx, r)
		})
	case "project_content":
		return invoke(ctx, b, req, func(ctx context.Context, b ports.NodeBinding, q projectEnvironment) (ports.PreviewContent, error) {
			if err := h.projectTarget(ctx, b, q, false); err != nil {
				return ports.PreviewContent{}, err
			}
			return h.ProjectNode.Content(ctx, q.Target, q.Resource, q.Path)
		})
	case "project_environment":
		return invoke(ctx, b, req, func(ctx context.Context, b ports.NodeBinding, q projectEnvironment) (ports.ResourceEnvironment, error) {
			teardown := q.Action == ports.ResourceStop || q.Action == ports.ResourceCleanup
			if err := h.projectTarget(ctx, b, q, teardown); err != nil {
				return ports.ResourceEnvironment{}, err
			}
			out, err := h.ProjectNode.Environment(ctx, q.Target, q.Resource, q.Entries, q.Action, q.Key)
			if out.Rejection != "" {
				return out, nil // the keyed node journal proves the rejection
			}
			return out, err
		})
	case "project_environment_receipt":
		return invoke(ctx, b, req, func(ctx context.Context, b ports.NodeBinding, q projectEnvironment) (*ports.ResourceEnvironment, error) {
			if err := h.projectTarget(ctx, b, q, true); err != nil {
				return nil, err
			}
			lookup, ok := h.ProjectNode.(ports.ProjectResourceReceiptLookup)
			if !ok {
				return nil, contract.Error(ports.ErrUnsupportedCapability, nil)
			}
			return lookup.EnvironmentReceipt(ctx, q.Target, q.Resource, q.Action, q.Key)
		})
	default:
		return nil, contract.Error(ports.ErrNotFound, nil)
	}
}
